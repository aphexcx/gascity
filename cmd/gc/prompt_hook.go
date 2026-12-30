package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/session"
)

// A provider runs gc's prompt hooks (mail check --inject, nudge drain --inject,
// prime --hook) before a prompt, and the prompt waits for them. Every store
// call of a hook is a bd process, so a hook asks only what it needs: it knows
// its own session's id from its environment, reads that record once, and reads
// mail and work by the addresses on it.

// promptHookScope is what one hook command keeps while it runs.
type promptHookScope struct {
	mu   sync.Mutex
	seat *ownSeat
	// stop is shared by a hook and the hooks it runs in itself.
	stop *hookStop
	// output is the one text the hook prints.
	output atomic.Pointer[string]
	// input is what the provider sent the hook, once it has been read.
	input func() []byte
}

// hookInput returns what the provider sent the running hook. A hook's standard
// input can be read once, and more than one part of the hook asks for it.
func hookInput() []byte {
	if scope := activePromptHook.Load(); scope != nil {
		return scope.input()
	}
	return injectShownReadHookStdin()
}

// readSeat returns the session record the hook has read, nil if it has read none.
func (scope *promptHookScope) readSeat() *ownSeat {
	scope.mu.Lock()
	defer scope.mu.Unlock()
	return scope.seat
}

// noteHookOutput keeps the text the running hook prints.
func noteHookOutput(text string) {
	if scope := activePromptHook.Load(); scope != nil {
		scope.output.Store(&text)
	}
}

// hookOutput returns the text kept by noteHookOutput, or known when the hook has
// noted none.
func hookOutput(known string) string {
	if scope := activePromptHook.Load(); scope != nil {
		if text := scope.output.Load(); text != nil {
			return *text
		}
	}
	return known
}

// activePromptHook is the scope of the hook command this process runs, nil in
// every other command.
var activePromptHook atomic.Pointer[promptHookScope]

// beginPromptHook opens the scope of a hook command, in which the city's config
// is read once as well, and a request to stop is answered. The caller defers the
// function it returns.
func beginPromptHook() func() {
	endConfig := beginInvocationConfigMemo()
	scope := &promptHookScope{input: sync.OnceValue(func() []byte { return injectShownReadHookStdin() })}
	endStop := func() {}
	if outer := activePromptHook.Load(); outer != nil {
		scope.stop = outer.stop
	} else {
		scope.stop = &hookStop{}
		endStop = scope.stop.watch()
	}
	previous := activePromptHook.Swap(scope)
	return func() {
		endStop()
		endConfig()
		activePromptHook.Store(previous)
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.seat != nil {
			_ = closeBeadStoreHandle(scope.seat.opened)
		}
	}
}

// storePreflight returns the check that decides whether a store open may use
// the linked beads library, and the logger that check reports to. Answering it
// runs bd context and bd version, two processes for every scope a command
// opens. A prompt hook makes hardly more calls than the question costs, so it
// takes the bd store without asking, as the control path does
// (openControlBdStoreThroughFactory). A city without a bd to run still asks,
// because the library may be all it has.
func storePreflight(cityPath, provider string) (contract.PreflightChecker, *slog.Logger) {
	if activePromptHook.Load() != nil {
		if _, err := resolveBdBinaryForScope(cityPath, cityPath); err == nil {
			return contract.PreflightChecker{}, nil
		}
	}
	return newBeadsPreflightChecker(cityPath, provider), slog.Default()
}

// ownSeat is the session this process runs in, read by its id.
type ownSeat struct {
	cityPath  string
	info      session.Info
	sessStore beads.Store
	opened    beads.Store
}

// release closes the store of a seat read outside a hook. Inside one the scope
// owns the store.
func (s *ownSeat) release() {
	if activePromptHook.Load() == nil {
		_ = closeBeadStoreHandle(s.opened)
	}
}

// readOwnSeat reads the session record named by GC_SESSION_ID through the
// session-class store, so a [beads.classes.sessions] relocation reaches it. In
// a prompt hook the first read is the only one. The no-refresh config loader is
// deliberate on this hot path; a failed load yields a nil config, which
// cliSessionStore treats as identity.
func readOwnSeat(cityPath string) (*ownSeat, error) {
	sessionID := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	if sessionID == "" {
		return nil, fmt.Errorf("%w: GC_SESSION_ID is empty", session.ErrSessionNotFound)
	}
	scope := activePromptHook.Load()
	if scope != nil {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.seat != nil && samePath(scope.seat.cityPath, cityPath) && scope.seat.info.ID == sessionID {
			return scope.seat, nil
		}
	}
	cfg, _ := loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
	opened, err := openCityStoreAtWithConfig(cityPath, cfg)
	if err != nil {
		return nil, err
	}
	sessStore := cliSessionStore(opened, cfg, cityPath)
	info, err := sessionFrontDoor(sessStore).GetByExactID(sessionID)
	if err != nil {
		_ = closeBeadStoreHandle(opened)
		return nil, err
	}
	seat := &ownSeat{cityPath: cityPath, info: info, sessStore: sessStore, opened: opened}
	if scope != nil {
		if scope.seat != nil {
			_ = closeBeadStoreHandle(scope.seat.opened)
		}
		scope.seat = seat
	}
	return seat, nil
}

// readLiveOwnSeat is readOwnSeat for a hook that acts as its session. ok is
// false when the environment names no open session, and the caller then
// resolves its identity the long way: an id can be missing or belong to a
// session that another has replaced. A store that cannot be read is an error,
// not a reason to ask it the same thing in five more ways.
func readLiveOwnSeat(cityPath string) (seat *ownSeat, ok bool, err error) {
	seat, err = readOwnSeat(cityPath)
	switch {
	case errors.Is(err, session.ErrSessionNotFound), errors.Is(err, beads.ErrNotFound):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return seat, !seat.info.Closed, nil
}

// ownRouteMail reads the open mail of the hook's own session. ok is false when
// the session is not known by id or its mail is not kept in beads.
func ownRouteMail(cityPath string, mp mail.Provider) (seat *ownSeat, open *beadmail.RouteMail, ok bool, err error) {
	provider, isBeadmail := mp.(*beadmail.Provider)
	if !isBeadmail {
		return nil, nil, false, nil
	}
	seat, ok, err = readLiveOwnSeat(cityPath)
	if !ok || err != nil {
		return nil, nil, false, err
	}
	open, err = provider.OpenRoutes(session.RecipientRoutesFromInfo(seat.info))
	return seat, open, err == nil, err
}

// hookOutputEndEnv names the variable gc hook run gives its child: a one-time
// text the child prints right after its complete output.
//
// gc hook run holds the child's output back until the child exits and drops it
// when the child runs out of time, because it could be half a message. But a
// hook records what it handed over (a nudge acknowledged, a handoff mail
// closed) after printing it, and a hook stopped in between lost the message:
// recorded as delivered, and never shown. The end text tells the two apart.
const hookOutputEndEnv = "GC_HOOK_OUTPUT_END"

// endHookOutput marks the hook's output as complete. A hook calls it after
// printing and before it records anything as delivered.
func endHookOutput(stdout io.Writer) {
	if end := os.Getenv(hookOutputEndEnv); end != "" {
		_, _ = io.WriteString(stdout, end)
	}
}

// cutHookOutput takes the end text out of a child's output. complete reports
// whether it was there.
func cutHookOutput(output []byte, end string) (text []byte, complete bool) {
	before, after, complete := bytes.Cut(output, []byte(end))
	return append(slices.Clip(before), after...), complete
}
