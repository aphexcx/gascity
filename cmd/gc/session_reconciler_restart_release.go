package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// restartReleaseReadTimeout bounds the listing that decides whether a
// restart-requested session may start again in the pass that stopped it. It
// protects the pass from a runtime backend that hangs, at this cost for each
// session stopped; an answer in time never waits it out.
const restartReleaseReadTimeout = 5 * time.Second

var (
	// errRuntimeNameHeld reports that a stopped runtime's name is still listed.
	errRuntimeNameHeld = errors.New("runtime name still held")
	// errRestartDraining reports that a stopped session still has a drain to
	// complete.
	errRestartDraining = errors.New("session has a drain to complete")
)

// confirmRestartRuntimeReleased returns nil once sp proves that a runtime it
// has just stopped no longer holds name. A start that finds the name held
// adopts the old runtime and drops the reset, so anything short of proof is an
// error: the name is still listed, the listing failed, or it did not answer
// within restartReleaseReadTimeout.
//
// It lists instead of asking IsRunning, which can answer from the cache entry
// the stop itself evicted and which leaves out a dead pane that still holds the
// name.
func confirmRestartRuntimeReleased(ctx context.Context, sp runtime.Provider, name string) error {
	name = strings.TrimSpace(name)
	if sp == nil || name == "" {
		return errors.New("no runtime to list")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, restartReleaseReadTimeout)
	defer cancel()

	answer := make(chan error, 1)
	go func() { answer <- runtimeNameReleased(sp, name) }()
	select {
	case err := <-answer:
		return err
	case <-ctx.Done():
		return fmt.Errorf("listing runtime %q: %w", name, ctx.Err())
	}
}

// runtimeNameReleased returns nil when a listing proves name absent. A
// server-absent answer is accepted because the caller holds a successful stop:
// stopping the only session on a tmux server takes the server down with it. Each
// backend is read on its own, since a composite provider's merged error no
// longer says which failures were absent servers.
func runtimeNameReleased(sp runtime.Provider, name string) error {
	var unproven []error
	for _, backend := range runtime.ListBackendSessions("runtime", sp, name) {
		if slices.ContainsFunc(backend.Names, func(held string) bool { return strings.TrimSpace(held) == name }) {
			return fmt.Errorf("%w: %q", errRuntimeNameHeld, name)
		}
		if backend.Err != nil && !runtime.IsRuntimeServerAbsent(backend.Err) {
			unproven = append(unproven, fmt.Errorf("%s backend: %w", backend.Label, backend.Err))
		}
	}
	if len(unproven) > 0 {
		return fmt.Errorf("listing runtime %q: %w", name, errors.Join(unproven...))
	}
	return nil
}
