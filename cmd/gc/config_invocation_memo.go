package main

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

// invocationConfigMemo keeps the composed city configs of one short-lived
// command, so that its parts share one read.
//
// Composing a config opens every file of every pack the city imports, and a
// command asked for it again for each store it opened, each mailbox it resolved
// and each bd it ran: gc mail count on a bd-backed city did so 35 times.
//
// The memo is off unless a command opens a scope, and ends with it. A process
// that outlives one command (the supervisor, the controller, the nudge poller)
// never opens one and reads what it reads today. Nothing is kept between two
// commands, so the next command sees every edit. A command that is still at work
// after invocationConfigMaxAge, because it waits for a claim or for an idle
// session, reads the config again and sees an edit made meanwhile. A command that
// writes the config must not open a scope: it would not see its own change.
type invocationConfigMemo struct {
	mu      sync.Mutex
	entries map[invocationConfigKey]invocationConfigEntry
}

type invocationConfigKey struct {
	path string
	opts config.LoadOptions
}

// invocationConfigMaxAge is how long a command may go on with a config it has
// read. It spans the many reads a command makes in a row and bounds how late a
// command that goes on for minutes sees an edit. A var so that a test can count
// reads on a slow machine.
var invocationConfigMaxAge = 5 * time.Second

// invocationConfigEntry is one composed config: when it was read, how many writes
// to built-in packs there had been before that, and whether the packs had been
// brought up to date.
type invocationConfigEntry struct {
	cfg        *config.City
	prov       *config.Provenance
	readAt     time.Time
	packWrites int64
	refreshed  bool
}

// stands reports whether the files can still be taken to compose to this config.
func (e invocationConfigEntry) stands() bool {
	return e.cfg != nil && e.packWrites == builtinPackWrites.Load() && time.Since(e.readAt) < invocationConfigMaxAge
}

var activeInvocationConfigMemo atomic.Pointer[invocationConfigMemo]

// beginInvocationConfigMemo opens the scope for the rest of a one-shot command
// and returns the function that closes it. Inside an open scope it opens none
// and its end does nothing.
func beginInvocationConfigMemo() func() {
	memo := &invocationConfigMemo{entries: map[invocationConfigKey]invocationConfigEntry{}}
	if !activeInvocationConfigMemo.CompareAndSwap(nil, memo) {
		return func() {}
	}
	return func() { activeInvocationConfigMemo.CompareAndSwap(memo, nil) }
}

// invocationConfigOpen reports whether readCityConfig may answer with a config
// read a moment ago. A cache that recognizes the files by their size and time must
// not store what it works out from such a config: it would hold an old answer under
// the identity of files edited since, and find it valid until the next edit.
func invocationConfigOpen() bool {
	return activeInvocationConfigMemo.Load() != nil
}

// commandsSharingOneConfig are the commands that open an invocationConfigMemo.
// A command belongs here when it does not write the config and calls no code that
// writes through the config it was given.
var commandsSharingOneConfig = []string{
	"bd",
	"dispatch status",
	"dispatch tick",
	"hook",
	"hook current",
	"mail archive",
	"mail check",
	"mail count",
	"mail delete",
	"mail inbox",
	"mail mark-read",
	"mail mark-unread",
	"mail notify",
	"mail peek",
	"mail read",
	"mail reply",
	"mail send",
	"mail sent",
	"mail status",
	"mail thread",
	"nudge drain",
	"nudge drop",
	"nudge replay",
	"nudge status",
	"prime",
	"ready",
	"rig list",
	"rig status",
	"runtime drain",
	"runtime drain-ack",
	"runtime drain-check",
	"runtime heartbeat",
	"runtime undrain",
	"session list",
	"session nudge",
	"session peek",
	"session submit",
	"sling",
	"status",
}

// shareOneConfig opens an invocationConfigMemo around each command of root
// that is in commandsSharingOneConfig.
func shareOneConfig(root *cobra.Command) {
	for _, path := range commandsSharingOneConfig {
		cmd := subcommand(root, path)
		if cmd == nil || cmd.RunE == nil {
			continue
		}
		run := cmd.RunE
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			defer beginInvocationConfigMemo()()
			return run(cmd, args)
		}
	}
}

// subcommand returns the command at a space-separated path below root, nil when
// this root has none.
func subcommand(root *cobra.Command, path string) *cobra.Command {
	cmd := root
	for _, name := range strings.Fields(path) {
		i := slices.IndexFunc(cmd.Commands(), func(c *cobra.Command) bool { return c.Name() == name })
		if i < 0 {
			return nil
		}
		cmd = cmd.Commands()[i]
	}
	return cmd
}

// cityConfigReads counts the times readCityConfig composed a config from disk.
var cityConfigReads atomic.Int64

// readCityConfig composes the config at tomlPath, after refresh if there is one,
// or answers from the command's open invocationConfigMemo.
//
// A kept config is used while it stands. A failed read is not kept. A caller that
// asks for a refresh gets one: a config from before it only if the refresh wrote
// nothing. Each caller gets its own City with its own rig and agent lists, because
// some fill in the city's name or resolve the rigs' paths; everything deeper, and
// the provenance, is shared and only read.
func readCityConfig(fs fsys.FS, tomlPath string, opts config.LoadOptions, refresh func() error) (*config.City, *config.Provenance, error) {
	asked := refresh != nil
	if !asked {
		refresh = func() error { return nil }
	}
	memo := activeInvocationConfigMemo.Load()
	if memo == nil || !usesOSFS(fs) {
		if err := refresh(); err != nil {
			return nil, nil, err
		}
		cityConfigReads.Add(1)
		return config.LoadWithIncludesOptions(fs, tomlPath, opts)
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	key := invocationConfigKey{path: normalizePathForCompare(tomlPath), opts: opts}
	kept := memo.entries[key]
	if !kept.stands() || asked && !kept.refreshed {
		if err := refresh(); err != nil {
			return nil, nil, err
		}
		if !kept.stands() {
			packWrites := builtinPackWrites.Load()
			cityConfigReads.Add(1)
			cfg, prov, err := config.LoadWithIncludesOptions(fs, tomlPath, opts)
			if err != nil {
				return nil, nil, err
			}
			kept = invocationConfigEntry{cfg: cfg, prov: prov, readAt: time.Now(), packWrites: packWrites}
		}
		kept.refreshed = asked
		memo.entries[key] = kept
	}
	own := *kept.cfg
	own.Rigs = slices.Clone(own.Rigs)
	own.Agents = slices.Clone(own.Agents)
	return &own, kept.prov, nil
}
