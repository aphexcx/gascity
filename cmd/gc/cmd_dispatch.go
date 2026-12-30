package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/suspensionstate"
	"github.com/spf13/cobra"
)

// newDispatchCmd creates the "gc dispatch" command group for inspecting
// dispatch confirmation health and running the dispatch check.
func newDispatchCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dispatch",
		Short: "Inspect dispatch confirmation status and health",
		Long: `Inspect routed ticket claim state and run the dispatch confirmation health check.

Use "gc dispatch status" to read the health file freshness and explain every
open routed ticket that is not currently claimed by a live session.

Use "gc dispatch tick" to follow up notified mail and refresh
.gc/dispatch/never-silent-health.json when [dispatch] confirm = "on" is enabled
in city.toml.`,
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
		Short: "Follow up notified mail and write the dispatch health file",
		Long: `Run one dispatch confirmation check. It writes to the city's mail and sessions:

- Notified mail whose reader has ended before acknowledging it: forwards it to
  the live session that holds the reader's ticket now, or else returns it to its
  sender ([session] park_alert_to when the sender has ended too), archives the
  original, and asks for a turn of whoever gets it.
- Notified mail a live Claude session has not acknowledged after two minutes:
  pastes one reminder into the session's prompt while it is idle.
- Ticket comments whose notice could not be sent before: mails the notice to the
  session that holds the ticket.

It also atomically writes .gc/dispatch/never-silent-health.json, which lists the
routed tickets and notified mail that are queued or overdue.

When [dispatch] confirm is not "on", tick exits 0, sends nothing and writes no
file. Use "gc dispatch status" for a check that only reads.`,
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
	var failure bytes.Buffer
	opts, cleanup, code := loadDispatchCLIOptions("gc dispatch status", false, &failure)
	if code != 0 && opts.CityPath != "" {
		printDispatchStatusFirstLine(opts, nil, stdout)
	}
	_, _ = failure.WriteTo(stderr) // best-effort stderr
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

// loadDispatchCLIOptions resolves the city, loads city.toml, and opens
// read-only city, rig, session (via cliSessionStore), and mail (via
// cliMailStore) store handles. When exitEarlyIfOff is true and [dispatch]
// confirm is not "on", it skips store opens completely.
func loadDispatchCLIOptions(cmdLabel string, exitEarlyIfOff bool, stderr io.Writer) (dispatchScanOptions, func(), int) {
	noop := func() {}
	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", cmdLabel, err) //nolint:errcheck // best-effort stderr
		return dispatchScanOptions{}, noop, 1
	}
	cfg, err := loadCityConfig(cityPath, stderr)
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
		return dispatchScanOptions{CityPath: cityPath, Cfg: cfg}, noop, 1
	}
	closers = append(closers, cityStore)

	rigStores := make(map[string]beads.Store)
	var skippedScopes, unopenedScopes []string
	openStore := openStoreForCity(cityPath)
	suspState, _ := loadSuspensionState(fsys.OSFS{}, cityPath)
	for _, rig := range cfg.Rigs {
		if strings.TrimSpace(rig.Path) == "" {
			continue
		}
		if suspensionstate.EffectiveRigSuspended(suspState, rig.Name, rig.EffectiveSuspendedOnStart()) {
			unopenedScopes = append(unopenedScopes, "rig "+rig.Name)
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

	opts := dispatchScanOptions{
		CityPath:         cityPath,
		Cfg:              cfg,
		Now:              time.Now().UTC(),
		CityStore:        cityStore,
		RigStores:        rigStores,
		SkippedScopes:    skippedScopes,
		UnopenedScopes:   unopenedScopes,
		SessionStore:     sessStore,
		MailStore:        mailStore,
		Events:           cliFactoryEventsRecorder(cityPath, cfg),
		SessionIdleProbe: buildDispatchIdleProbe(cfg, cityPath),
		SessionRunning:   buildDispatchRuntimeProbe(cfg, cityPath),
		MailTurnFunc: func(recipient, sender, messageID string) error {
			return askMailTurnInCity(cityPath, cfg, sender, messageID, nil, func(sessions beads.Store, sp runtime.Provider) (nudgeTarget, error) {
				return resolveNudgeTargetInCity(cityPath, cfg, sessions, recipient, sp)
			})
		},
	}
	return opts, cleanup, 0
}

// dispatchSessionProviderOverride is the runtime the environment names in place
// of the city's own.
func dispatchSessionProviderOverride() string {
	return strings.TrimSpace(os.Getenv("GC_SESSION"))
}

// buildDispatchIdleProbe builds a best-effort non-blocking idle snapshot probe
// for observing whether a live Claude session is currently in turn. Any
// runtime that cannot answer SnapshotIdle fails closed (known=false).
func buildDispatchIdleProbe(cfg *config.City, cityPath string) func(sessionpkg.Info) (bool, bool) {
	if cfg == nil {
		return nil
	}
	providerName := dispatchSessionProviderOverride()
	if providerName == "" {
		providerName = strings.TrimSpace(cfg.Session.Provider)
	}
	sp, err := newSessionProviderForCityByName(cfg, providerName, cfg.Session, loadedCityName(cfg, cityPath), cityPath)
	if err != nil || sp == nil {
		return nil
	}
	isp, ok := sp.(runtime.IdleSnapshotProvider)
	if !ok {
		return nil
	}
	return func(info sessionpkg.Info) (bool, bool) {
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

// runDispatchStatus prints the health check freshness line first, whatever fails
// after it, followed by explainDispatch's line for every routed ticket that no
// running session holds. It is strictly read-only.
func runDispatchStatus(opts dispatchScanOptions, stdout, stderr io.Writer) int {
	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	opts.Now = now

	health, explanations, err := buildDispatchHealth(opts)
	printDispatchStatusFirstLine(opts, health.SkippedScopes, stdout)
	for _, exp := range explanations {
		fmt.Fprintln(stdout, exp.Line) //nolint:errcheck // best-effort stdout
	}
	if err != nil {
		fmt.Fprintf(stderr, "gc dispatch status: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return 0
}

// printDispatchStatusFirstLine prints how fresh the health file is and which
// rigs this read or the last check left out.
func printDispatchStatusFirstLine(opts dispatchScanOptions, skipped []string, stdout io.Writer) {
	fmt.Fprintln(stdout, dispatchHealthStatusLine(opts.CityPath, opts.Now, skipped)) //nolint:errcheck // best-effort stdout
}

// runDispatchTick follows up notified mail and owed comment notices, computes
// the dispatch health snapshot and writes .gc/dispatch/never-silent-health.json
// atomically by rename. When [dispatch] confirm is not "on", it does nothing and
// returns 0.
func runDispatchTick(opts dispatchScanOptions, _, stderr io.Writer) int {
	if opts.Cfg == nil || !opts.Cfg.Dispatch.ConfirmEnabled() {
		return 0
	}
	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	opts.Now = now

	turns, err := runDispatchMailTick(opts, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc dispatch tick: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}

	var owed []pendingCommentTicket
	opts.VisitWork = collectPendingCommentNotices(opts, &owed)
	prevHealth, hadPrevHealth, _ := readDispatchHealth(opts.CityPath)
	health, _, err := buildDispatchHealth(opts)
	if err != nil {
		fmt.Fprintf(stderr, "gc dispatch tick: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	unread := normalizeDispatchSkippedScopes(health.SkippedScopes, opts.UnopenedScopes)
	prevHealth = prevHealth.withStoresNamed(opts.Cfg, health, unread)
	health.keepUnread(prevHealth, unread)
	if err := writeDispatchHealth(opts.CityPath, health); err != nil {
		fmt.Fprintf(stderr, "gc dispatch tick: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	emitDispatchOverdueTransitions(opts, prevHealth, hadPrevHealth, health)
	sendPendingCommentNotices(opts, owed, stderr)
	askDispatchMailTurns(opts, turns, stderr)
	return 0
}
