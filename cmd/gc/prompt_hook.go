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
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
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
	city hookCityConfig
	// output is the length of the one text the hook prints, in bytes.
	output atomic.Int64
}

// noteHookOutput keeps the length of the text the running hook prints.
func noteHookOutput(text string) {
	if scope := activePromptHook.Load(); scope != nil {
		scope.output.Store(int64(len(text)))
	}
}

// hookOutputBytes returns the length kept by noteHookOutput, or known when the
// hook has noted none.
func hookOutputBytes(known int) int {
	if scope := activePromptHook.Load(); scope != nil {
		if n := int(scope.output.Load()); n > 0 {
			return n
		}
	}
	return known
}

// hookCityConfig is the config a hook has read. refreshed says the built-in
// packs were brought up to date before it was.
type hookCityConfig struct {
	mu        sync.Mutex
	path      string
	opts      config.LoadOptions
	refreshed bool
	cfg       *config.City
	prov      *config.Provenance
}

// activePromptHook is the scope of the hook command this process runs, nil in
// every other command.
var activePromptHook atomic.Pointer[promptHookScope]

// beginPromptHook opens the scope of a hook command. The caller defers the
// function it returns.
func beginPromptHook() func() {
	scope := &promptHookScope{}
	previous := activePromptHook.Swap(scope)
	return func() {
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

// cityConfigReads counts the times readCityConfig composed a config from disk.
var cityConfigReads atomic.Int64

// readCityConfig composes the config at tomlPath, after refresh if there is one.
//
// That opens every file of every pack the city imports, thousands of them, and a
// command does it again for each store it opens and each bd it runs. A prompt hook
// reads it once: it ends within seconds, and a config edited meanwhile is the next
// prompt's. A failed read is not kept, nor is one from before a refresh when a
// caller asks for the refresh. Each caller gets its own City and rig list, because
// some fill in the city's name or resolve the rigs' paths; the rest is shared and
// only read.
func readCityConfig(fs fsys.FS, tomlPath string, opts config.LoadOptions, refresh func() error) (*config.City, *config.Provenance, error) {
	read := func() (*config.City, *config.Provenance, error) {
		if refresh != nil {
			if err := refresh(); err != nil {
				return nil, nil, err
			}
		}
		cityConfigReads.Add(1)
		return config.LoadWithIncludesOptions(fs, tomlPath, opts)
	}
	scope := activePromptHook.Load()
	if scope == nil || !usesOSFS(fs) {
		return read()
	}
	kept := &scope.city
	kept.mu.Lock()
	defer kept.mu.Unlock()
	path := normalizePathForCompare(tomlPath)
	if kept.cfg == nil || kept.path != path || kept.opts != opts || (refresh != nil && !kept.refreshed) {
		cfg, prov, err := read()
		if err != nil {
			return nil, nil, err
		}
		kept.path, kept.opts, kept.refreshed, kept.cfg, kept.prov = path, opts, refresh != nil, cfg, prov
	}
	own := *kept.cfg
	own.Rigs = slices.Clone(own.Rigs)
	return &own, kept.prov, nil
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
