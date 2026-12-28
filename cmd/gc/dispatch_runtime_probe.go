package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// dispatchRuntimeAnswerBound bounds one question to the runtime. A runtime that
// needs longer is not asked again in the same check.
const dispatchRuntimeAnswerBound = 2 * time.Second

var (
	errDispatchRuntimeSilent = errors.New("the runtime did not answer in time")
	// herdr closes the pane of an agent that exited when it is asked about it.
	errDispatchRuntimeRepairs = errors.New("the runtime cannot be asked without a change to it")
)

// dispatchRuntimeProbe asks the city's runtime whether a session is running. It
// only reads, and keeps each answer for the check that made it.
type dispatchRuntimeProbe struct {
	build func() (runtime.Provider, error) // runs at the first question
	sp    runtime.Provider
	bound time.Duration
	// speaksACP: the runtime can tell of a session on the ACP transport.
	speaksACP bool
	silent    bool
	listed    bool
	names     []string
	listErr   error
	answers   map[string][2]bool
}

// buildDispatchRuntimeProbe returns the question "is this session running, and
// is that known". Without a runtime to ask nothing is known.
func buildDispatchRuntimeProbe(cfg *config.City, cityPath string) func(sessionpkg.Info) (running, known bool) {
	ctx := sessionProviderContextForCity(cfg, cityPath, dispatchSessionProviderOverride())
	probe := newDispatchRuntimeProbe(func() (runtime.Provider, error) {
		if ctx.providerName == "herdr" {
			return nil, errDispatchRuntimeRepairs
		}
		sp, err := newSessionProviderFromContext(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("constructing session provider: %w", err)
		}
		return sp, nil
	}, dispatchRuntimeAnswerBound)
	probe.speaksACP = ctx.providerName == "acp"
	return probe.running
}

func newDispatchRuntimeProbe(build func() (runtime.Provider, error), bound time.Duration) *dispatchRuntimeProbe {
	return &dispatchRuntimeProbe{build: build, bound: bound, answers: make(map[string][2]bool)}
}

func (p *dispatchRuntimeProbe) running(info sessionpkg.Info) (running, known bool) {
	name := strings.TrimSpace(info.SessionName)
	if name == "" {
		return false, false
	}
	if p.build != nil {
		sp, err := p.build()
		p.sp, p.build = sp, nil
		p.silent = err != nil || sp == nil
		if _, routes := sp.(interface{ RouteACP(string) }); routes {
			p.speaksACP = true
		}
	}
	if !p.speaksACP && strings.EqualFold(strings.TrimSpace(info.Transport), config.SessionTransportACP) {
		return false, false
	}
	if answer, ok := p.answers[name]; ok {
		return answer[0], answer[1]
	}
	if !p.silent {
		running, known = p.observe(name)
	}
	p.answers[name] = [2]bool{running, known}
	return running, known
}

// observe believes "not running" only from a runtime that can answer: some
// providers (tmux among them) say it when they cannot tell, and their list of
// sessions then fails, as it does when their server cannot be reached. A session
// the list still shows has ended only when the provider vouches that what is left
// of it is dead. A pane whose agent has exited runs no session; a provider that
// does not know the agent's process, or cannot look, calls it alive.
func (p *dispatchRuntimeProbe) observe(name string) (running, known bool) {
	obs, status, err := runtime.ObserveLivenessBounded(context.Background(), p.sp, name, nil, p.bound)
	if errors.Is(err, context.DeadlineExceeded) {
		p.silent = true
	}
	if err != nil || status != runtime.ObservationComplete {
		return false, false
	}
	if obs.Running {
		return obs.Alive, true
	}
	if !p.listed {
		p.listed = true
		p.names, p.listErr = askDispatchRuntime(p, func() ([]string, error) { return p.sp.ListRunning("") })
	}
	if p.listErr != nil {
		return false, false
	}
	if !slices.Contains(p.names, name) {
		return false, true
	}
	checker, ok := p.sp.(runtime.DeadRuntimeSessionChecker)
	if !ok {
		return false, false
	}
	dead, err := askDispatchRuntime(p, func() (bool, error) { return checker.IsDeadRuntimeSession(name) })
	return false, err == nil && dead
}

func askDispatchRuntime[T any](p *dispatchRuntimeProbe, ask func() (T, error)) (T, error) {
	type answer struct {
		value T
		err   error
	}
	answers := make(chan answer, 1)
	go func() {
		value, err := ask()
		answers <- answer{value, err}
	}()
	late := time.NewTimer(p.bound)
	defer late.Stop()
	select {
	case got := <-answers:
		return got.value, got.err
	case <-late.C:
		p.silent = true
		var none T
		return none, errDispatchRuntimeSilent
	}
}
