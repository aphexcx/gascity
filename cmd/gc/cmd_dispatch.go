package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/suspensionstate"
	"github.com/spf13/cobra"
)

// newDispatchCmd creates the "gc dispatch" command group for inspecting
// dispatch confirmation health and running the read-only health tick.
func newDispatchCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dispatch",
		Short: "Inspect dispatch confirmation status and health",
		Long: `Inspect routed ticket claim state and run the dispatch confirmation health check.

Use "gc dispatch status" to read the health file freshness and explain every
open routed ticket that is not currently claimed by a live session.

Use "gc dispatch tick" to refresh .gc/dispatch/never-silent-health.json when
[dispatch] confirm = "on" is enabled in city.toml.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) == 0 {
				fmt.Fprintln(stderr, "gc dispatch: missing subcommand (status, tick)") //nolint:errcheck // best-effort stderr
			} else {
				fmt.Fprintf(stderr, "gc dispatch: unknown subcommand %q\n", args[0]) //nolint:errcheck // best-effort stderr
			}
			return errExit
		},
	}
	cmd.AddCommand(
		newDispatchStatusCmd(stdout, stderr),
		newDispatchTickCmd(stdout, stderr),
	)
	return cmd
}

func newDispatchStatusCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show dispatch check health and explain unclaimed routed tickets",
		Long: `Show whether the dispatch check is running and print one explanation line
for every open routed ticket that is not claimed by a live session (including
in-progress tickets whose holding session is no longer live). Read-only.`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if cmdDispatchStatus(stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func newDispatchTickCmd(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "tick",
		Short: "Run one dispatch confirmation tick and write the health file",
		Long: `Run one dispatch confirmation pass: recover or paste overdue notified mail,
record overdue transition events, and atomically write
.gc/dispatch/never-silent-health.json. When [dispatch] confirm is not "on",
tick exits 0 without writing any file.`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if cmdDispatchTick(stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
}

func cmdDispatchStatus(stdout, stderr io.Writer) int {
	opts, cleanup, code := loadDispatchCLIOptions("gc dispatch status", false, stderr)
	if code != 0 {
		return code
	}
	defer cleanup()
	return runDispatchStatus(opts, stdout, stderr)
}

func cmdDispatchTick(stdout, stderr io.Writer) int {
	opts, cleanup, code := loadDispatchCLIOptions("gc dispatch tick", true, stderr)
	if code != 0 {
		return code
	}
	if opts.Cfg != nil && !opts.Cfg.Dispatch.ConfirmEnabled() {
		return 0
	}
	defer cleanup()
	return runDispatchTick(opts, stdout, stderr)
}

// resolveDispatchCity locates the target city without triggering a full
// config load or builtin-pack/shim refresh, keeping disabled dispatch ticks
// strictly read-only.
func resolveDispatchCity() (string, error) {
	if flag := strings.TrimSpace(cityFlag); flag != "" {
		if path, err := validateCityPath(flag); err == nil {
			return path, nil
		}
		return resolveCity()
	}
	ctx, err := resolveContextMode(contextResolutionMode{cityOnly: true})
	return ctx.CityPath, err
}

// loadDispatchCLIOptions resolves the city, loads city.toml, and opens
// read-only city, rig, session (via cliSessionStore), and mail (via
// cliMailStore) store handles. When exitEarlyIfOff is true and [dispatch]
// confirm is not "on", it skips store opens completely.
func loadDispatchCLIOptions(cmdLabel string, exitEarlyIfOff bool, stderr io.Writer) (dispatchScanOptions, func(), int) {
	noop := func() {}
	cityPath, err := resolveDispatchCity()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", cmdLabel, err) //nolint:errcheck // best-effort stderr
		return dispatchScanOptions{}, noop, 1
	}
	cfg, err := loadCityConfigWithoutBuiltinPackRefresh(cityPath, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", cmdLabel, err) //nolint:errcheck // best-effort stderr
		return dispatchScanOptions{}, noop, 1
	}
	if exitEarlyIfOff && !cfg.Dispatch.ConfirmEnabled() {
		return dispatchScanOptions{CityPath: cityPath, Cfg: cfg}, noop, 0
	}

	var closers []beads.Store
	cleanup := func() {
		for _, s := range closers {
			_ = closeBeadStoreHandle(s)
		}
	}

	cityStore, err := openCityStoreAt(cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "%s: opening bead store: %v\n", cmdLabel, err) //nolint:errcheck // best-effort stderr
		return dispatchScanOptions{}, noop, 1
	}
	closers = append(closers, cityStore)

	rigStores := make(map[string]beads.Store)
	var skippedScopes []string
	openStore := openStoreForCity(cityPath)
	suspState, _ := loadSuspensionState(fsys.OSFS{}, cityPath)
	for _, rig := range cfg.Rigs {
		if suspensionstate.EffectiveRigSuspended(suspState, rig.Name, rig.EffectiveSuspendedOnStart()) || strings.TrimSpace(rig.Path) == "" {
			continue
		}
		rs, err := openStore(rig.Path)
		if err != nil {
			skippedScopes = append(skippedScopes, "rig "+rig.Name)
			continue
		}
		rigStores[rig.Name] = rs
		closers = append(closers, rs)
	}
	sort.Strings(skippedScopes)

	// Route session and mail reads through the exact same coordination-class
	// handles that sling and mail use so relocated stores are read accurately.
	sessStore := cliSessionStore(cityStore, cfg, cityPath)
	mailStore := cliMailStore(cityStore, cfg, cityPath).Store

	var recorder events.Recorder
	if exitEarlyIfOff {
		recorder = cliFactoryEventsRecorder(cityPath, cfg)
	}
	idleProbe, liveProbe := buildDispatchRuntimeProbes(cfg, cityPath)

	opts := dispatchScanOptions{
		CityPath:         cityPath,
		Cfg:              cfg,
		Now:              time.Now().UTC(),
		CityStore:        cityStore,
		RigStores:        rigStores,
		SkippedScopes:    skippedScopes,
		SessionStore:     sessStore,
		MailStore:        mailStore,
		Events:           recorder,
		SessionIdleProbe: idleProbe,
		SessionLiveProbe: liveProbe,
	}
	return opts, cleanup, 0
}

// buildDispatchRuntimeProbes opens the city's session provider once and builds
// both the best-effort idle probe (SnapshotIdle for live Claude sessions) and
// the runtime liveness probe (IsRunning for real session providers).
func buildDispatchRuntimeProbes(cfg *config.City, cityPath string) (
	idleProbe func(sessionpkg.Info) (bool, bool),
	liveProbe func(sessionpkg.Info) (bool, bool),
) {
	if cfg == nil {
		return nil, nil
	}
	providerName := strings.TrimSpace(os.Getenv("GC_SESSION"))
	if providerName == "" {
		providerName = strings.TrimSpace(cfg.Session.Provider)
	}
	sp, err := newSessionProviderForCityByName(cfg, providerName, cfg.Session, loadedCityName(cfg, cityPath), cityPath)
	if err != nil || sp == nil {
		return nil, nil
	}
	if isp, ok := sp.(runtime.IdleSnapshotProvider); ok {
		idleProbe = func(info sessionpkg.Info) (bool, bool) {
			name := strings.TrimSpace(info.SessionName)
			if name == "" {
				return false, false
			}
			idle, err := isp.SnapshotIdle(name)
			if err != nil {
				return false, false
			}
			return idle, true
		}
	}
	// In-memory fake/fail providers start empty on every CLI invocation and
	// cannot answer cross-process liveness; real providers (tmux, exec:,
	// subprocess, k8s, auto, hybrid) answer IsRunning authoritatively.
	if !strings.EqualFold(providerName, "fake") && !strings.EqualFold(providerName, "fail") {
		liveProbe = func(info sessionpkg.Info) (bool, bool) {
			name := strings.TrimSpace(info.SessionName)
			if name == "" {
				return false, false
			}
			return sp.IsRunning(name), true
		}
	}
	return idleProbe, liveProbe
}

// runDispatchStatus prints the health check freshness line first, followed by
// explainDispatch's line for every unclaimed (or holder_gone) routed ticket.
// It is strictly read-only.
func runDispatchStatus(opts dispatchScanOptions, stdout, stderr io.Writer) int {
	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	opts.Now = now

	health, explanations, err := buildDispatchHealth(opts)
	if err != nil {
		fmt.Fprintln(stdout, dispatchHealthStatusLine(opts.CityPath, now, opts.SkippedScopes)) //nolint:errcheck // best-effort stdout
		fmt.Fprintf(stderr, "gc dispatch status: %v\n", err)                                   //nolint:errcheck // best-effort stderr
		return 1
	}

	fmt.Fprintln(stdout, dispatchHealthStatusLine(opts.CityPath, now, health.SkippedScopes)) //nolint:errcheck // best-effort stdout
	for _, exp := range explanations {
		fmt.Fprintln(stdout, exp.Line) //nolint:errcheck // best-effort stdout
	}
	return 0
}

// runDispatchTick computes the read-only dispatch health snapshot and writes
// .gc/dispatch/never-silent-health.json atomically by rename. When [dispatch]
// confirm is not "on", it does nothing and returns 0.
func runDispatchTick(opts dispatchScanOptions, _, stderr io.Writer) int {
	if opts.Cfg == nil || !opts.Cfg.Dispatch.ConfirmEnabled() {
		return 0
	}
	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	opts.Now = now

	mailErr := runDispatchMailTick(opts, stderr)

	prevHealth, hadPrevHealth, _ := readDispatchHealth(opts.CityPath)
	health, _, err := buildDispatchHealth(opts)
	if err != nil {
		if mailErr != nil {
			fmt.Fprintf(stderr, "gc dispatch tick: %v\n", mailErr) //nolint:errcheck // best-effort stderr
		}
		fmt.Fprintf(stderr, "gc dispatch tick: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	health = preserveSkippedScopeOverdueItems(opts.Cfg, prevHealth, hadPrevHealth, health)
	if err := writeDispatchHealth(opts.CityPath, health); err != nil {
		if mailErr != nil {
			fmt.Fprintf(stderr, "gc dispatch tick: %v\n", mailErr) //nolint:errcheck // best-effort stderr
		}
		fmt.Fprintf(stderr, "gc dispatch tick: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	emitDispatchOverdueTransitions(opts, prevHealth, hadPrevHealth, health)
	if mailErr != nil {
		fmt.Fprintf(stderr, "gc dispatch tick: %v\n", mailErr) //nolint:errcheck // best-effort stderr
		return 1
	}
	return 0
}
