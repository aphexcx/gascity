package main

import (
	"context"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	hookRunDeadlineUnixMsEnv = "GC_HOOK_DEADLINE_UNIX_MS"
	hookRunTimeoutMsEnv      = "GC_HOOK_TIMEOUT_MS"
)

var (
	activeHookCutoffMu  sync.RWMutex
	activeHookCutoffCtx context.Context
)

// activeHookCutoffContext returns the cancellation context of the currently
// active hookCutoffGuard in this process, or nil when no managed hook cut-off
// guard is active. `BdStore` runners bind child `bd` commands to this context
// so SIGTERM from `gc hook run` immediately kills any blocked `bd` subprocess
// even though `KillTreeOnCancel` puts `bd` in its own process group.
func activeHookCutoffContext() context.Context {
	activeHookCutoffMu.RLock()
	ctx := activeHookCutoffCtx
	activeHookCutoffMu.RUnlock()
	return ctx
}

func hookCutoffOrBackground() context.Context {
	if ctx := activeHookCutoffContext(); ctx != nil {
		return ctx
	}
	return context.Background()
}

func hookRunGraceWindow(timeout time.Duration) time.Duration {
	grace := timeout / 2
	if grace > 1500*time.Millisecond {
		grace = 1500 * time.Millisecond
	}
	return grace
}

// hookCutoffGuard coordinates graceful cut-off inside managed hook child
// processes (`gc mail check --inject`, `gc nudge drain --inject`) spawned by
// `gc hook run`.
//
// `gc hook run` buffers child stdout and discards it if the child is killed on
// timeout, flushing it only when the child exits 0. Sending SIGTERM to the
// child process group first (with SIGKILL escalation after a short grace
// window) lets the child distinguish two phases:
//   - Before the commit point (writing hook stdout): abort cleanly, release
//     any local nudge claims back to Pending without store calls, emit no
//     partial output, and exit non-zero so `gc hook run` fails open cleanly.
//   - After the commit point (hook stdout written and local state committed):
//     skip any remaining slow best-effort store writes (shadow close,
//     last_nudge_delivered_at stamp, remaining auto-handoff archives) and exit
//     0 so `gc hook run` flushes the committed stdout and loses nothing.
type hookCutoffGuard struct {
	active            bool
	deadline          time.Time
	commitReserve     time.Duration
	postCommitReserve time.Duration
	signaled          atomic.Bool
	ctx               context.Context
	cancel            context.CancelFunc
	prevCtx           context.Context
	sigCh             chan os.Signal
	doneCh            chan struct{}
	stopOnce          sync.Once
}

func startHookCutoffGuard() *hookCutoffGuard {
	g := &hookCutoffGuard{}
	if raw := strings.TrimSpace(os.Getenv(hookRunDeadlineUnixMsEnv)); raw != "" {
		if ms, err := strconv.ParseInt(raw, 10, 64); err == nil && ms > 0 {
			g.deadline = time.UnixMilli(ms)
			g.active = true
		}
	}
	if raw := strings.TrimSpace(os.Getenv(hookRunTimeoutMsEnv)); raw != "" {
		if ms, err := strconv.ParseInt(raw, 10, 64); err == nil && ms > 0 {
			timeout := time.Duration(ms) * time.Millisecond
			reserve := timeout / 6
			if reserve > 1500*time.Millisecond {
				reserve = 1500 * time.Millisecond
			}
			g.commitReserve = reserve
			postReserve := timeout / 10
			if postReserve > 500*time.Millisecond {
				postReserve = 500 * time.Millisecond
			}
			g.postCommitReserve = postReserve
		}
	}
	if g.commitReserve == 0 && !g.deadline.IsZero() {
		g.commitReserve = 1500 * time.Millisecond
	}
	if g.postCommitReserve == 0 && !g.deadline.IsZero() {
		g.postCommitReserve = 500 * time.Millisecond
	}
	if os.Getenv("GC_HOOK_CALLBACK_LANE") == "1" {
		g.active = true
	}
	if !g.active {
		return g
	}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	activeHookCutoffMu.Lock()
	g.prevCtx = activeHookCutoffCtx
	activeHookCutoffCtx = g.ctx
	activeHookCutoffMu.Unlock()

	sigs := hookCutoffSignals()
	if len(sigs) == 0 {
		return g
	}
	g.sigCh = make(chan os.Signal, 2)
	g.doneCh = make(chan struct{})
	signal.Notify(g.sigCh, sigs...)
	go func() {
		select {
		case <-g.sigCh:
			g.signaled.Store(true)
			g.cancel()
		case <-g.doneCh:
		}
	}()
	return g
}

func (g *hookCutoffGuard) Stop() {
	if g == nil || !g.active {
		return
	}
	g.stopOnce.Do(func() {
		if g.sigCh != nil {
			signal.Stop(g.sigCh)
			close(g.doneCh)
		}
		activeHookCutoffMu.Lock()
		if activeHookCutoffCtx == g.ctx {
			activeHookCutoffCtx = g.prevCtx
		}
		activeHookCutoffMu.Unlock()
		if g.cancel != nil {
			g.cancel()
		}
	})
}

func (g *hookCutoffGuard) Signaled() bool {
	if g == nil {
		return false
	}
	return g.signaled.Load()
}

// ShouldAbortBeforeCommit reports whether a hook should abort before emitting
// stdout or mutating durable state: either SIGTERM has already arrived or the
// remaining time before the outer hook deadline is smaller than the commit
// reserve.
func (g *hookCutoffGuard) ShouldAbortBeforeCommit() bool {
	if g == nil || !g.active {
		return false
	}
	if g.signaled.Load() {
		return true
	}
	if !g.deadline.IsZero() && time.Until(g.deadline) <= g.commitReserve {
		return true
	}
	return false
}

// ShouldSkipPostCommitWork reports whether post-commit best-effort store writes
// (shadow close, metadata stamp, trailing archives) should be skipped so the
// child can exit 0 promptly and let `gc hook run` flush stdout.
func (g *hookCutoffGuard) ShouldSkipPostCommitWork() bool {
	if g == nil || !g.active {
		return false
	}
	if g.signaled.Load() {
		return true
	}
	if !g.deadline.IsZero() && time.Until(g.deadline) <= g.postCommitReserve {
		return true
	}
	return false
}
