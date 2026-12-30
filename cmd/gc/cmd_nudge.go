package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/nudgepoller"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/pidutil"
	"github.com/gastownhall/gascity/internal/processgroup"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/telemetry"
	"github.com/gastownhall/gascity/internal/worker"
	"github.com/spf13/cobra"
)

const (
	defaultQueuedNudgeTTL         = 24 * time.Hour
	defaultQueuedNudgeClaimTTL    = 2 * time.Minute
	defaultQueuedNudgeRetryDelay  = 15 * time.Second
	defaultQueuedNudgeMaxAttempts = 5

	// nudgeEnqueueMaintenanceBudget bounds the wall-clock time the foreground
	// `gc sling --nudge` enqueue path spends on best-effort nudge-queue
	// maintenance (expiring/pruning stale entries) while holding the
	// withNudgeQueueState flock. Without this, maintenance does O(backlog)
	// serial store writes with no cap, so a large backlog turns a sub-second
	// foreground call into a multi-minute hang. Items skipped once the budget
	// is exceeded are left untouched for the next enqueue, the per-session
	// poller, or the doctor reaper to handle — never dropped.
	nudgeEnqueueMaintenanceBudget = 2 * time.Second

	defaultNudgePollInterval   = 2 * time.Second
	defaultNudgePollQuiescence = 3 * time.Second
	// A controller wake can legitimately take a couple of minutes when the
	// session has to rematerialize a worktree and complete startup dialog.
	defaultNudgePollStartGrace = 5 * time.Minute

	// nudgePollIdleObserveEvery bounds how many consecutive ticks the poll
	// loop may skip nudgeObserveTarget while nothing is queued for this
	// target before forcing a fresh observation anyway. obs.Running is the
	// only signal that detects a dead session, so this cadence must stay
	// small enough that an idle target still exits promptly once its session
	// ends -- it only needs to be large enough to matter, not to eliminate
	// every idle-tick observation (ga-8x82f4).
	nudgePollIdleObserveEvery = 5

	// defaultNudgePollMemLimitMB is the soft Go runtime memory limit
	// (debug.SetMemoryLimit) installed for the long-lived `gc nudge poll`
	// sidecar. The sidecar re-parses the whole-file city bead store on every
	// poll tick that sees a changed file; on the file backend a large city
	// beads.json (100MB+) inflates the heap to several hundred MB per parse and
	// the runtime otherwise retains ~2x that as unreturned arena, so RSS
	// plateaus near 1GB per sidecar (gc-3ftcq). With one sidecar per active
	// session, the fleet-wide total dominates host memory and drives OOM. The
	// limit caps that arena growth without starving a single live parse (~400MB
	// for a 124MB file). Override with nudgePollMemLimitEnv; an operator-set
	// GOMEMLIMIT takes precedence and disables this default.
	defaultNudgePollMemLimitMB = 512

	// nudgePollMemLimitEnv overrides defaultNudgePollMemLimitMB (in MiB). Set to
	// "0" to disable the soft limit entirely.
	nudgePollMemLimitEnv = "GC_NUDGE_POLL_MEMLIMIT_MB"

	// nudgePollPprofAddrEnv sets the listen address for the sidecar's pprof
	// endpoint. The endpoint only starts when GC_PPROF=1 (see api.StartPprof);
	// pass a distinct address per sidecar to avoid colliding with the
	// supervisor's pprof server on the default 127.0.0.1:6060.
	nudgePollPprofAddrEnv = "GC_NUDGE_POLL_PPROF_ADDR"

	// nudgePollFreeOSInterval throttles debug.FreeOSMemory in the poll loop so
	// idle pollers do not repeatedly discard and re-fault steady-state pages.
	nudgePollFreeOSInterval = 10 * time.Minute

	// nudgePollFreeOSMinReleasableBytes is the minimum unreleased idle heap
	// (HeapIdle - HeapReleased) required before invoking debug.FreeOSMemory.
	nudgePollFreeOSMinReleasableBytes uint64 = 64 << 20
)

var errNudgeSessionFenceMismatch = errors.New("queued nudge session fence mismatch")

// nudgeManualDropCause is the failure cause `gc nudge drop` passes to
// recordQueuedNudgeFailureWithStore. Its Is method reports equivalence to
// errNudgeSessionFenceMismatch so failedQueuedNudge's unconditional
// dead-letter branch fires on the first call, the same branch drain already
// relies on for a nudge whose target fence no longer matches, rather than
// the attempts/TTL branch, which would just requeue a fresh item instead of
// dropping it.
type nudgeManualDropCause struct{}

func (nudgeManualDropCause) Error() string { return nudgequeue.ManualDropReason }

func (nudgeManualDropCause) Is(target error) bool { return target == errNudgeSessionFenceMismatch }

var errNudgeManualDrop error = nudgeManualDropCause{}

var (
	// Test seams for cmd_nudge_test.go. Tests that replace these package
	// variables must stay serial; do not use t.Parallel in those tests.
	nudgeCityUsesManagedReconciler           = cityUsesManagedReconciler
	nudgePokeController                      = pokeController
	nudgeObserveTarget                       = workerObserveNudgeTarget
	nudgeWithdrawQueuedWaitNudges            = withdrawQueuedWaitNudges
	nudgePollDeliverQueued                   = tryDeliverQueuedNudgesByPoller
	nudgeReleaseEndedReservations            = releaseEndedNudgeReservations
	nudgePollReadMemStats                    = goruntime.ReadMemStats
	nudgePollFreeOSMemory                    = debug.FreeOSMemory
	nudgeWarningWriter             io.Writer = os.Stderr
)

// maybeFreeNudgePollOSMemory returns excess idle heap pages to the OS at most
// once per nudgePollFreeOSInterval, and only when unreleased idle heap exceeds
// nudgePollFreeOSMinReleasableBytes. This prevents periodic madvise/re-fault
// churn in idle pollers while still releasing transient spikes.
func maybeFreeNudgePollOSMemory(now time.Time, lastFreeOS *time.Time) {
	if now.Sub(*lastFreeOS) < nudgePollFreeOSInterval {
		return
	}
	*lastFreeOS = now
	var ms goruntime.MemStats
	nudgePollReadMemStats(&ms)
	if ms.HeapIdle > ms.HeapReleased && ms.HeapIdle-ms.HeapReleased > nudgePollFreeOSMinReleasableBytes {
		nudgePollFreeOSMemory()
	}
}

type nudgeDeliveryMode string

const (
	nudgeDeliveryImmediate nudgeDeliveryMode = "immediate"
	nudgeDeliveryWaitIdle  nudgeDeliveryMode = "wait-idle"
	nudgeDeliveryQueue     nudgeDeliveryMode = "queue"
)

type queuedNudge = nudgequeue.Item

type nudgeQueueState = nudgequeue.State

type nudgeTarget struct {
	holdSource string
	holdKey    string
	// reference is what a gc session nudge is about, read again before a queued
	// or held nudge is delivered. Nil delivers it unconditionally.
	reference         *nudgeReference
	cityPath          string
	cityName          string
	cfg               *config.City
	alias             string
	aliasHistory      []string
	identity          string
	transport         string
	agent             config.Agent
	resolved          *config.ResolvedProvider
	sessionID         string
	continuationEpoch string
	sessionName       string
	// resolvedSession is the session record this one call resolved, kept so
	// the rest of the call reads it instead of the store. Only the one-shot
	// gc session nudge sets it (resolveSessionNudgeTarget); a long-lived
	// target such as the nudge poller's leaves it nil and re-reads the
	// session each time.
	resolvedSession *session.Info
}

type nudgeStatusJSON struct {
	SchemaVersion string                `json:"schema_version"`
	Command       string                `json:"command"`
	CityPath      string                `json:"city_path"`
	Agent         string                `json:"agent"`
	Session       string                `json:"session"`
	SessionID     string                `json:"session_id,omitempty"`
	Counts        nudgeStatusCounts     `json:"counts"`
	Pending       []queuedNudge         `json:"pending"`
	InFlight      []queuedNudge         `json:"in_flight"`
	Dead          []queuedNudge         `json:"dead"`
	DraftHold     *nudgequeue.DraftHold `json:"draft_hold,omitempty"`

	// DispatchSkips is the dispatch tick's running, city-wide (not
	// agent-scoped) count of silent skips by reason, since the queue state
	// file was created. Omitted when empty (legacy-mode cities never
	// populate it; a fresh queue has no ticks recorded yet).
	DispatchSkips map[string]int64 `json:"dispatch_skips,omitempty"`
}

type nudgeStatusCounts struct {
	Pending  int `json:"pending"`
	InFlight int `json:"in_flight"`
	Dead     int `json:"dead"`
}

func (t nudgeTarget) agentKey() string {
	if t.alias != "" {
		return t.alias
	}
	if t.sessionID != "" {
		return t.sessionID
	}
	if qn := t.agent.QualifiedName(); qn != "" {
		return qn
	}
	if t.identity != "" {
		return t.identity
	}
	return t.sessionName
}

func (t nudgeTarget) pollerKey() string {
	// Queue items keep alias-oriented Agent values for matching/readability;
	// poller ownership prefers the concrete session ID so live generations that
	// share one runtime session name do not reuse each other's sidecar. Keep
	// the concrete-ID precedence aligned with session.PollerKeyFromBead for
	// session-bead-derived poller launches.
	if t.sessionID != "" {
		return t.sessionID
	}
	return t.agentKey()
}

func (t nudgeTarget) queueKeys() []string {
	var keys []string
	seen := map[string]bool{}
	for _, key := range []string{t.alias, t.sessionID, t.agent.QualifiedName(), t.identity, t.sessionName} {
		key = strings.TrimSpace(key)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
	}
	for _, key := range t.aliasHistory {
		key = strings.TrimSpace(key)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
	}
	return keys
}

func (t nudgeTarget) matchesQueueAgent(agent string) bool {
	agent = strings.TrimSpace(agent)
	if agent == "" {
		return false
	}
	for _, key := range t.queueKeys() {
		if key == agent {
			return true
		}
	}
	return false
}

func (t nudgeTarget) sessionTransport() string {
	if t.transport != "" {
		return t.transport
	}
	return t.agent.Session
}

func (t nudgeTarget) providerName() string {
	if t.resolved != nil && strings.TrimSpace(t.resolved.Name) != "" {
		return strings.TrimSpace(t.resolved.Name)
	}
	if strings.TrimSpace(t.agent.Provider) != "" {
		return strings.TrimSpace(t.agent.Provider)
	}
	if t.cfg != nil {
		return strings.TrimSpace(t.cfg.Workspace.Provider)
	}
	return ""
}

type queuedNudgeOptions struct {
	ID                string
	SessionID         string
	SessionName       string
	ContinuationEpoch string
	Reference         *nudgeReference
}

func newNudgeCmd(stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "nudge",
		Short: "Inspect and deliver deferred nudges",
		Long: `Inspect and deliver deferred nudges.

Deferred nudges are reminders that were queued because the target agent
was asleep or was not at a safe interactive boundary yet.`,
	}
	cmd.AddCommand(
		newNudgeStatusCmd(stdout, stderr),
		newNudgeDrainCmd(stdout, stderr),
		newNudgePollCmd(stdout, stderr),
		newNudgeDropCmd(stdout, stderr),
		newNudgeReplayCmd(stdout, stderr),
	)
	return cmd
}

func newNudgeStatusCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "status [session]",
		Short: "Show queued and dead-letter nudges for a session",
		Long: `Show queued and dead-letter nudges for a session.

A pending nudge shows its attempts, how many tries were refused, and the time
and reason of the last refusal. Refused tries do not count towards the dead
letter. A look that found the session at work changes the time and reason, not
the count. A due nudge without attempts and without a last refusal has not been
tried from the queue, or its text is pasted already and waits in the input line.

Defaults to $GC_ALIAS or $GC_SESSION_ID when run inside a session.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdNudgeStatus(args, jsonOutput, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

func newNudgeDrainCmd(stdout, stderr io.Writer) *cobra.Command {
	var inject bool
	var hookFormat string
	var toolHook bool
	cmd := &cobra.Command{
		Use:    "drain [session]",
		Short:  "Deliver queued nudges for a session",
		Long:   "Deliver queued nudges for a session. Used by runtime hooks.",
		Args:   cobra.MaximumNArgs(1),
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if toolHook {
				if len(args) != 0 || inject || hookFormat != "" {
					return fmt.Errorf("--tool-hook only reads the invoking session's tool context")
				}
				return drainToolContext(cmd.InOrStdin(), stdout, stderr)
			}
			if cmdNudgeDrainWithFormat(args, inject, hookFormat, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&inject, "inject", false, "emit <system-reminder> output for hook injection")
	cmd.Flags().StringVar(&hookFormat, "hook-format", "", "format hook output for a provider")
	cmd.Flags().BoolVar(&toolHook, "tool-hook", false, "emit active turn context for this hook event")
	return cmd
}

// drainToolContext gives the model the messages that arrived during its turn.
// It has no PreToolUse form: the client puts that hook's text beside the tool's
// result, where PostToolUse puts it too.
func drainToolContext(stdin io.Reader, stdout, stderr io.Writer) error {
	id := os.Getenv("GC_SESSION_ID")
	if os.Getenv(runtime.ToolContextEnv) != "1" || id == "" {
		return nil
	}
	var hook struct {
		Event   string `json:"hook_event_name"`
		AgentID string `json:"agent_id"`
	}
	if err := json.NewDecoder(stdin).Decode(&hook); err != nil {
		return fmt.Errorf("reading tool hook: %w", err)
	}
	// Nested agents inherit the session environment, but the parent turn
	// alone owns the conversation and its reply route.
	if hook.AgentID != "" {
		return nil
	}
	switch hook.Event {
	case "PostToolUse", "PostToolUseFailure", "Stop":
	default:
		return fmt.Errorf("unsupported tool hook %q", hook.Event)
	}
	city := os.Getenv("GC_CITY_PATH")
	written := false
	err := tmux.ConsumeToolContext(city, id, func(text string, given []tmux.ToolContextMessage) error {
		// Every event takes this form, Stop too: there the turn goes on, and
		// the transcript shows the text as it does for a tool call.
		if err := json.NewEncoder(stdout).Encode(codexHookAdditionalContext(hook.Event, text)); err != nil {
			return err
		}
		written = true
		if err := recordToolContextDeliveries(city, id, given, time.Now()); err != nil {
			fmt.Fprintf(stderr, "gc nudge drain: %v\n", err) //nolint:errcheck // best-effort stderr
		}
		return nil
	})
	if err != nil && written {
		// The client ignores the output of a hook that fails, and the model is to
		// get this one.
		fmt.Fprintf(stderr, "gc nudge drain: %v\n", err) //nolint:errcheck // best-effort stderr
		return nil
	}
	return err
}

// toolContextRecordWait bounds the wait for the queue's lock in a tool hook. The
// client waits for the hook, and drops its output when the hook's time runs out.
const toolContextRecordWait = 2 * time.Second

// recordToolContextDeliveries keeps the room lines that a hook gave the model,
// so that a hold of the session can queue those again that it never answered.
func recordToolContextDeliveries(city, id string, given []tmux.ToolContextMessage, now time.Time) error {
	given = slices.DeleteFunc(slices.Clone(given), func(m tmux.ToolContextMessage) bool {
		return m.Source == "" || m.Source == "mail" || m.CreatedAt.IsZero()
	})
	if len(given) == 0 {
		return nil
	}
	// Not withNudgeQueueState: the upkeep that follows there has no such bound.
	err := nudgequeue.WithStateWait(city, toolContextRecordWait, func(state *nudgeQueueState) error {
		for _, m := range given {
			state.RecordDelivery(nudgequeue.HeldDelivery{
				SessionID: id, Source: m.Source, Key: m.Key, Message: m.Message,
				CreatedAt: m.CreatedAt, DeliveredAt: now.UTC(), Outcome: "accepted_for_injection",
			})
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("the messages were given to the session, but not recorded: %w", err)
	}
	return nil
}

func newNudgePollCmd(stdout, stderr io.Writer) *cobra.Command {
	var sessionName string
	var interval time.Duration
	var quiescence time.Duration
	cmd := &cobra.Command{
		Use:    "poll [session]",
		Short:  "Poll and deliver queued nudges for sessions that need out-of-band delivery",
		Long:   "Poll and deliver queued nudges for sessions that need an out-of-band delivery fallback. Used internally.",
		Args:   cobra.MaximumNArgs(1),
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmdNudgePoll(args, sessionName, interval, quiescence, cmd.Flags().Changed("interval"), stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&sessionName, "session", "", "runtime session name (defaults to $GC_SESSION_NAME)")
	cmd.Flags().DurationVar(&interval, "interval", defaultNudgePollInterval, "poll interval (overrides [session] nudge_poll_interval)")
	cmd.Flags().DurationVar(&quiescence, "quiescence", defaultNudgePollQuiescence, "minimum inactivity before injecting")
	return cmd
}

func newNudgeDropCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "drop <id>...",
		Short: "Dead-letter one or more pending or in-flight nudges",
		Long: `Dead-letter one or more pending or in-flight nudges by ID.

Each dropped nudge is terminalized through the same dead-letter path a
failed delivery attempt uses, so it lands in "gc nudge status" as dead
rather than disappearing silently. Find IDs with "gc nudge status".

Dropping an in-flight nudge dead-letters it even if it was already
injected into the session but not yet acked.

This only accepts explicit nudge IDs; it does not do bulk or age-based
selection.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdNudgeDrop(args, jsonOutput, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

func cmdNudgeStatus(args []string, jsonOutput bool, stdout, stderr io.Writer) int {
	targetID := os.Getenv("GC_ALIAS")
	if targetID == "" {
		targetID = os.Getenv("GC_SESSION_ID")
	}
	if len(args) > 0 {
		targetID = args[0]
	}
	if targetID == "" {
		fmt.Fprintln(stderr, "gc nudge status: session not specified (set $GC_ALIAS/$GC_SESSION_ID or pass an alias/id)") //nolint:errcheck
		return 1
	}

	target, err := resolveNudgeTarget(targetID, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc nudge status: %v\n", err) //nolint:errcheck
		return 1
	}

	queue, err := readNudgeStatus(target.cityPath, target, time.Now(), clock.Real{})
	if err != nil {
		fmt.Fprintf(stderr, "gc nudge status: %v\n", err) //nolint:errcheck
		return 1
	}

	pending, inFlight, dead := queue.Pending, queue.InFlight, queue.Dead
	dispatchSkips := queue.DispatchSkips

	if jsonOutput {
		if err := writeCLIJSONLine(stdout, nudgeStatusJSON{
			SchemaVersion: "1",
			Command:       "nudge status",
			CityPath:      target.cityPath,
			Agent:         target.agentKey(),
			Session:       target.sessionName,
			SessionID:     target.sessionID,
			Counts: nudgeStatusCounts{
				Pending:  len(pending),
				InFlight: len(inFlight),
				Dead:     len(dead),
			},
			Pending:       nonNilQueuedNudges(pending),
			InFlight:      nonNilQueuedNudges(inFlight),
			Dead:          nonNilQueuedNudges(dead),
			DraftHold:     queue.DraftHold,
			DispatchSkips: dispatchSkips,
		}); err != nil {
			fmt.Fprintf(stderr, "gc nudge status: writing JSON: %v\n", err) //nolint:errcheck
			return 1
		}
		return 0
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "AGENT\tPENDING\tIN_FLIGHT\tDEAD\tSESSION\n") //nolint:errcheck
	_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%s\n",
		target.agentKey(), len(pending), len(inFlight), len(dead), target.sessionName)
	_ = tw.Flush()

	if hold := queue.DraftHold; hold != nil {
		_, _ = fmt.Fprintf(stdout, "\nheld     since=%s  %s\n", hold.Since.UTC().Format(time.RFC3339), draftHoldReason(*hold, pending))
	}
	if len(pending) > 0 {
		fmt.Fprintln(stdout, "") //nolint:errcheck
		for _, item := range pending {
			_, _ = fmt.Fprintf(stdout, "pending  %s  due=%s  source=%s  %s  %s\n",
				item.ID, formatDueTime(item.DeliverAfter), item.Source, formatNudgeTries(item), item.Message)
		}
	}
	if len(inFlight) > 0 {
		fmt.Fprintln(stdout, "") //nolint:errcheck
		for _, item := range inFlight {
			_, _ = fmt.Fprintf(stdout, "in-flight  %s  lease=%s  source=%s  %s\n",
				item.ID, formatDueTime(item.LeaseUntil), item.Source, item.Message)
		}
	}
	if len(dead) > 0 {
		fmt.Fprintln(stdout, "") //nolint:errcheck
		for _, item := range dead {
			_, _ = fmt.Fprintf(stdout, "dead     %s  reason=%s  source=%s  %s\n",
				item.ID, deadReason(item), item.Source, item.Message)
		}
	}
	if len(dispatchSkips) > 0 {
		fmt.Fprintln(stdout, "")                                                         //nolint:errcheck
		fmt.Fprintln(stdout, "dispatch-tick skips (city-wide, all agents, cumulative):") //nolint:errcheck
		for _, reason := range sortedNudgeDispatchSkipReasons(dispatchSkips) {
			_, _ = fmt.Fprintf(stdout, "  %s=%d\n", reason, dispatchSkips[reason])
		}
	}
	return 0
}

// draftHoldReason is what the last refused delivery of the held nudges said: what
// the hold waits for, and until when if it ends by itself. There is none to show
// while a delivery of all of them runs, or once they have left the queue.
func draftHoldReason(hold nudgequeue.DraftHold, pending []queuedNudge) string {
	var last queuedNudge
	for _, item := range pending {
		if slices.Contains(hold.Items, item.ID) && item.LastError != "" && !item.LastAttemptAt.Before(last.LastAttemptAt) {
			last = item
		}
	}
	if last.LastError == "" {
		return "the next delivery will say what it waits for"
	}
	return strings.Join(strings.Fields(last.LastError), " ")
}

// sortedNudgeDispatchSkipReasons returns counts's keys in deterministic
// (alphabetical) order for stable CLI output.
func sortedNudgeDispatchSkipReasons(counts map[string]int64) []string {
	reasons := make([]string, 0, len(counts))
	for reason := range counts {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	return reasons
}

func nonNilQueuedNudges(items []queuedNudge) []queuedNudge {
	if items == nil {
		return []queuedNudge{}
	}
	return items
}

// nudgeDropStatus classifies an ID passed to `gc nudge drop` against the
// current queue state, before the drop's write pass runs.
type nudgeDropStatus int

const (
	nudgeDropStatusNotFound nudgeDropStatus = iota
	nudgeDropStatusDroppable
	nudgeDropStatusAlreadyDead
)

type nudgeDropResult struct {
	ID      string `json:"id"`
	OK      bool   `json:"ok"`
	Outcome string `json:"outcome,omitempty"`
	Error   string `json:"error,omitempty"`
}

type nudgeDropJSON struct {
	SchemaVersion string            `json:"schema_version"`
	OK            bool              `json:"ok"`
	Command       string            `json:"command"`
	CityPath      string            `json:"city_path"`
	Results       []nudgeDropResult `json:"results"`
}

func cmdNudgeDrop(args []string, jsonOutput bool, stdout, stderr io.Writer) int {
	var ids []string
	for _, arg := range args {
		id := strings.TrimSpace(arg)
		if id == "" {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		fmt.Fprintln(stderr, "gc nudge drop: no nudge ID given") //nolint:errcheck
		return 1
	}

	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc nudge drop: %v\n", err) //nolint:errcheck
		return 1
	}
	return doNudgeDrop(cityPath, ids, jsonOutput, stdout, stderr)
}

func doNudgeDrop(cityPath string, ids []string, jsonOutput bool, stdout, stderr io.Writer) int {
	now := time.Now()
	statuses, err := classifyQueuedNudgeIDs(cityPath, ids, now)
	if err != nil {
		fmt.Fprintf(stderr, "gc nudge drop: %v\n", err) //nolint:errcheck
		return 1
	}

	var droppable []string
	for _, id := range ids {
		if statuses[id] == nudgeDropStatusDroppable {
			droppable = append(droppable, id)
		}
	}
	// Classification and the write pass take the queue lock separately -- the
	// flock is per-process and non-reentrant -- so an ID can be delivered and
	// acked in between. Report from the write pass's own dead-lettered slice
	// rather than the classification, or a nudge nobody dropped is still
	// reported as dropped.
	dropped := make(map[string]bool, len(droppable))
	if len(droppable) > 0 {
		store, opened, err := openNudgeBeadStoreOwned(cityPath)
		if err != nil {
			fmt.Fprintf(stderr, "gc nudge drop: %v\n", err) //nolint:errcheck
			return 1
		}
		defer closeBeadStoreHandle(opened) //nolint:errcheck // best-effort
		deadLettered, err := recordQueuedNudgeFailureDetailed(cityPath, store, droppable, errNudgeManualDrop, now)
		if err != nil {
			fmt.Fprintf(stderr, "gc nudge drop: %v\n", err) //nolint:errcheck
			return 1
		}
		for _, item := range deadLettered {
			dropped[item.ID] = true
		}
	}

	exit := 0
	results := make([]nudgeDropResult, 0, len(ids))
	for _, id := range ids {
		switch statuses[id] {
		case nudgeDropStatusDroppable:
			if !dropped[id] {
				exit = 1
				results = append(results, nudgeDropResult{ID: id, OK: false, Error: "no longer queued (delivered or acked concurrently)"})
				fmt.Fprintf(stderr, "gc nudge drop %s: no longer queued (delivered or acked concurrently)\n", id) //nolint:errcheck
				continue
			}
			results = append(results, nudgeDropResult{ID: id, OK: true, Outcome: "dropped"})
			if !jsonOutput {
				fmt.Fprintf(stdout, "Dropped nudge %s\n", id) //nolint:errcheck
			}
		case nudgeDropStatusAlreadyDead:
			exit = 1
			results = append(results, nudgeDropResult{ID: id, OK: false, Error: "already dead-lettered"})
			fmt.Fprintf(stderr, "gc nudge drop %s: already dead-lettered\n", id) //nolint:errcheck
		default:
			exit = 1
			results = append(results, nudgeDropResult{ID: id, OK: false, Error: "no such queued nudge"})
			fmt.Fprintf(stderr, "gc nudge drop %s: no such queued nudge\n", id) //nolint:errcheck
		}
	}

	if jsonOutput {
		if err := writeCLIJSONLine(stdout, nudgeDropJSON{
			SchemaVersion: "1",
			OK:            exit == 0,
			Command:       "nudge drop",
			CityPath:      cityPath,
			Results:       results,
		}); err != nil {
			fmt.Fprintf(stderr, "gc nudge drop: writing JSON: %v\n", err) //nolint:errcheck
			return 1
		}
	}
	return exit
}

// classifyQueuedNudgeIDs reports, for each of the given IDs, whether it is
// currently droppable (pending or in-flight), already dead-lettered, or not
// found in the queue at all. It runs the same maintenance sweep every other
// queue read does, so a since-expired or since-recovered item is classified
// against current state rather than a stale snapshot.
func classifyQueuedNudgeIDs(cityPath string, ids []string, now time.Time) (map[string]nudgeDropStatus, error) {
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	statuses := make(map[string]nudgeDropStatus, len(ids))
	err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		if err := tidyNudgeQueue(cityPath, state, now, noMaintenanceDeadline(), clock.Real{}); err != nil {
			return err
		}
		for _, item := range state.Pending {
			if want[item.ID] {
				statuses[item.ID] = nudgeDropStatusDroppable
			}
		}
		for _, item := range state.InFlight {
			if want[item.ID] {
				statuses[item.ID] = nudgeDropStatusDroppable
			}
		}
		for _, item := range state.Dead {
			if want[item.ID] {
				statuses[item.ID] = nudgeDropStatusAlreadyDead
			}
		}
		return nil
	})
	return statuses, err
}

func cmdNudgeDrainWithFormat(args []string, inject bool, hookFormat string, stdout, stderr io.Writer) int {
	// --inject writes a <system-reminder> straight into a provider's system
	// prompt, and gc stages the overlays that call it into the session work
	// directory — commonly a city or rig root — so a human who opens the same
	// provider there gets them too. With no gc identity this did not come from
	// a session gc started, so there is no session to drain for. Naming a
	// session explicitly is a deliberate request and is still served; the plain
	// non-inject form is the human-facing one and is untouched (#5304).
	if inject && len(args) == 0 && !hookHasManagedIdentity() {
		return 0
	}
	if inject {
		defer beginPromptHook()()
	}
	// On every prompt, emit a live clock (operator-local + UTC + epoch) and
	// the agent's active formula step (if any) as UserPromptSubmit hook context.
	// When a nudge also fires we fold everything into that nudge's single
	// provider-formatted payload (see the combined write below); otherwise this
	// deferred fallback emits clock+step on their own. Either way exactly one
	// provider hook context is written per invocation, so JSON formats
	// (codex/gemini) stay one valid document rather than two concatenated objects.
	// See clock_inject.go and wisp_step_inject.go.
	var wispExtra string // set after target resolution; captured by defer closure
	// wispDelivered records the once-per-step marker; it runs only after the
	// payload carrying the full step has been written successfully.
	var wispDelivered func()
	// step is where both come from. giveBack returns to the queue the claimed
	// nudges this output has no room for (makeRoom), once it is out.
	var step promptStepInjection
	var giveBack func()
	emittedHookContext := false
	var injectPrefix string
	var contextHookInput []byte
	// conversationID is the provider's own session id from the hook stdin; it
	// keys the once-per-step formula injection (wisp_step_inject_once.go).
	var conversationID string
	if inject {
		// Read the provider hook input once (UserPromptSubmit JSON on stdin,
		// pipe-only — see readHookStdin) and build the shared inject prefix:
		// the clock line plus, when context pressure crosses its threshold,
		// the context-usage guidance (see context_inject.go).
		contextHookInput = readHookStdin()
		injectPrefix = clockInjectLine()
		conversationID = hookConversationID(contextHookInput)
		defer func() {
			if !emittedHookContext {
				line := injectPrefix + wispExtra
				if line != "" {
					if err := writeProviderHookContextForEvent(stdout, hookFormat, "UserPromptSubmit", line); err == nil {
						endHookOutput(stdout)
						if wispDelivered != nil {
							wispDelivered()
						}
					}
				}
			}
			if giveBack != nil {
				giveBack()
			}
		}()
	}
	targetID := os.Getenv("GC_ALIAS")
	if targetID == "" {
		targetID = os.Getenv("GC_SESSION_ID")
	}
	if len(args) > 0 {
		targetID = args[0]
	}
	if targetID == "" {
		if inject {
			injectPrefix += contextInjectLine(contextHookInput)
			return 0
		}
		fmt.Fprintln(stderr, "gc nudge drain: session not specified (set $GC_ALIAS/$GC_SESSION_ID or pass an alias/id)") //nolint:errcheck
		return 1
	}

	target, err := resolveDrainTarget(targetID, inject && len(args) == 0, stderr)
	if err != nil {
		if inject {
			injectPrefix += contextInjectLine(contextHookInput)
			return 0
		}
		fmt.Fprintf(stderr, "gc nudge drain: %v\n", err) //nolint:errcheck
		return 1
	}
	if inject {
		injectPrefix += contextInjectLineForAdvisory(contextHookInput, target.cfg.AgentDefaults.ContextAdvisory, target.agent.ContextAdvisory)
		// Full step on first sight (or a step change), a one-line pointer on
		// every prompt after that — see wisp_step_inject_once.go and inject_shown_step.go.
		step = prepareStepInjectionForPrompt(
			target, targetID, hookFormat,
			contextHookInput, conversationID,
		)
		wispExtra, wispDelivered = step.text, step.delivered
	}

	now := time.Now()
	// The drain hands text over without reading the pane, so it leaves a
	// nudge that a tmux delivery was already attempted for, and the nudges
	// waiting behind it, to the poller (claimFreshQueuedNudgesForTarget).
	claim := claimFreshQueuedNudgesForTarget
	if inject {
		claim = claimHookNudgesForTarget
	}
	items, err := claim(target.cityPath, target, now)
	if err != nil {
		if inject {
			return 0
		}
		fmt.Fprintf(stderr, "gc nudge drain: %v\n", err) //nolint:errcheck
		return 1
	}
	if len(items) == 0 {
		if inject {
			return 0
		}
		return 1
	}
	deliveryStore := openNudgeBeadStore(target.cityPath)
	// Two-store split: the nudge-queue delivery store stays on the nudges class
	// (openNudgeBeadStore), while the session-class ops — wait-bead reads in
	// splitQueuedNudgesForDelivery and the last-nudge-delivered stamp — route
	// through the session store. Identity today (single backend).
	deliverySessStore := cliSessionStore(deliveryStore.Store, target.cfg, target.cityPath)
	var deliverySessFront *session.Store
	var deliveryMailProvider mail.Provider
	if deliveryStore.Store != nil {
		deliverySessFront = sessionFrontDoor(deliverySessStore)
		// Same split for the mail gate: the message re-read in
		// splitQueuedNudgesForDelivery is messaging-class (cliMailStore), while the
		// provider's session-addressing half reuses the session store resolved above.
		deliveryMailProvider = newMailProviderWithSessionStore(cliMailStore(deliveryStore.Store, target.cfg, target.cityPath).Store, deliverySessStore)
	}
	items, rejected := splitQueuedNudgesForTarget(target, items)
	if len(rejected) > 0 {
		_ = recordQueuedNudgeFailureWithStore(target.cityPath, deliveryStore, queuedNudgeIDs(rejected), errNudgeSessionFenceMismatch, time.Now())
	}
	candidates := items
	release := func(items []queuedNudge) error {
		return releaseQueuedNudgeClaims(target.cityPath, queuedNudgeIDs(items))
	}
	if inject {
		release = func(items []queuedNudge) error {
			return giveBackNudgeClaims(target.cityPath, items, nudgeQueueLockWait)
		}
		deliveryMailProvider = readNudgeMailAhead(deliveryMailProvider, candidates)
	}
	items, blocked, err := splitQueuedNudgesForDelivery(target, sessionFrontDoor(deliverySessStore), deliveryMailProvider, candidates)
	if err != nil {
		// Release the claims so the next drain or poller pass retries
		// promptly instead of waiting out the in-flight lease.
		_ = release(candidates)
		if inject {
			fmt.Fprintf(stderr, "gc nudge drain: validating claimed nudges: %v\n", err) //nolint:errcheck
			return 0
		}
		fmt.Fprintf(stderr, "gc nudge drain: validating claimed nudges: %v\n", err) //nolint:errcheck
		return 1
	}
	if len(blocked) > 0 {
		if inject {
			err = withdrawBlockedQueuedNudges(blocked, func(items []queuedNudge, reason string) error {
				return withdrawHookNudges(target.cityPath, deliveryStore, items, reason)
			})
		} else {
			err = terminalizeBlockedQueuedNudges(target.cityPath, blocked)
		}
		if err != nil {
			// A surviving subset may share an earlier paste with the canceled
			// items. Do not deliver it until withdrawal revokes that paste.
			relErr := release(candidates)
			fmt.Fprintf(stderr, "gc nudge drain: withdrawing blocked nudges: %v\n", errors.Join(err, relErr)) //nolint:errcheck
			if inject {
				return 0
			}
			return 1
		}
	}
	items = notePossibleRepeats(items)
	var held []queuedNudge
	if step.limited && len(items) > 0 {
		items, held = step.makeRoom(injectPrefix, items)
		wispExtra, wispDelivered = step.text, step.delivered
		giveBack = func() {
			if err := release(held); err != nil {
				fmt.Fprintf(stderr, "gc nudge drain: giving back nudges that did not fit: %v\n", err) //nolint:errcheck
			}
		}
	}
	if len(items) == 0 {
		if inject {
			return 0
		}
		return 1
	}

	var out string
	if inject {
		out = formatNudgeInjectOutput(items)
	} else {
		out = formatNudgeRuntimeMessage(items)
	}
	var writeErr, ackErr error
	var owed []nudgequeue.DeliveredShadow
	acked, waits := splitWaitNudges(items)
	if inject {
		// Fold the clock and active formula step into the nudge so a single
		// provider-formatted payload carries all; this is the one place the
		// combined context is written.
		emittedHookContext = true
		hookStep(target.cityPath, func() []queuedNudge {
			writeErr = writeProviderHookContextForEvent(stdout, hookFormat, "UserPromptSubmit", injectPrefix+out+wispExtra)
			if writeErr != nil {
				return slices.Concat(held, items)
			}
			endHookOutput(stdout)
			owed, ackErr = ackHookNudges(target.cityPath, acked, target.sessionID)
			return held
		})
		if writeErr == nil && wispDelivered != nil {
			wispDelivered()
		}
	} else {
		_, writeErr = io.WriteString(stdout, out)
	}
	if writeErr != nil {
		_ = recordQueuedNudgeFailureWithStore(target.cityPath, deliveryStore, queuedNudgeIDs(items), writeErr, time.Now())
		if inject {
			return 0
		}
		fmt.Fprintf(stderr, "gc nudge drain: writing output: %v\n", writeErr) //nolint:errcheck
		return 1
	}
	if inject {
		if ackErr != nil {
			fmt.Fprintf(stderr, "gc nudge drain: recording injection ack: %v\n", ackErr) //nolint:errcheck
			return 0
		}
		if len(waits) > 0 {
			if err := settleHookWaits(target.cityPath, deliveryStore, waits, target.sessionID); err != nil {
				fmt.Fprintf(stderr, "gc nudge drain: recording injection ack: %v\n", err) //nolint:errcheck
			}
		}
		closeHookNudges(target.cityPath, deliveryStore, acked, owed)
		stampLastNudgeDeliveredAt(deliverySessFront, target.sessionID, time.Now())
		return 0
	}
	if err := ackQueuedNudges(target.cityPath, queuedNudgeIDs(items), target.sessionID); err != nil {
		fmt.Fprintf(stderr, "gc nudge drain: %v\n", err) //nolint:errcheck
		return 1
	}
	stampLastNudgeDeliveredAt(deliverySessFront, target.sessionID, time.Now())
	return 0
}

// resolveDrainTarget resolves the session a drain delivers to. A hook drains
// for the session it runs in, which it knows by id; anything else names one.
func resolveDrainTarget(identifier string, own bool, stderr io.Writer) (nudgeTarget, error) {
	if !own {
		return resolveNudgeTarget(identifier, stderr)
	}
	cityPath, err := resolveCity()
	if err != nil {
		return nudgeTarget{}, err
	}
	// Before the session's record, so that both use one read of the config.
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		return nudgeTarget{}, err
	}
	seat, ok, err := readLiveOwnSeat(cityPath)
	if err != nil {
		return nudgeTarget{}, err
	}
	if !ok {
		return resolveNudgeTarget(identifier, stderr)
	}
	return resolveNudgeTargetFromSessionInfo(cityPath, cfg, seat.info), nil
}

func queuedNudgeOptionsFromTarget(target nudgeTarget) queuedNudgeOptions {
	return queuedNudgeOptions{
		SessionID:         target.sessionID,
		SessionName:       target.sessionName,
		ContinuationEpoch: target.continuationEpoch,
		Reference:         target.reference,
	}
}

// configureNudgePollRuntime bounds the long-lived nudge-poll sidecar's memory
// footprint and, when GC_PPROF=1, exposes a pprof endpoint for diagnosing it.
//
// Root cause (gc-3ftcq): each poll tick that observes a changed city beads.json
// re-parses the entire whole-file store. On the file backend a 100MB+ beads.json
// parses to ~400MB of live heap, and across reparses the Go runtime retains the
// arena (default GOGC headroom), so RSS plateaus near 1GB per sidecar. One
// sidecar runs per active session, so the fleet total is the dominant host-OOM
// driver. A soft memory limit makes the GC return freed arena to the OS instead
// of holding ~2x headroom; the per-parse working set itself is irreducible
// without a query-capable read path (tracked as follow-up).
//
// It returns a cleanup func the caller must defer.
func configureNudgePollRuntime(stderr io.Writer) func() {
	// Respect an operator-provided GOMEMLIMIT; debug.SetMemoryLimit would
	// otherwise silently override it. Only install our default when none is set.
	if strings.TrimSpace(os.Getenv("GOMEMLIMIT")) == "" {
		limitMB := defaultNudgePollMemLimitMB
		if raw := strings.TrimSpace(os.Getenv(nudgePollMemLimitEnv)); raw != "" {
			switch v, err := strconv.Atoi(raw); {
			case err != nil || v < 0:
				// An unparseable or negative override is almost certainly an
				// operator typo (e.g. "512mb"). Warn instead of silently
				// falling back so the misconfiguration is visible; "0" remains
				// a valid, intentional disable handled by the v>0 check below.
				fmt.Fprintf(stderr, "gc nudge poll: ignoring invalid %s=%q; using default %dMiB\n", //nolint:errcheck
					nudgePollMemLimitEnv, raw, defaultNudgePollMemLimitMB)
			default:
				limitMB = v
			}
		}
		if limitMB > 0 {
			debug.SetMemoryLimit(int64(limitMB) * 1024 * 1024)
		}
	}

	srv, err := api.StartPprof(strings.TrimSpace(os.Getenv(nudgePollPprofAddrEnv)))
	if err != nil {
		// pprof is a diagnostic nicety; a bind failure (e.g. address already in
		// use by another sidecar) must not stop the poller from delivering.
		fmt.Fprintf(stderr, "gc nudge poll: pprof: %v\n", err) //nolint:errcheck
	}
	if srv == nil {
		return func() {}
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx) //nolint:errcheck // best-effort shutdown on exit
	}
}

// resolveNudgePollInterval picks the poller cycle interval: an explicitly
// passed --interval flag wins; otherwise a positive [session]
// nudge_poll_interval from the city config; otherwise the passed default.
func resolveNudgePollInterval(cityPath string, flagValue time.Duration, flagExplicit bool) time.Duration {
	if flagExplicit {
		return flagValue
	}
	cfg, err := loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
	if err != nil || cfg == nil {
		return flagValue
	}
	if d := cfg.Session.NudgePollIntervalDuration(); d > 0 {
		return d
	}
	return flagValue
}

func cmdNudgePoll(args []string, sessionName string, interval, quiescence time.Duration, intervalExplicit bool, _ io.Writer, stderr io.Writer) int {
	targetID := os.Getenv("GC_ALIAS")
	if targetID == "" {
		targetID = os.Getenv("GC_SESSION_ID")
	}
	if len(args) > 0 {
		targetID = args[0]
	}
	if targetID == "" {
		fmt.Fprintln(stderr, "gc nudge poll: session not specified (set $GC_ALIAS/$GC_SESSION_ID or pass an alias/id)") //nolint:errcheck
		return 1
	}
	target, err := resolveNudgeTarget(targetID, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc nudge poll: %v\n", err) //nolint:errcheck
		return 1
	}
	if sessionName != "" {
		target.sessionName = sessionName
	}
	if target.sessionName == "" {
		fmt.Fprintln(stderr, "gc nudge poll: session name unavailable") //nolint:errcheck
		return 1
	}
	interval = resolveNudgePollInterval(target.cityPath, interval, intervalExplicit)

	release, err := acquireNudgePollerLease(target.cityPath, target.sessionName, target.pollerKey())
	if err != nil {
		if errors.Is(err, errNudgePollerRunning) {
			return 0
		}
		fmt.Fprintf(stderr, "gc nudge poll: %v\n", err) //nolint:errcheck
		return 1
	}
	defer release()

	stopRuntime := configureNudgePollRuntime(stderr)
	defer stopRuntime()

	sp, err := newSessionProvider()
	if err != nil {
		fmt.Fprintf(stderr, "gc nudge poll: %v\n", err) //nolint:errcheck
		return 1
	}
	observeSP := newControllerRuntimeLivenessProvider(target.cityPath, sp)
	stores, err := openNudgePollStores(target.cityPath, target.cfg)
	if err != nil || stores.nudges.Store == nil {
		fmt.Fprintf(stderr, "gc nudge poll: opening the nudge store for %q: %v\n", target.agentKey(), err) //nolint:errcheck
		return 1
	}
	// This process writes through the stores it opened here for the life of
	// its session, and the controller's stand-down cannot fence them (the latch
	// is per process), so it runs the same checks itself (WI-5).
	standDown := newNudgePollStandDownGuard(target.cityPath, stores, stderr)
	clk := nudgePollClock
	if clk == nil {
		clk = clock.Real{}
	}
	storeTimer := newNudgePollStoreTimer(clk)
	backoff := newNudgePollBackoff(interval, nudgePollMaxBackoff, nudgePollSlowStoreThreshold)
	statePath := nudgequeue.StatePath(target.cityPath)
	wakeCh, stopQueueWatch := startNudgeQueueWatcher(target.cityPath)
	defer stopQueueWatch()

	queue := nudgePollQueue{target: target, stderr: stderr}
	var missingSince time.Time
	lastFreeOS := clk.Now()
	lastObserveAt := clk.Now()
	var idleTicksSinceObserve int
	for {
		// Return excess idle heap pages to the OS on a coarse cadence and only
		// when unreleased idle heap exceeds nudgePollFreeOSMinReleasableBytes,
		// avoiding minor page-fault churn right before reading queue state.
		maybeFreeNudgePollOSMemory(clk.Now(), &lastFreeOS)

		// Drain any prior wake signal and capture the queue file signature
		// before inspecting the queue so a write racing with this check leaves
		// a fresh signal and/or stat delta instead of being missed across the
		// next sleep.
		drainNudgeWake(wakeCh)
		stateSig := nudgeQueueFileSignature(statePath)

		// Cheap gate, read before paying for the expensive observe/deliver
		// pair: this target's queue state alone (no tmux/session probe, no
		// store read) tells us whether there is anything to deliver this tick.
		// When nothing is due, most ticks skip observation entirely -- but
		// never for longer than nudgePollIdleObserveEvery configured intervals
		// of wall-clock time (or one backed-off interval), whatever queue
		// notifications arrive, so a poller whose session died while its queue
		// sat empty still notices and exits instead of being immortalized
		// (ga-8x82f4).
		now := clk.Now()
		if now.Before(lastObserveAt) {
			lastObserveAt = now
		}
		hasDue, nextDueAt := queue.status(now)
		if !hasDue {
			nudgeInputRests.forget(target)
		}
		observeThisTick := hasDue
		idleCadence := nudgePollIdleObserveCadence(interval, backoff.Current())
		if !observeThisTick {
			if now.Sub(lastObserveAt) >= idleCadence ||
				idleTicksSinceObserve >= nudgePollIdleObserveEvery ||
				(backoff.BackedOff() && idleTicksSinceObserve >= 1) {
				observeThisTick = true
			}
		}
		if !observeThisTick {
			sleepDur := nudgePollIdleSleepDuration(backoff.Current(), nextDueAt, now)
			if livenessRemaining := lastObserveAt.Add(idleCadence).Sub(now); livenessRemaining < sleepDur {
				sleepDur = livenessRemaining
			}
			if sleepDur > 0 {
				woke := nudgePollWaitFunc(sleepDur, wakeCh, interval, statePath, stateSig)
				if !woke && sleepDur >= backoff.Current() {
					idleTicksSinceObserve++
				}
			}
			continue
		}
		idleTicksSinceObserve = 0

		// A due-work tick reads the bead store, and on a stopped city that read
		// restarts the bd and Dolt servers `gc stop` just retired (#6857). The
		// check reads no store, so an idle tick stays free of store calls.
		if nudgePollCityStopped(target, observeSP) {
			fmt.Fprintf(stderr, "gc nudge poll: city controller and session %q are not running; exiting and leaving queued nudges for the next start\n", target.sessionName) //nolint:errcheck
			return 0
		}
		// Idle ticks observe liveness from the runtime alone (nil store) so an
		// idle poller issues zero store calls. Due-work ticks read the session
		// store once and reuse that observation in delivery.
		var observeStore, timedStore, timedSessStore beads.Store
		if hasDue {
			// Only a tick with a nudge due writes, so an idle tick checks
			// nothing. The check runs before the observe read, so a store the
			// library fenced on its own is reopened before anything reads it.
			standDown.tick()
			// The stand-down check may have reopened the stores, so the timed
			// views are taken from the stores as they stand on this tick. The
			// session-class store serves the observe read; the raw nudges
			// store keeps flowing to the queue-delivery path.
			timedStore = wrapTimedBeadStore(stores.nudges.Store, storeTimer)
			timedSessStore = wrapTimedBeadStore(stores.sessions, storeTimer)
			observeStore = timedSessStore
		}
		storeTimer.BeginTick()
		obs, err := nudgeObserveTarget(target, observeStore, observeSP)
		lastObserveAt = clk.Now()
		if err != nil {
			if saw, maxDur := storeTimer.EndTick(); saw {
				backoff.RecordDuration(maxDur)
			}
			fmt.Fprintf(stderr, "gc nudge poll: %v\n", err) //nolint:errcheck
			// Transient observation failures (store hiccup, runtime probe
			// race) must not kill the poller while queued work is pending:
			// for an idle session this sidecar is the only delivery path, so
			// exiting here strands the queue until something re-launches a
			// poller. Reuse the missing-session grace window; persistent
			// failures still exit once it elapses or the queue drains.
			now := lastObserveAt
			if shouldKeepNudgePollerAlive(target, missingSince, now) {
				if missingSince.IsZero() {
					missingSince = now
				}
				if hasDue {
					nudgePollWaitFunc(interval, nil, 0, "", nudgeQueueFileSig{})
				} else if sleepDur := nudgePollIdleSleepDuration(backoff.Current(), nextDueAt, now); sleepDur > 0 {
					woke := nudgePollWaitFunc(sleepDur, wakeCh, interval, statePath, stateSig)
					if !woke && sleepDur >= backoff.Current() {
						idleTicksSinceObserve++
					}
				}
				continue
			}
			return 1
		}
		if !obs.Running {
			if saw, maxDur := storeTimer.EndTick(); saw {
				backoff.RecordDuration(maxDur)
			}
			now := lastObserveAt
			if shouldKeepNudgePollerAlive(target, missingSince, now) {
				if missingSince.IsZero() {
					missingSince = now
				}
				if hasDue {
					nudgePollWaitFunc(interval, nil, 0, "", nudgeQueueFileSig{})
				} else if sleepDur := nudgePollIdleSleepDuration(backoff.Current(), nextDueAt, now); sleepDur > 0 {
					woke := nudgePollWaitFunc(sleepDur, wakeCh, interval, statePath, stateSig)
					if !woke && sleepDur >= backoff.Current() {
						idleTicksSinceObserve++
					}
				}
				continue
			}
			return 0
		}
		missingSince = time.Time{}
		if !hasDue {
			if saw, maxDur := storeTimer.EndTick(); saw {
				backoff.RecordDuration(maxDur)
			}
			// Observed from the runtime only to satisfy the idle-cadence
			// liveness check above; the cheap gate already established there is
			// nothing to deliver. Re-evaluate any future deadline against the
			// post-observation clock so observation latency is not added on top.
			if sleepDur := nudgePollIdleSleepDuration(backoff.Current(), nextDueAt, lastObserveAt); sleepDur > 0 {
				woke := nudgePollWaitFunc(sleepDur, wakeCh, interval, statePath, stateSig)
				if !woke && sleepDur >= backoff.Current() {
					idleTicksSinceObserve++
				}
			}
			continue
		}
		delivered, pollErr := nudgePollDeliverQueued(target, timedStore, timedSessStore, sp, quiescence, obs)
		if saw, maxDur := storeTimer.EndTick(); saw {
			backoff.RecordDuration(maxDur)
		}
		atWork := errors.Is(pollErr, errNudgeSessionAtWork)
		if pollErr != nil && !atWork {
			fmt.Fprintf(stderr, "gc nudge poll: %v\n", pollErr) //nolint:errcheck
		}
		if delivered {
			lastObserveAt = clk.Now()
			continue
		}
		// Mirror dispatchAllQueuedNudges' skip accounting (nudge_dispatcher.go),
		// gate included: "not-delivered" means this target HAD due queued work
		// and still got nothing this tick -- most commonly
		// tryDeliverQueuedNudgesByPoller's quiescence gate rejecting a
		// continuously busy session. A running session with nothing queued is
		// the dispatcher's separate "not-matched" class and is deliberately not
		// counted here: the poll loop never exits while the session runs, so
		// counting it would turn this into a tick counter and take the queue
		// flock every interval. See #5317. Re-checked fresh (not reusing the
		// pre-observe hasDue above) because the delivery attempt just run can
		// itself have consumed the only due item.
		// A draft refusal just moved the retry into backoff. It still
		// needs the same backlog check as a skip before the first claim.
		if due, _ := queue.status(clk.Now()); due || isNudgeDraftHold(pollErr) {
			skipReason := "not-delivered"
			if pollErr != nil && !atWork {
				skipReason = "not-delivered-error"
			}
			if recErr := recordNudgeDispatchSkips(target.cityPath, map[string]int64{skipReason: 1}, undeliveredNudges{target: target, cause: pollErr}); recErr != nil {
				fmt.Fprintf(stderr, "gc nudge poll: recording dispatch skip counter: %v\n", recErr) //nolint:errcheck
			}
		}
		// Due work was not delivered (for example behind the quiescence gate,
		// a released claim, or a held/fenced item): wait one full configured
		// interval without waking on queue notifications (including our own
		// state.json write above) so delivery retries never spin.
		nudgePollWaitFunc(interval, nil, 0, "", nudgeQueueFileSig{})
	}
}

func shouldKeepNudgePollerAlive(target nudgeTarget, missingSince, now time.Time) bool {
	// Lock-free read (ga-2kzci3 FR5): this is a liveness check, not a
	// maintenance operation, and must not wait on the queue's writer lock.
	pending, inFlight, _, err := listQueuedNudgesForTargetSnapshot(target.cityPath, target, now)
	if err != nil || (len(pending) == 0 && len(inFlight) == 0) {
		return false
	}
	if missingSince.IsZero() {
		return true
	}
	return now.Sub(missingSince) < defaultNudgePollStartGrace
}

func deliverSessionNudgeWithWorker(target nudgeTarget, store beads.Store, sp runtime.Provider, message string, mode nudgeDeliveryMode, jsonOutput bool, stdout, stderr io.Writer) int {
	held, err := nudgequeue.HoldDelivery(target.cityPath, nudgequeue.HeldDelivery{
		SessionID: target.sessionID, Source: firstNonEmpty(target.holdSource, "session"),
		Key: target.holdKey, Reference: target.reference, Message: message, CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		fmt.Fprintf(stderr, "gc session nudge: checking session hold: %v\n", err) //nolint:errcheck
		return 1
	}
	if held {
		return writeQueuedSessionNudgeResult(target, mode, jsonOutput, "", stdout, stderr)
	}
	if mode == nudgeDeliveryQueue {
		return queueSessionNudgeWithWorker(target, store, sp, message, mode, jsonOutput, "", stdout, stderr)
	}
	// Two-store split: the raw store keeps threading the nudge-enqueue currency,
	// while the session-class observe/handle reads below route through sessStore.
	// nil store -> cliSessionStore returns nil (identity), preserving the
	// store-less WithProvider path.
	sessStore := cliSessionStore(store, target.cfg, target.cityPath)
	queueManagedWake, err := shouldQueueManagedNudgeWake(target, store, sp)
	if err != nil {
		fmt.Fprintf(stderr, "gc session nudge: %v\n", err) //nolint:errcheck
		return 1
	}
	if queueManagedWake {
		return queueManagedSessionNudgeWake(target, store, message, mode, jsonOutput, stdout, stderr)
	}
	// Never type into a pending permission prompt (#2892): its highlighted
	// "❯ 1. Yes" reads as an idle composer, and the nudge's Enter would
	// approve the tool call. wait-idle already means "deliver at a safe
	// boundary", so queue it behind the prompt; immediate cannot wait, so
	// refuse with an explanation.
	pending, err := nudgeTargetPendingInteraction(target, sessStore, sp, mode, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc session nudge: %v\n", err) //nolint:errcheck
		return 1
	}
	if pending != nil {
		// Nothing was typed, so there is no live attempt whose identity the
		// queued nudge has to keep.
		return refuseOrQueueNudgeBehindPendingInteraction(target, store, sp, message, mode, jsonOutput, describeWorkerPendingInteraction(pending), false, "", stdout, stderr)
	}
	// A wait-idle nudge to a RUNNING-but-busy target must not block the caller in
	// the worker's synchronous WaitForIdle (runtimeHandleWaitIdleTimeout, 30s):
	// the session never reports idle for the whole window, so the caller stalls
	// ~30s while the city store's Dolt connection sits idle in scope and gets
	// reaped server-side ("[mysql] unexpected EOF"). Detect "busy" without
	// blocking (LastActivity, the same quiescence signal the nudge poller uses)
	// and queue immediately instead — the supervisor dispatcher (or the
	// per-session poller in legacy mode) delivers at the next idle boundary, off
	// the caller's critical path. An idle target still delivers live below (its
	// WaitForIdle returns promptly); an unknown LastActivity is treated as
	// not-busy so untracked sessions keep the existing behavior.
	//
	// Restrict this to the claude, non-ACP transport — the ONLY case
	// RuntimeHandle.nudgeWaitIdle actually blocks on WaitForIdle. ACP delivers
	// live in-process and non-claude returns immediately (see
	// internal/worker/runtime_handle.go nudgeWaitIdle), so short-circuiting
	// those would needlessly downgrade live delivery to queued. (gco-90ui)
	if mode == nudgeDeliveryWaitIdle && target.sessionTransport() != "acp" && target.providerName() == "claude" {
		if obs, obsErr := nudgeObserveTarget(target, sessStore, sp); obsErr == nil && obs.Running && nudgeObservationBusy(obs) {
			return queueSessionNudgeWithWorker(target, store, sp, message, mode, jsonOutput, worker.NudgeUndeliveredNoIdleBoundary, stdout, stderr)
		}
	}
	delivery, ok := workerNudgeDeliveryForMode(mode)
	if !ok {
		fmt.Fprintf(stderr, "gc session nudge: unknown delivery mode %q\n", mode) //nolint:errcheck
		return 1
	}
	handle, err := workerHandleForNudgeTarget(target, sessStore, sp)
	if err != nil {
		fmt.Fprintf(stderr, "gc session nudge: %v\n", err) //nolint:errcheck
		return 1
	}
	retryID := ""
	if mode == nudgeDeliveryWaitIdle {
		retryID = newQueuedNudgeWithOptions(target.agentKey(), message, "session", time.Now(), queuedNudgeOptionsFromTarget(target)).ID
	}
	result, err := handle.Nudge(context.Background(), worker.NudgeRequest{
		DeliveryID: retryID,
		Text:       message,
		Delivery:   delivery,
		// The source the queue names for this nudge (queueSessionNudgeWithWorker).
		// A wait-idle attempt pastes a reminder block that names it, and a nudge
		// queued after that paste is delivered under the paste's identity: its
		// delivery resumes the paste only when it asks for the same bytes.
		Source: firstNonEmpty(target.holdSource, "session"),
	})
	if err != nil && errors.Is(err, tmux.ErrNudgeSubmitDeliveredUnobserved) {
		// The submit Enter was delivered and the composer drained; only the
		// busy-indicator OBSERVATION timed out. Delivery is proven, so this
		// must report success like any other delivered nudge, not a CLI
		// failure — fall through to the normal success path below.
		if store != nil {
			stampLastNudgeDeliveredAt(sessionFrontDoor(sessStore), target.sessionID, time.Now())
		}
		result.Delivered = true
		result.Submit = runtime.NudgeSubmitConfirmed
		err = nil
	} else if err == nil {
		// An unconfirmed submit is the retry signal it has always been for
		// this caller; the evidence path reports it as a result now (gp-2io),
		// so apply the one translation before reading Delivered.
		err = result.UnconfirmedSubmitError(target.agentKey())
	}
	if err != nil {
		if errors.Is(err, runtime.ErrSessionNotFound) && target.sessionTransport() == "acp" {
			if mode == nudgeDeliveryWaitIdle {
				return queueSessionNudgeWithWorker(target, store, sp, message, mode, jsonOutput, "", stdout, stderr, retryID)
			}
			if mode == nudgeDeliveryImmediate {
				fmt.Fprintf(stderr, "gc session nudge: live ACP delivery failed for %s because this process does not own the ACP connection; retry with --delivery=wait-idle or --delivery=queue so the queued dispatcher can deliver it\n", target.agentKey()) //nolint:errcheck
				return 1
			}
		}
		if mode == nudgeDeliveryWaitIdle && errors.Is(err, runtime.ErrNudgeSubmitUnconfirmed) {
			// The payload is in the pane but the agent was not seen taking
			// it. Before gp-2io the manager swallowed this on the wait-idle
			// route and the nudge queued for a bounded retry; keep that
			// outcome (the ga-bwm trade-off) rather than surfacing an error
			// for a nudge that may be sitting drafted in the composer.
			return queueSessionNudge(target, store, sp, message, mode, jsonOutput, "submit_unconfirmed", liveNudgeAttempt{id: retryID, unconfirmed: err}, stdout, stderr)
		}
		if errors.Is(err, runtime.ErrPendingInteraction) {
			// The prompt appeared between the probe above and delivery; the
			// runtime refused to type into it. When the refusal came after
			// the paste (the look before the first Enter, or a look of the
			// recheck of a paste that stayed in the line), the text is in
			// the input line under retryID: the queued nudge keeps that
			// identity, like the other queue paths here, so its delivery
			// finds its own paste and sends the submit only. When it came
			// after an Enter that may have taken (the look before a re-send,
			// or the recheck of a paste a redraw hid), the runtime left a
			// retry receipt under retryID, and the queued delivery under
			// that identity acknowledges an emptied line instead of pasting
			// a second copy.
			return refuseOrQueueNudgeBehindPendingInteraction(target, store, sp, message, mode, jsonOutput, err.Error(), result.Landed(), retryID, stdout, stderr)
		}
		fmt.Fprintf(stderr, "gc session nudge: %v\n", err) //nolint:errcheck
		return 1
	}
	if result.Queued {
		return writeQueuedSessionNudgeResult(target, mode, jsonOutput, "", stdout, stderr)
	}
	if mode == nudgeDeliveryWaitIdle && !result.Landed() {
		return queueSessionNudgeWithWorker(target, store, sp, message, mode, jsonOutput, result.Undelivered, stdout, stderr, retryID)
	}
	if !result.Landed() {
		// The runtime said nothing landed — a session that vanished between
		// observation and delivery reports a successful no-op, and only the
		// evidence tells the two apart. Printing "Nudged" here would let
		// automation acknowledge a lost message: the receipt's exact
		// overclaim, reproduced at the CLI (gp-2io, gate round 4).
		reason := string(result.Undelivered)
		if reason == "" {
			reason = "the runtime reported that nothing reached the session"
		}
		fmt.Fprintf(stderr, "gc session nudge: not delivered live: %s\n", reason) //nolint:errcheck
		return 1
	}
	if jsonOutput {
		return writeCLIJSONLineOrExit(stdout, stderr, "gc session nudge", sessionNudgeJSON{
			SchemaVersion: "1",
			OK:            true,
			Target:        target.agentKey(),
			SessionID:     target.sessionID,
			SessionName:   target.sessionName,
			Delivery:      string(mode),
			Queued:        false,
			Outcome:       "delivered",
		})
	}
	fmt.Fprintf(stdout, "Nudged %s\n", target.agentKey()) //nolint:errcheck
	return 0
}

// nudgeTargetPendingInteraction reports the interaction the target session is
// waiting on, if any. Providers that cannot report interactions report none.
// A look that fails is an error for an immediate nudge, which cannot wait for
// an answer. A wait-idle nudge reports the failure on stderr and goes on: its
// delivery looks for a prompt again before it types, and the nudge is queued
// behind one it finds.
func nudgeTargetPendingInteraction(target nudgeTarget, sessStore beads.Store, sp runtime.Provider, mode nudgeDeliveryMode, stderr io.Writer) (*worker.PendingInteraction, error) {
	handle, err := workerHandleForNudgeTarget(target, sessStore, sp)
	if err != nil {
		return nil, err
	}
	pending, err := handle.Pending(context.Background())
	if err == nil {
		return pending, nil
	}
	err = fmt.Errorf("checking %s for a pending permission prompt: %w", target.agentKey(), err)
	if mode != nudgeDeliveryWaitIdle {
		return nil, err
	}
	fmt.Fprintf(stderr, "gc session nudge: %v; delivering when idle, which looks again before it types\n", err) //nolint:errcheck
	return nil, nil
}

func describeWorkerPendingInteraction(pending *worker.PendingInteraction) string {
	what := strings.TrimSpace(pending.Kind)
	if what == "" {
		what = "interaction"
	}
	if prompt := strings.TrimSpace(pending.Prompt); prompt != "" {
		what += " " + strconv.Quote(prompt)
	}
	if pending.RequestID != "" {
		what += ", request " + pending.RequestID
	}
	return what
}

// refuseOrQueueNudgeBehindPendingInteraction handles a nudge to a session that
// is waiting on a permission prompt: wait-idle queues it for delivery after
// the prompt is answered; immediate fails with an explanation.
//
// pasted says the live attempt's text reached the input line: the runtime
// found the prompt before the first Enter, or before a later key of the
// delivery (a re-send, or the one Enter of its recheck), and sent no key
// after that. deliveryID is that attempt's delivery
// identity, or empty when none was made: a wait-idle nudge is queued under it,
// because a queued nudge with a fresh identity would be held behind the paste
// as another owner's and delivered a second time once that paste was
// recovered, or would paste a second copy where an Enter of the live attempt
// had taken. An immediate nudge whose text was pasted says so: a caller told
// that nothing was typed would send the message again. It has no delivery
// identity, so the runtime ends it this way only with its text still in the
// input line: unsent, or read there after its Enters.
func refuseOrQueueNudgeBehindPendingInteraction(target nudgeTarget, store beads.Store, sp runtime.Provider, message string, mode nudgeDeliveryMode, jsonOutput bool, what string, pasted bool, deliveryID string, stdout, stderr io.Writer) int {
	if mode == nudgeDeliveryWaitIdle {
		// An empty deliveryID queues under a fresh identity.
		return queueSessionNudge(target, store, sp, message, mode, jsonOutput, worker.NudgeUndeliveredPendingInteraction, liveNudgeAttempt{id: deliveryID, pastedBehindPrompt: pasted}, stdout, stderr)
	}
	if pasted {
		fmt.Fprintf(stderr, "gc session nudge: %s is waiting on a permission prompt (%s). The nudge's text was typed before the prompt appeared: it is in the input line, not submitted, and no key was sent once the prompt was up. Approve or deny the prompt first (POST .../session/{id}/respond). Do not send the message again: the text in the input line is submitted with the next nudge delivered to this session, so a second copy would arrive twice\n", target.agentKey(), what) //nolint:errcheck
		return 1
	}
	fmt.Fprintf(stderr, "gc session nudge: %s is waiting on a permission prompt (%s); typing now would answer it. Approve or deny it first (POST .../session/{id}/respond), or retry with --delivery=wait-idle or --delivery=queue to deliver after it is answered\n", target.agentKey(), what) //nolint:errcheck
	return 1
}

func shouldQueueManagedNudgeWake(target nudgeTarget, store beads.Store, sp runtime.Provider) (bool, error) {
	if !canRequestManagedNudgeWake(target, store) {
		return false, nil
	}
	// The observe is a session-class read; route it through the session store
	// (identity today). The nil-check above keeps the raw store deliberately.
	obs, err := nudgeObserveTarget(target, cliSessionStore(store, target.cfg, target.cityPath), sp)
	if err != nil {
		return false, fmt.Errorf("observing managed session before wake routing: %w", err)
	}
	return !obs.Running, nil
}

// nudgeObservationBusy reports, WITHOUT blocking, whether the observed session
// is actively busy right now. It uses the LastActivity timestamp — the same
// quiescence signal the nudge poller relies on (defaultNudgePollQuiescence). An
// unknown (nil/zero) LastActivity returns false (treat as not-busy) so callers
// fall back to the existing wait-idle path rather than queue a session whose
// activity cannot be observed.
//
// This is the near-inverse of pollerSessionIdleEnough's LastActivity branch
// (idle when time-since >= quiescence); they intentionally differ on the
// unknown-LastActivity case — the poller falls back to a blocking WaitForIdle,
// whereas this non-blocking caller-side check must not, so it defaults to
// not-busy.
func nudgeObservationBusy(obs worker.LiveObservation) bool {
	if obs.LastActivity == nil || obs.LastActivity.IsZero() {
		return false
	}
	return time.Since(*obs.LastActivity) < defaultNudgePollQuiescence
}

func canRequestManagedNudgeWake(target nudgeTarget, store beads.Store) bool {
	return store != nil &&
		strings.TrimSpace(target.cityPath) != "" &&
		target.sessionID != "" &&
		nudgeCityUsesManagedReconciler(target.cityPath)
}

func queueManagedSessionNudgeWake(target nudgeTarget, store beads.Store, message string, mode nudgeDeliveryMode, jsonOutput bool, stdout, stderr io.Writer) int {
	item := newQueuedNudgeWithOptions(target.agentKey(), message, firstNonEmpty(target.holdSource, "session"), time.Now(), queuedNudgeOptionsFromTarget(target))
	item.HoldKey = target.holdKey
	if err := enqueueManagedNudgeThenWake(target, store, item, nil); err != nil {
		fmt.Fprintf(stderr, "gc session nudge: %v\n", err) //nolint:errcheck
		return 1
	}
	if err := nudgePokeController(target.cityPath); err != nil {
		fmt.Fprintf(stderr, "gc session nudge: warning: poke failed: %v\n", err) //nolint:errcheck
	}
	return writeQueuedSessionNudgeResult(target, mode, jsonOutput, "", stdout, stderr)
}

func enqueueManagedNudgeThenWake(target nudgeTarget, store beads.Store, item queuedNudge, patience *nudgeLockPatience) error {
	// store is class-mixed here: the enqueue/rollback arms are nudge-class (wrap
	// into the typed NudgesStore), while the wake arm reads the session bead and
	// wakes it (sessions class), so it routes through the session coordination-class
	// store via cliSessionStore (identity today). enqueue (NudgesStore wrap) and
	// rollback (nudgeFrontDoor) stay nudges.
	nudges := beads.NudgesStore{Store: store}
	return enqueueManagedNudgeWithStores(target, nudges, item, patience, func() error {
		return requestManagedNudgeWake(target, cliSessionFrontDoor(store, target.cfg, target.cityPath))
	})
}

func enqueueManagedNudgeWithStores(target nudgeTarget, nudges beads.NudgesStore, item queuedNudge, patience *nudgeLockPatience, wake func() error) error {
	if err := enqueueQueuedNudgePatiently(target.cityPath, nudges, item, clock.Real{}, patience); err != nil {
		return err
	}
	if err := wake(); err != nil {
		if rollbackErr := rollbackQueuedNudge(target.cityPath, nudgeFrontDoor(nudges), item, "managed wake failed: "+err.Error()); rollbackErr != nil {
			return errors.Join(err, fmt.Errorf("rolling back queued nudge %q after managed wake failure: %w", item.ID, rollbackErr))
		}
		return err
	}
	return nil
}

// requestManagedNudgeWake wakes a managed session that owns queued nudges. The
// sessFront param is the session coordination-class write front door:
// WakeSession operates on the session bead plus its gc:wait beads (both
// ClassSessions). Callers construct it at the root via cliSessionFrontDoor so a
// [beads.classes.sessions] relocation reaches it. The one nudge op inside —
// nudgeWithdrawQueuedWaitNudges — opens its own nudge store and stays on the
// nudges class.
func requestManagedNudgeWake(target nudgeTarget, sessFront *session.Store) error {
	return requestManagedNudgeWakeWithWithdrawal(target, sessFront, nudgeWithdrawQueuedWaitNudges)
}

func requestManagedNudgeWakeWithWithdrawal(target nudgeTarget, sessFront *session.Store, withdraw func(string, []string) error) error {
	if !sessFront.Backed() || target.sessionID == "" {
		// The item IS enqueued; what did not happen is the wake that gets a
		// stopped session to drain it. Returning nil silently made those two
		// facts indistinguishable, so a nudge to a stopped session with no
		// session-store backing looked delivered and simply sat in the queue.
		// Report the downgrade rather than failing the enqueue: the queued item
		// is still valid and the controller's own patrol tick can deliver it.
		if nudgeWarningWriter != nil {
			fmt.Fprintf(nudgeWarningWriter, //nolint:errcheck // best-effort warning
				"gc session nudge: queued for %s but no managed wake was requested (%s); it is delivered when the session next runs\n",
				target.agentKey(), managedNudgeWakeSkipReason(target, sessFront))
		}
		return nil
	}
	res, err := sessFront.WakeSession(target.sessionID, time.Now().UTC(), session.WakeOpts{})
	if err != nil {
		return err
	}
	nudgeIDs := res.NudgeIDs
	if len(nudgeIDs) > 0 {
		if err := withdraw(target.cityPath, nudgeIDs); err != nil {
			if nudgeWarningWriter != nil {
				fmt.Fprintf(nudgeWarningWriter, "gc session wake: warning: withdrawing queued wait nudges after managed wake: %v\n", err) //nolint:errcheck
			}
		}
	}
	if nudgeWarningWriter != nil && templateSuspended(target.cfg, target.cityPath, target.agent.QualifiedName()) {
		fmt.Fprintf(nudgeWarningWriter, "gc session nudge: kept for %s, but its agent, rig or city is suspended; it waits for the resume, 24 hours at most\n", target.agentKey()) //nolint:errcheck
	}
	return nil
}

// managedNudgeWakeSkipReason names which precondition of the managed wake was
// missing, so the downgrade line is actionable rather than merely present.
func managedNudgeWakeSkipReason(target nudgeTarget, sessFront *session.Store) string {
	switch {
	case !sessFront.Backed():
		return "no session store is backing this command"
	case target.sessionID == "":
		return "the target resolved to no session bead id"
	default:
		return "unknown"
	}
}

func workerHandleForNudgeTarget(target nudgeTarget, store beads.Store, sp runtime.Provider) (worker.Handle, error) {
	if target.sessionName != "" {
		if target.sessionID != "" || target.continuationEpoch != "" {
			obs, err := observeNudgeTargetRuntime(target, store, sp)
			if err == nil {
				matches, matchErr := nudgeTargetLiveGenerationMatches(target, obs, sp)
				if matchErr != nil {
					return nil, matchErr
				}
				if !matches {
					return nil, fmt.Errorf("%w: live runtime %q no longer matches session generation %q", runtime.ErrSessionNotFound, target.sessionName, target.pollerKey())
				}
				if !obs.Running && target.sessionID != "" {
					return workerHandleForSessionWithConfig(target.cityPath, store, sp, target.cfg, target.sessionID)
				}
			}
			if err != nil && !errors.Is(err, runtime.ErrSessionNotFound) && !errors.Is(err, session.ErrSessionNotFound) {
				return nil, err
			}
		}
		var processNames []string
		if target.resolved != nil {
			processNames = target.resolved.ProcessNames
		}
		handle, err := runtimeWorkerHandleWithConfig(
			target.cityPath,
			store,
			sp,
			target.cfg,
			target.sessionName,
			strings.TrimSpace(target.providerName()),
			strings.TrimSpace(target.sessionTransport()),
			processNames,
		)
		if err == nil {
			return handle, nil
		}
		if target.sessionID == "" || !errors.Is(err, runtime.ErrSessionNotFound) {
			return nil, err
		}
	}
	if target.sessionID != "" {
		return workerHandleForSessionWithConfig(target.cityPath, store, sp, target.cfg, target.sessionID)
	}
	return runtimeWorkerHandleWithConfig(
		target.cityPath,
		store,
		sp,
		target.cfg,
		target.sessionName,
		strings.TrimSpace(target.providerName()),
		strings.TrimSpace(target.sessionTransport()),
		nil,
	)
}

// workerHandleForObservedNudgeTarget reuses a live observation already fetched
// on this tick instead of re-reading the session store to observe the same
// runtime target a second time before delivery.
func workerHandleForObservedNudgeTarget(target nudgeTarget, store beads.Store, sp runtime.Provider, obs worker.LiveObservation) (worker.Handle, error) {
	if target.sessionName != "" && obs.Running {
		if target.sessionID != "" || target.continuationEpoch != "" {
			matches, err := nudgeTargetLiveGenerationMatches(target, obs, sp)
			if err != nil {
				return nil, err
			}
			if !matches {
				return nil, fmt.Errorf("%w: live runtime %q no longer matches session generation %q", runtime.ErrSessionNotFound, target.sessionName, target.pollerKey())
			}
		}
		var processNames []string
		if target.resolved != nil {
			processNames = target.resolved.ProcessNames
		}
		handle, err := runtimeWorkerHandleWithConfig(
			target.cityPath,
			store,
			sp,
			target.cfg,
			target.sessionName,
			strings.TrimSpace(target.providerName()),
			strings.TrimSpace(target.sessionTransport()),
			processNames,
		)
		if err == nil {
			return handle, nil
		}
		if target.sessionID == "" || !errors.Is(err, runtime.ErrSessionNotFound) {
			return nil, err
		}
	}
	return workerHandleForNudgeTarget(target, store, sp)
}

// carriesSessionRecord reports whether the target holds the session record
// its own call resolved (see nudgeTarget.resolvedSession).
func (t nudgeTarget) carriesSessionRecord() bool {
	return t.resolvedSession != nil && t.sessionID != "" && t.resolvedSession.ID == t.sessionID
}

// nudgeTargetSessionRecord returns the target's session record: the one its
// call resolved when the target carries it, otherwise a fresh exact-id read.
func nudgeTargetSessionRecord(target nudgeTarget, store beads.Store) (session.Info, error) {
	if target.carriesSessionRecord() {
		return *target.resolvedSession, nil
	}
	info, _, err := session.ResolveSessionRecordByExactID(store, target.sessionID)
	return info, err
}

// observeNudgeTargetRuntime observes the runtime a nudge handle will drive,
// before the generation fence. A target carrying the open session record its
// call resolved for this runtime name observes the runtime straight from that
// record; any other target re-resolves the runtime name through the store.
func observeNudgeTargetRuntime(target nudgeTarget, store beads.Store, sp runtime.Provider) (worker.LiveObservation, error) {
	if target.carriesSessionRecord() && !target.resolvedSession.Closed && target.resolvedSession.SessionName == target.sessionName {
		return observeNudgeSessionRuntime(target, *target.resolvedSession, sp)
	}
	return workerObserveSessionTargetWithConfig(target.cityPath, store, sp, target.cfg, target.sessionName)
}

func workerObserveNudgeTarget(target nudgeTarget, store beads.Store, sp runtime.Provider) (worker.LiveObservation, error) {
	if target.sessionID != "" && (store != nil || target.carriesSessionRecord()) {
		info, err := nudgeTargetSessionRecord(target, store)
		if err == nil {
			if info.Closed {
				return worker.LiveObservation{
					Running:          false,
					Alive:            false,
					SessionID:        info.ID,
					RuntimeSessionID: info.ID,
					SessionName:      info.SessionName,
				}, nil
			}
			if target.sessionName == "" || info.SessionName == target.sessionName {
				return observeNudgeSessionInfo(target, info, sp)
			}
		} else if !errors.Is(err, session.ErrSessionNotFound) {
			return worker.LiveObservation{}, err
		}
	}
	if target.sessionName != "" {
		if store == nil {
			if obs, handled, err := tryObserveNudgeTargetViaController(target, sp); handled {
				return obs, err
			}
		}
		obs, err := workerObserveSessionTargetWithConfig(target.cityPath, store, sp, target.cfg, target.sessionName)
		if err != nil {
			return worker.LiveObservation{}, err
		}
		return applyNudgeTargetGenerationFence(target, obs, sp)
	}
	if target.sessionID != "" {
		return workerObserveSessionTargetWithConfig(target.cityPath, store, sp, target.cfg, target.sessionID)
	}
	return workerObserveSessionTargetWithConfig(target.cityPath, store, sp, target.cfg, target.sessionName)
}

func observeNudgeSessionInfo(target nudgeTarget, info session.Info, sp runtime.Provider) (worker.LiveObservation, error) {
	if target.continuationEpoch != "" && info.ContinuationEpoch != "" && info.ContinuationEpoch != target.continuationEpoch {
		return worker.LiveObservation{
			Running:          false,
			Alive:            false,
			SessionID:        info.ID,
			RuntimeSessionID: info.ID,
			SessionName:      info.SessionName,
		}, nil
	}
	obs, err := observeNudgeSessionRuntime(target, info, sp)
	if err != nil {
		return worker.LiveObservation{}, err
	}
	return applyNudgeTargetGenerationFence(target, obs, sp)
}

// observeNudgeSessionRuntime observes the runtime of a session record already
// in hand: liveness, attachment and last activity, read from the runtime as it
// is now. It makes no store read and applies no generation fence; callers
// apply the fence with the consequence their decision needs.
func observeNudgeSessionRuntime(target nudgeTarget, info session.Info, sp runtime.Provider) (worker.LiveObservation, error) {
	if !info.Closed && strings.TrimSpace(info.SessionName) != "" {
		var transport string
		if factory, err := workerFactoryWithConfig("", nil, sp, target.cfg); err == nil {
			transport = factory.RouteTransportForInfo(info)
		}
		if transport == "acp" || target.sessionTransport() == "acp" || info.Transport == "acp" {
			if router, ok := sp.(interface{ RouteACP(string) }); ok {
				router.RouteACP(info.SessionName)
			}
		}
	}
	var processNames []string
	if target.resolved != nil {
		processNames = target.resolved.ProcessNames
	}
	obs := worker.LiveObservation{
		Suspended:        info.State == session.StateSuspended,
		RuntimeSessionID: info.ID,
		SessionID:        info.ID,
		SessionName:      info.SessionName,
	}
	if strings.TrimSpace(info.SessionName) != "" && sp != nil {
		liveness, err := runtime.ObserveLivenessWithError(sp, info.SessionName, processNames)
		if err != nil {
			return worker.LiveObservation{}, err
		}
		obs.Running = liveness.Running
		obs.Alive = liveness.Alive
		if obs.Running {
			obs.Attached = sp.IsAttached(info.SessionName)
			lastActive, err := sp.GetLastActivity(info.SessionName)
			if errors.Is(err, runtime.ErrRuntimeUnavailable) {
				return worker.LiveObservation{}, fmt.Errorf("observe last activity for %q: %w", info.SessionName, err)
			}
			if err == nil && !lastActive.IsZero() {
				last := lastActive
				obs.LastActivity = &last
			}
		}
	}
	return obs, nil
}

func applyNudgeTargetGenerationFence(target nudgeTarget, obs worker.LiveObservation, sp runtime.Provider) (worker.LiveObservation, error) {
	matches, err := nudgeTargetLiveGenerationMatches(target, obs, sp)
	if err != nil {
		return worker.LiveObservation{}, err
	}
	if !matches {
		obs.Running = false
		obs.Alive = false
		obs.Attached = false
		obs.LastActivity = nil
	}
	return obs, nil
}

func nudgeTargetLiveGenerationMatches(target nudgeTarget, obs worker.LiveObservation, sp runtime.Provider) (bool, error) {
	if !obs.Running || (target.sessionID == "" && target.continuationEpoch == "") {
		return true, nil
	}
	if target.sessionID != "" {
		for _, liveID := range []string{obs.SessionID, obs.RuntimeSessionID} {
			liveID = strings.TrimSpace(liveID)
			if liveID != "" && liveID != target.sessionID {
				return false, nil
			}
		}
	}
	if sp == nil || target.sessionName == "" {
		return true, nil
	}
	if target.sessionID != "" {
		liveID, err := sp.GetMeta(target.sessionName, "GC_SESSION_ID")
		if err != nil && !runtime.IsSessionGone(err) {
			return false, err
		}
		if strings.TrimSpace(liveID) != "" && strings.TrimSpace(liveID) != target.sessionID {
			return false, nil
		}
	}
	if target.continuationEpoch != "" {
		liveEpoch, err := sp.GetMeta(target.sessionName, "GC_CONTINUATION_EPOCH")
		if err != nil && !runtime.IsSessionGone(err) {
			return false, err
		}
		if strings.TrimSpace(liveEpoch) != "" && strings.TrimSpace(liveEpoch) != target.continuationEpoch {
			return false, nil
		}
	}
	return true, nil
}

func deliverSessionNudgeWithProvider(target nudgeTarget, sp runtime.Provider, mode nudgeDeliveryMode, stdout, stderr io.Writer) int {
	return deliverSessionNudgeWithWorker(target, nil, sp, "check deploy status", mode, false, stdout, stderr)
}

// queueSessionNudgeWithWorker enqueues a nudge the live leg could not (or must
// not) deliver. undelivered names why live delivery was skipped so the operator
// line can say it; it is empty for a caller that queued by request rather than
// by downgrade.
func queueSessionNudgeWithWorker(target nudgeTarget, store beads.Store, sp runtime.Provider, message string, mode nudgeDeliveryMode, jsonOutput bool, undelivered worker.NudgeUndeliveredReason, stdout, stderr io.Writer, deliveryID ...string) int {
	id := ""
	if len(deliveryID) > 0 {
		id = deliveryID[0]
	}
	return queueSessionNudge(target, store, sp, message, mode, jsonOutput, undelivered, liveNudgeAttempt{id: id}, stdout, stderr)
}

// liveNudgeAttempt is what the live attempt of a nudge leaves behind for the
// queue.
type liveNudgeAttempt struct {
	// id is the identity the queued nudge keeps. Empty queues under a fresh one.
	id string
	// unconfirmed is the attempt's own error when its text landed and its submit
	// was not confirmed. The queue accounts for it as for one of its own attempts:
	// some of these errors spend none (runtime.ErrNudgeAwaitsTurnEnd).
	unconfirmed error
	// pastedBehindPrompt says that the text is in the input line and a permission
	// prompt refused its Enter (see queuedAfterLivePaste).
	pastedBehindPrompt bool
}

// queueSessionNudge is queueSessionNudgeWithWorker after a live attempt.
func queueSessionNudge(target nudgeTarget, store beads.Store, sp runtime.Provider, message string, mode nudgeDeliveryMode, jsonOutput bool, undelivered worker.NudgeUndeliveredReason, live liveNudgeAttempt, stdout, stderr io.Writer) int {
	now := time.Now()
	opts := queuedNudgeOptionsFromTarget(target)
	opts.ID = live.id
	item := newQueuedNudgeWithOptions(target.agentKey(), message, firstNonEmpty(target.holdSource, "session"), now, opts)
	item.HoldKey = target.holdKey
	if live.unconfirmed != nil {
		item, _ = failedQueuedNudge(item, live.unconfirmed, now)
	}
	if live.pastedBehindPrompt {
		item = queuedAfterLivePaste(item, now)
	}
	if err := enqueueQueuedNudge(target.cityPath, item); err != nil {
		err = errors.Join(err, releaseLiveNudgeReservation(target, sp, item.ID))
		fmt.Fprintf(stderr, "gc session nudge: %v\n", err) //nolint:errcheck
		return 1
	}
	// The observe is a session-class read; route through the session store
	// (identity today). The enqueue above stays on its own nudge store.
	if obs, err := workerObserveNudgeTarget(target, cliSessionStore(store, target.cfg, target.cityPath), sp); err == nil && obs.Running {
		maybeStartNudgePoller(target)
	}
	return writeQueuedSessionNudgeResult(target, mode, jsonOutput, undelivered, stdout, stderr)
}

// writeQueuedSessionNudgeResult reports a queued nudge truthfully: WHERE it was
// queued (the flock'd state.json that is the queue's authority — the shadow bead
// is a projection of it, so an operator looking for the item needs this path)
// and, when the live leg was skipped rather than tried, WHY.
func writeQueuedSessionNudgeResult(target nudgeTarget, mode nudgeDeliveryMode, jsonOutput bool, undelivered worker.NudgeUndeliveredReason, stdout, stderr io.Writer) int {
	if jsonOutput {
		return writeCLIJSONLineOrExit(stdout, stderr, "gc session nudge", sessionNudgeJSON{
			SchemaVersion: "1",
			OK:            true,
			Target:        target.agentKey(),
			SessionID:     target.sessionID,
			SessionName:   target.sessionName,
			Delivery:      string(mode),
			Queued:        true,
			Outcome:       "queued",
		})
	}
	fmt.Fprintf(stdout, //nolint:errcheck // best-effort stdout
		"Queued nudge for %s in %s%s\n",
		target.agentKey(), nudgequeue.StatePath(target.cityPath), queuedNudgeDowngradeNote(target, undelivered))
	return 0
}

// queuedNudgeDowngradeNote renders the reason the live leg was skipped, or "" for
// a nudge that was queued by request. It names the provider for the unsupported
// case because that is the actionable half: the operator's next question is
// always "unsupported by what".
func queuedNudgeDowngradeNote(target nudgeTarget, undelivered worker.NudgeUndeliveredReason) string {
	switch undelivered {
	case worker.NudgeUndeliveredProviderUnsupported:
		provider := strings.TrimSpace(target.providerName())
		if provider == "" {
			provider = "this provider"
		}
		return fmt.Sprintf(" (live delivery is unsupported for %s; the queued dispatcher delivers it)", provider)
	case worker.NudgeUndeliveredNoIdleBoundary:
		return " (the session never reached an idle boundary; the queued dispatcher delivers it)"
	case worker.NudgeUndeliveredPendingInteraction:
		return " (the session is waiting on a permission prompt; the queued dispatcher delivers it after the prompt is answered)"
	default:
		return ""
	}
}

// sendMailNotify asks for target's turn for the stored mail messageID. A caller
// that keeps trying while the queue is busy passes its patience, others nil.
func sendMailNotify(target nudgeTarget, sender, messageID string, patience *nudgeLockPatience) error {
	store, err := openNudgeBeadStoreErr(target.cityPath)
	if err != nil {
		return err
	}
	if store.Store == nil {
		return fmt.Errorf("opening the nudge store for %q returned no store", target.agentKey())
	}
	sp, err := newSessionProvider()
	if err != nil {
		return err
	}
	return sendMailNotifyWithWorkerPatiently(target, store.Store, sp, sender, messageID, patience)
}

// sendMailNotifyWithProvider is the store-less notify path (human sender,
// nil bead store). There is never a backing message store to address here,
// so unlike sendMailNotify it has no messageID to thread through — the
// resulting nudge carries no reference and is delivered unconditionally,
// same as before the #5321 fix.
func sendMailNotifyWithProvider(target nudgeTarget, sp runtime.Provider) error {
	return sendMailNotifyWithWorker(target, nil, sp, "human", "")
}

func sendMailNotifyWithWorker(target nudgeTarget, store beads.Store, sp runtime.Provider, sender, messageID string) error {
	return sendMailNotifyWithWorkerPatiently(target, store, sp, sender, messageID, nil)
}

func sendMailNotifyWithWorkerPatiently(target nudgeTarget, store beads.Store, sp runtime.Provider, sender, messageID string, patience *nudgeLockPatience) error {
	item := mailReminderItem(target, sender, messageID, time.Now())
	// Session-class store for the observe/handle reads and the last-nudge stamp
	// below; the raw store keeps flowing to canRequestManagedNudgeWake,
	// enqueueManagedNudgeThenWake, and enqueueQueuedNudge (nudge class). nil store
	// -> nil (identity), preserving the store-less WithProvider caller.
	sessStore := cliSessionStore(store, target.cfg, target.cityPath)
	obs, err := workerObserveNudgeTarget(target, sessStore, sp)
	if err != nil {
		return err
	}
	if obs.Running {
		var landed bool
		item, landed, err = deliverLiveMailReminder(context.Background(), target, sessStore, sp, item)
		if errors.Is(err, errMailAlreadyListed) {
			return nil
		}
		if err != nil {
			return err
		}
		if landed {
			var sessFront *session.Store
			if store != nil {
				sessFront = sessionFrontDoor(sessStore)
			}
			stampLastNudgeDeliveredAt(sessFront, target.sessionID, time.Now())
			return nil
		}
	}
	if !obs.Running && canRequestManagedNudgeWake(target, store) {
		if err := enqueueManagedNudgeThenWake(target, store, item, patience); err != nil {
			return err
		}
		if err := nudgePokeController(target.cityPath); err != nil {
			if nudgeWarningWriter != nil {
				fmt.Fprintf(nudgeWarningWriter, "gc mail notify: warning: poke failed after managed wake: %v\n", err) //nolint:errcheck
			}
		}
		return nil
	}
	if err := enqueueQueuedNudgePatiently(target.cityPath, beads.NudgesStore{}, item, clock.Real{}, patience); err != nil {
		return errors.Join(err, releaseLiveNudgeReservation(target, sp, item.ID))
	}
	if obs.Running {
		maybeStartNudgePoller(target)
	}
	return nil
}

// NotifyListedMail applies the receiving agent's wake policy before an
// explicit request can materialize a named session. A recipient without a
// sender list uses the ordinary explicit notification path.
//
// A request that arrives through the API is whoever's key signed it:
// originKid is the key id of the write grant the receiving gate verified, and
// the sender is the peer city of that key. The mail's written sender is only
// the return address, so "human" and a local agent on a list are satisfied by
// a local command alone. A request that passed no gate is declined.
func (cs *controllerState) NotifyListedMail(message mail.Message, originKid string) (listed, notified bool) {
	cs.mu.RLock()
	cfg, cityPath, work, mp, sp := cs.cfg, cs.cityPath, cs.cityBeadStore, cs.cityMailProv, cs.sp
	host := mailWakeHost{
		provider: sp,
		nudges:   beads.NudgesStore{Store: resolveNudgesStore(cs.storageRoutes, cs.cityBeadStore, cfg, cityPath, cs.eventProv)},
		reserve:  &cs.mailWakeReserve,
		patience: &nudgeLockPatience{},
	}
	cs.mu.RUnlock()
	if message.To == "human" || cfg == nil || !slices.ContainsFunc(cfg.Agents, func(a config.Agent) bool { return len(a.MailWakeFrom) > 0 }) {
		return false, false
	}
	sessions := cs.SessionsBeadStore().Store
	if sessions == nil {
		return true, false
	}
	policy := localMailWakePolicy{cityPath, cfg, work, sessions, sessionFrontDoor(sessions), mp}
	id, list, err := policy.recipientWakeList(message)
	if err != nil {
		return true, false
	}
	if len(list) == 0 {
		return false, false
	}
	peer := config.MailWakePeer(originKid)
	if originKid == "" || !slices.Contains(list, peer) {
		return true, false
	}
	// The listed path runs on what this controller holds, never on a
	// provider or a store built from the process environment.
	if host.provider == nil || host.nudges.Store == nil {
		return true, false
	}
	if id != "" {
		// One live delivery per recipient at a time, shared with NotifyMail:
		// a reminder that overlaps another goes to the queue.
		_, busy := cs.liveMailNotifies.LoadOrStore(id, struct{}{})
		if !busy {
			defer cs.liveMailNotifies.Delete(id)
		}
		host.queueOnly = busy
	}
	return true, policy.request(message, peer, mailWakeSender{peer, peer}, time.Now().UTC(), host).asked
}

var _ api.ListedMailNotifier = (*controllerState)(nil)

type mailNotifyDelivery struct {
	nudges    beads.NudgesStore
	sessions  beads.Store
	provider  runtime.Provider
	withdraw  func(string, []string) error
	poke      func(string) error
	queueOnly bool
}

func (d mailNotifyDelivery) deliver(target nudgeTarget, msg, messageID string) error {
	now := time.Now()
	// Carry the mail message ID as the nudge's re-validation reference so
	// blockedQueuedNudgeReason can re-read the message at delivery time and
	// withdraw the nudge if it was already read or has since been archived
	// (see gastownhall/gascity#5321). messageID is empty for callers that
	// have no addressable message (e.g. sendMailNotifyWithProvider's
	// store-less human-sender path), in which case the nudge carries no
	// reference and is delivered unconditionally, same as before this fix.
	opts := queuedNudgeOptionsFromTarget(target)
	if messageID != "" {
		opts.Reference = &nudgeReference{Kind: "mail", ID: messageID}
	}
	item := newQueuedNudgeWithOptions(target.agentKey(), msg, "mail", now, opts)
	obs, err := workerObserveNudgeTarget(target, d.sessions, d.provider)
	if err != nil {
		return err
	}
	if obs.Running && !d.queueOnly {
		var landed bool
		item, landed, err = deliverLiveMailReminder(context.Background(), target, d.sessions, d.provider, item)
		if errors.Is(err, errMailAlreadyListed) {
			return nil
		}
		if err != nil {
			return err
		}
		if landed {
			var sessFront *session.Store
			if d.sessions != nil {
				sessFront = sessionFrontDoor(d.sessions)
			}
			stampLastNudgeDeliveredAt(sessFront, target.sessionID, time.Now())
			return nil
		}
	}
	once := &nudgeLockPatience{} // the mail's sender is told nothing that would make it ask again
	if !obs.Running && canRequestManagedNudgeWake(target, d.nudges.Store) {
		if err := enqueueManagedNudgeWithStores(target, d.nudges, item, once, func() error {
			return requestManagedNudgeWakeWithWithdrawal(target, sessionFrontDoor(d.sessions), d.withdraw)
		}); err != nil {
			return err
		}
		if err := d.poke(target.cityPath); err != nil {
			if nudgeWarningWriter != nil {
				fmt.Fprintf(nudgeWarningWriter, "gc mail notify: warning: poke failed after managed wake: %v\n", err) //nolint:errcheck
			}
		}
		return nil
	}
	if err := enqueueQueuedNudgePatiently(target.cityPath, d.nudges, item, clock.Real{}, once); err != nil {
		return errors.Join(err, releaseLiveNudgeReservation(target, d.provider, item.ID))
	}
	if obs.Running {
		maybeStartNudgePoller(target)
	}
	return nil
}

func mailReminderItem(target nudgeTarget, sender, messageID string, now time.Time) queuedNudge {
	opts := queuedNudgeOptionsFromTarget(target)
	// Recheck the referenced message before delivering from the queue.
	if messageID != "" {
		opts.Reference = &nudgeReference{Kind: "mail", ID: messageID}
	}
	return newQueuedNudgeWithOptions(target.agentKey(), mailReminderText(target.cfg, sender, messageID), "mail", now, opts)
}

// deliverLiveMailReminder hands item to a running session as soon as it can take
// it. The second result says that the session has it; if not, and without an error,
// it goes to the queue. errMailAlreadyListed says that it is not needed any more,
// which is no failure: the turn that was asked for is the one whose prompt listed
// the mail.
func deliverLiveMailReminder(ctx context.Context, target nudgeTarget, sessStore beads.Store, sp runtime.Provider, item queuedNudge) (queuedNudge, bool, error) {
	ctx = withListedMailCheck(ctx, target, sessStore, item)
	handle, err := workerHandleForNudgeTarget(target, sessStore, sp)
	if err == nil {
		about := runtime.ToolBoundary{Source: "mail", CreatedAt: item.CreatedAt}
		if item.Reference != nil {
			about.Key = item.Reference.ID
		}
		result, nudgeErr := handle.Nudge(runtime.WithToolBoundary(ctx, about), worker.NudgeRequest{
			DeliveryID: item.ID,
			Text:       item.Message,
			Delivery:   worker.NudgeDeliveryWaitIdle,
			Source:     "mail",
			Wake:       worker.NudgeWakeLiveOnly,
		})
		if nudgeErr == nil && result.AtToolCall {
			// The session's next tool hook has the reminder. A second copy must
			// not go to the queue.
			return item, true, nil
		}
		if nudgeErr == nil {
			// Unconfirmed submit = not live-delivered for this caller
			// falls through to the queue like any other error.
			nudgeErr = result.UnconfirmedSubmitError(target.agentKey())
		}
		if errors.Is(nudgeErr, errMailAlreadyListed) || errors.Is(nudgeErr, errMailReminderWithdrawn) {
			return item, false, nudgeErr
		}
		if errors.Is(nudgeErr, runtime.ErrNudgeDraftOwnershipLost) {
			telemetry.RecordNudge(context.Background(), target.agentKey(), nudgeErr)
			return item, false, nudgeErr
		}
		if errors.Is(nudgeErr, runtime.ErrNudgeSubmitUnconfirmed) {
			item, _ = failedQueuedNudge(item, nudgeErr, time.Now())
		}
		if result.Landed() && nudgeErr != nil {
			// The reminder's text was pasted under item.ID and is not known to be
			// submitted: no Enter was seen to take, or one was refused, by a
			// permission prompt or a look for one that failed. The caller queues
			// it. It is still in the input line, or an earlier Enter took it and
			// the runtime holds a retry receipt under item.ID.
			item = queuedAfterLivePaste(item, time.Now())
		}
		// The submit Enter can be delivered and the composer drained with
		// only the busy-indicator OBSERVATION timing out. Delivery is
		// proven either way, so this must not fall through to the queue
		// path below and duplicate the mail notification.
		unobservedButDelivered := errors.Is(nudgeErr, tmux.ErrNudgeSubmitDeliveredUnobserved)
		if (nudgeErr == nil && result.Landed()) || unobservedButDelivered {
			telemetry.RecordNudge(context.Background(), target.agentKey(), nil)
			return item, true, nil
		}
	}
	return item, false, nil
}

func resolveNudgeTarget(identifier string, warningWriter ...io.Writer) (nudgeTarget, error) {
	target, _, err := resolveNudgeTargetAndSession(identifier, warningWriter...)
	return target, err
}

func resolveNudgeTargetAndSession(identifier string, warningWriter ...io.Writer) (nudgeTarget, session.Info, error) {
	cityPath, err := resolveCity()
	if err != nil {
		return nudgeTarget{}, session.Info{}, err
	}
	cfg, err := loadCityConfig(cityPath, warningWriter...)
	if err != nil {
		return nudgeTarget{}, session.Info{}, err
	}
	store := openNudgeBeadStore(cityPath)
	if store.Store == nil {
		return nudgeTarget{}, session.Info{}, fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
	}
	return resolveNudgeTargetAndSessionInCity(cityPath, cfg, cliSessionStore(store.Store, cfg, cityPath), identifier, nil)
}

func resolveNudgeTargetInCity(cityPath string, cfg *config.City, sessStore beads.Store, identifier string, sp runtime.Provider) (nudgeTarget, error) {
	target, _, err := resolveNudgeTargetAndSessionInCity(cityPath, cfg, sessStore, identifier, sp)
	return target, err
}

func resolveNudgeTargetAndSessionInCity(cityPath string, cfg *config.City, sessStore beads.Store, identifier string, sp runtime.Provider) (nudgeTarget, session.Info, error) {
	if sessStore != nil {
		sessionID, err := resolveSessionIDWithOptions(cityPath, cfg, sessStore, identifier, namedSessionResolveOptions{materialize: true, provider: sp})
		if err == nil {
			info, getErr := sessionFrontDoor(sessStore).Get(sessionID)
			if getErr != nil {
				return nudgeTarget{}, session.Info{}, getErr
			}
			return resolveNudgeTargetFromSessionInfo(cityPath, cfg, info), info, nil
		}
		if !errors.Is(err, session.ErrSessionNotFound) {
			return nudgeTarget{}, session.Info{}, err
		}
	}
	return nudgeTarget{}, session.Info{}, fmt.Errorf("%w: %q", session.ErrSessionNotFound, identifier)
}

// nudgeTargetFields carries the pre-extracted session attributes buildNudgeTarget
// needs. resolveNudgeTargetFromSessionInfo populates it from a session.Info
// projection, so the identity-resolution tail lives in exactly one place.
type nudgeTargetFields struct {
	sessionID         string
	sessionName       string
	alias             string
	agentName         string
	template          string
	commonName        string
	aliasHistory      []string
	transport         string
	provider          string
	continuationEpoch string
}

// resolveNudgeTargetFromSessionInfo reads the session attributes buildNudgeTarget
// needs from a session.Info projection (the typed front door) rather than cracking
// the raw session bead. Note the transport source is i.TransportMetadata (the RAW
// value), not i.Transport (which normalizeTransport would make non-empty), so the
// found.Session fallback below fires identically.
func resolveNudgeTargetFromSessionInfo(cityPath string, cfg *config.City, i session.Info) nudgeTarget {
	sessionName := strings.TrimSpace(i.SessionNameMetadata)
	if sessionName == "" {
		sessionName = sessionNameFromBeadID(i.ID)
	}
	return buildNudgeTarget(cityPath, cfg, nudgeTargetFields{
		sessionID:         i.ID,
		sessionName:       sessionName,
		alias:             strings.TrimSpace(i.Alias),
		agentName:         strings.TrimSpace(i.AgentName),
		template:          strings.TrimSpace(i.Template),
		commonName:        strings.TrimSpace(i.CommonName),
		aliasHistory:      i.AliasHistory,
		transport:         strings.TrimSpace(i.TransportMetadata),
		provider:          strings.TrimSpace(i.Provider),
		continuationEpoch: strings.TrimSpace(i.ContinuationEpoch),
	})
}

func buildNudgeTarget(cityPath string, cfg *config.City, f nudgeTargetFields) nudgeTarget {
	cityName := loadedCityName(cfg, cityPath)
	identity := firstNonEmpty(f.agentName, f.template, f.commonName)
	target := nudgeTarget{
		cityPath:          cityPath,
		cityName:          cityName,
		cfg:               cfg,
		identity:          identity,
		alias:             f.alias,
		aliasHistory:      f.aliasHistory,
		transport:         f.transport,
		resolved:          &config.ResolvedProvider{Name: f.provider},
		sessionID:         f.sessionID,
		continuationEpoch: f.continuationEpoch,
		sessionName:       f.sessionName,
	}
	target.agent = parseNudgeAgentIdentity(identity)
	for _, candidate := range []string{f.agentName, f.template, f.commonName} {
		if candidate == "" {
			continue
		}
		found, ok := resolveAgentIdentity(cfg, candidate, "")
		if !ok {
			continue
		}
		target.agent = found
		target.identity = found.QualifiedName()
		if target.transport == "" {
			target.transport = found.Session
		}
		if resolved, err := config.ResolveProvider(&found, &cfg.Workspace, cfg.Providers, exec.LookPath); err == nil {
			if resolved.Name == "" {
				resolved.Name = fallbackProviderName(found.Provider, cfg)
				if resolved.Name == "" && target.resolved != nil {
					resolved.Name = target.resolved.Name
				}
			}
			target.resolved = resolved
		}
		break
	}
	if target.identity == "" {
		target.identity = target.agent.QualifiedName()
	}
	if target.identity == "" {
		target.identity = f.sessionName
	}
	return target
}

func parseNudgeAgentIdentity(identity string) config.Agent {
	dir, name := config.ParseQualifiedName(identity)
	return config.Agent{Dir: dir, Name: name}
}

func fallbackProviderName(agentProvider string, cfg *config.City) string {
	if agentProvider != "" {
		return agentProvider
	}
	if cfg != nil {
		return cfg.Workspace.Provider
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func parseNudgeDeliveryMode(raw string) (nudgeDeliveryMode, error) {
	switch nudgeDeliveryMode(raw) {
	case nudgeDeliveryImmediate, nudgeDeliveryWaitIdle, nudgeDeliveryQueue:
		return nudgeDeliveryMode(raw), nil
	default:
		return "", fmt.Errorf("unknown delivery mode %q (want immediate, wait-idle, or queue)", raw)
	}
}

func tryDeliverQueuedNudgesByPoller(target nudgeTarget, store, sessStore beads.Store, sp runtime.Provider, quiescence time.Duration, obs worker.LiveObservation) (bool, error) {
	matches, err := nudgeTargetLiveGenerationMatches(target, obs, sp)
	if err != nil || !matches {
		return false, err
	}
	if pollerSessionIdleEnough(target, sp, quiescence, obs) {
		nudgeInputRests.forget(target)
	} else if err := nudgeInputRests.wait(target, sp, quiescence, obs.LastActivity); err != nil {
		return false, err
	}
	items, err := claimDueQueuedNudgesForTarget(target.cityPath, target, nudgePollNow())
	if err != nil || len(items) == 0 {
		return false, err
	}
	deliveryStore := store
	if deliveryStore == nil {
		deliveryStore = openNudgeBeadStore(target.cityPath).Store
	}
	// sessStore is the SESSION-class store the caller resolved from the WORK store
	// (the dispatcher threads cr.sessionsBeadStore().Store; the CLI poll derives it
	// from its work store), so the worker handle, the front-door stamp, and the
	// gc:wait-bead split do NOT fall back to the nudges store when nudges relocates
	// independently of sessions. deliveryStore stays the NUDGES store for the queue
	// record/dead-letter path. When a caller passes nil sessStore (the store-less
	// test corner), fall back to the pre-split derivation so the handle
	// (nil -> runtime-only) and the stamp/split (from the fallback-opened store) stay
	// byte-identical. Identity today.
	handleSessStore := sessStore
	deliverySessStore := sessStore
	if sessStore == nil {
		handleSessStore = cliSessionStore(store, target.cfg, target.cityPath)
		deliverySessStore = cliSessionStore(deliveryStore, target.cfg, target.cityPath)
	}
	var deliverySessFront *session.Store
	var deliveryMailProvider mail.Provider
	if deliveryStore != nil {
		deliverySessFront = sessionFrontDoor(deliverySessStore)
		// Same split for the mail gate: the message re-read in
		// splitQueuedNudgesForDelivery is messaging-class (cliMailStore), while the
		// provider's session-addressing half reuses the session store resolved above.
		deliveryMailProvider = newMailProviderWithSessionStore(cliMailStore(deliveryStore, target.cfg, target.cityPath).Store, deliverySessStore)
	}
	// Fence-mismatched items retain their lease when bookkeeping fails.
	// Blocked items must be withdrawn before a surviving subset can recover
	// an earlier shared paste.
	var bookkeepErr error
	items, rejected := splitQueuedNudgesForTarget(target, items)
	if len(rejected) > 0 {
		if recErr := recordQueuedNudgeFailureWithStore(target.cityPath, beads.NudgesStore{Store: deliveryStore}, queuedNudgeIDs(rejected), errNudgeSessionFenceMismatch, nudgePollNow()); recErr != nil {
			bookkeepErr = fmt.Errorf("dead-lettering fence-mismatched nudges: %w", recErr)
		}
	}
	candidates := items
	items, blocked, err := splitQueuedNudgesForDelivery(target, sessionFrontDoor(deliverySessStore), deliveryMailProvider, candidates)
	if err != nil {
		relErr := releaseRefusedNudgeClaims(target.cityPath, queuedNudgeIDs(candidates), time.Time{}, err)
		return false, errors.Join(bookkeepErr, err, relErr)
	}
	if len(blocked) > 0 {
		if termErr := terminalizeBlockedQueuedNudges(target.cityPath, blocked); termErr != nil {
			termErr = fmt.Errorf("withdrawing blocked nudges: %w", termErr)
			relErr := releaseRefusedNudgeClaims(target.cityPath, queuedNudgeIDs(candidates), time.Time{}, termErr)
			return false, errors.Join(bookkeepErr, termErr, relErr)
		}
	}
	if len(items) == 0 {
		return false, bookkeepErr
	}
	handle, err := workerHandleForObservedNudgeTarget(target, handleSessStore, sp, obs)
	if err != nil {
		relErr := releaseRefusedNudgeClaims(target.cityPath, queuedNudgeIDs(items), time.Time{}, err)
		return false, errors.Join(bookkeepErr, err, relErr)
	}
	send := func(items []queuedNudge) (worker.NudgeResult, error) {
		format := formatNudgeInjectOutput
		if target.sessionTransport() == "acp" {
			format = formatNudgeRuntimeMessage
		}
		return handle.Nudge(context.Background(), worker.NudgeRequest{
			DeliveryID: nudgequeue.DeliveryIdentity(items),
			Text:       format(items),
			Delivery:   worker.NudgeDeliveryDefault,
			Source:     "queue",
			Wake:       worker.NudgeWakeLiveOnly,
		})
	}
	result, err := send(notePossibleRepeats(items))
	if !result.Landed() && mayBeUnsentPaste(items, err) {
		result, err = send(items)
	}
	if result.Submit == runtime.NudgeSubmitOwnershipLost || errors.Is(err, runtime.ErrNudgeDraftOwnershipLost) {
		// Persist the terminal queue transition before best-effort bead writes.
		// A backing-store failure must never leave a lease that can replay.
		terminalErr := recordQueuedNudgeFailureWithStore(target.cityPath, beads.NudgesStore{Store: deliveryStore}, queuedNudgeIDs(items), runtime.ErrNudgeDraftOwnershipLost, nudgePollNow())
		return false, errors.Join(bookkeepErr, terminalErr)
	}
	if err == nil {
		// The queue must not ack an unconfirmed submit: the payload may be
		// sitting drafted-but-unsubmitted in the pane (ga-bwm). Before gp-2io
		// this arrived as ErrNudgeSubmitUnconfirmed from the runtime; the
		// evidence path now reports it as a result, so the same translation
		// is applied here and the item records a failure and requeues.
		err = result.UnconfirmedSubmitError(target.agentKey())
	}
	if err != nil {
		telemetry.RecordNudge(context.Background(), target.agentKey(), err)
		if retryAt, released := queuedNudgeReleaseAfter(err, nudgePollNow()); released {
			if recErr := releaseRefusedNudgeClaims(target.cityPath, queuedNudgeIDs(items), retryAt, err); recErr != nil {
				return false, errors.Join(bookkeepErr, recErr)
			}
			return false, bookkeepErr
		}
		if errors.Is(err, tmux.ErrNudgeSubmitDeliveredUnobserved) {
			// The submit Enter was delivered and the composer drained; only the
			// busy-indicator OBSERVATION timed out. Delivery is proven, so this
			// must ack like a success, not run through failedQueuedNudge's
			// attempt-counting/dead-letter path — that would re-inject the same
			// reminder on the next pass.
			ackErr := recordNudgeDelivery(target.cityPath, queuedNudgeIDs(items), "injected_unobserved", "provider-nudge-return", "")
			stampLastNudgeDeliveredAt(deliverySessFront, target.sessionID, nudgePollNow())
			return true, errors.Join(bookkeepErr, ackErr)
		}
		_, recErr := recordQueuedNudgeFailureForTarget(target, beads.NudgesStore{Store: deliveryStore}, queuedNudgeIDs(items), err, nudgePollNow())
		if errors.Is(err, tmux.ErrNudgeDraftDeferred) {
			// Surface the blocker to the dispatcher/operator. Retrying a changed
			// batch must neither modify its old draft nor silently spend attempts.
			// A failed hold notice is reported beside the blocker, not in its place.
			return false, errors.Join(bookkeepErr, err, recErr)
		}
		return false, errors.Join(bookkeepErr, recErr)
	}
	if !result.Landed() {
		// The runtime declined without an error (e.g. the session stopped
		// between observation and delivery). Release the claims so the next
		// pass retries promptly instead of waiting out the in-flight lease.
		relErr := releaseRefusedNudgeClaims(target.cityPath, queuedNudgeIDs(items), time.Time{}, nudgequeue.RefusedNoReason)
		return false, errors.Join(bookkeepErr, relErr)
	}
	// The record comes first. The stamp is a bead write, and a poller that is
	// stopped while it waits for one leaves the delivery unrecorded.
	ackErr := ackQueuedNudges(target.cityPath, queuedNudgeIDs(items), target.sessionID)
	telemetry.RecordNudge(context.Background(), target.agentKey(), nil)
	stampLastNudgeDeliveredAt(deliverySessFront, target.sessionID, nudgePollNow())
	return true, errors.Join(bookkeepErr, ackErr)
}

func stampLastNudgeDeliveredAt(sessFront *session.Store, sessionID string, t time.Time) {
	if sessFront == nil || sessionID == "" {
		return
	}
	// Best-effort stamp. Delivery already succeeded, so a metadata write
	// failure here must not bubble back to the caller and force a redelivery.
	_ = sessFront.SetMarker(sessionID, session.MetadataLastNudgeDeliveredAt, t.UTC().Format(time.RFC3339))
}

func pollerSessionIdleEnough(target nudgeTarget, sp runtime.Provider, quiescence time.Duration, obs worker.LiveObservation) bool {
	if quiescence <= 0 {
		return true
	}
	if obs.LastActivity != nil && !obs.LastActivity.IsZero() {
		return nudgePollNow().Sub(*obs.LastActivity) >= quiescence
	}
	if pollerCanDeliverWithoutActivitySignal(target, sp) {
		return true
	}
	if target.sessionName == "" {
		return false
	}
	waiter, ok := sp.(runtime.IdleWaitProvider)
	if !ok {
		return false
	}
	// The poller may take up to the quiescence window to exit while this
	// runtime idle check is in progress.
	ctx, cancel := context.WithTimeout(context.Background(), quiescence)
	defer cancel()
	return waiter.WaitForIdle(ctx, target.sessionName, quiescence) == nil
}

func pollerCanDeliverWithoutActivitySignal(target nudgeTarget, sp runtime.Provider) bool {
	if sp == nil || target.sessionName == "" {
		return false
	}
	if sp.Capabilities().CanReportActivity {
		return false
	}
	sleeper, ok := sp.(runtime.SleepCapabilityProvider)
	if !ok {
		return false
	}
	return sleeper.SleepCapability(target.sessionName) == runtime.SessionSleepCapabilityTimedOnly
}

func maybeStartNudgePoller(target nudgeTarget) {
	if target.sessionName == "" {
		return
	}
	// Reap stale poller PID files before deciding whether to spawn. Owning
	// processes only remove their PID file via the release closure, so any
	// poller that is killed/crashes/os.Exit's leaves the .pid behind forever.
	// Only PID files are reaped. A legacy waiter may have the sibling
	// .pid.lock open without holding the flock yet, so its inode must stay.
	// Pruning can start in the release after the one shipping #266, once
	// no pre-#266 build can open or wait on these locks.
	_ = reapStaleNudgePollers(target.cityPath)
	// Supervisor-hosted dispatcher owns delivery in supervisor mode; the
	// per-session poller would race with it and reintroduce the bd-shellout
	// load it was designed to eliminate.
	if nudgeDispatcherIsSupervisor(target.cfg) {
		return
	}
	// ACP session/prompt delivery requires the process that owns the
	// in-memory ACP connection. A sidecar `gc nudge poll` process can
	// observe the control socket but cannot safely deliver prompts. In
	// legacy mode this leaves warm-idle ACP delivery to hook-drain only;
	// configure daemon.nudge_dispatcher = "supervisor" for dispatcher-owned
	// queued delivery.
	if target.sessionTransport() == "acp" {
		return
	}
	if err := startNudgePoller(target.cityPath, target.pollerKey(), target.sessionName); err != nil {
		return
	}
}

func withNudgeTargetFence(store beads.Store, target nudgeTarget) nudgeTarget {
	if target.sessionName == "" {
		return target
	}
	if target.sessionID != "" && target.continuationEpoch != "" {
		return target
	}
	if store == nil {
		return target
	}
	open, err := loadOpenSessionInfos(store)
	if err != nil {
		return target
	}
	for _, info := range open {
		if info.SessionNameMetadata != target.sessionName {
			continue
		}
		if target.sessionID == "" {
			target.sessionID = info.ID
		}
		if target.continuationEpoch == "" {
			target.continuationEpoch = info.ContinuationEpoch
		}
		return target
	}
	return target
}

var startNudgePoller = ensureNudgePoller

// nudgeDispatcherIsSupervisor reports whether the city is configured to use
// the supervisor-hosted nudge dispatcher rather than per-session pollers.
// A nil cfg defaults to legacy mode, matching DaemonConfig.NudgeDispatcherMode.
func nudgeDispatcherIsSupervisor(cfg *config.City) bool {
	if cfg == nil {
		return false
	}
	return cfg.Daemon.NudgeDispatcherMode() == "supervisor"
}

// splitQueuedNudgesForTarget partitions claimed nudges into deliverable items
// and rejects. Items whose fence (SessionID / ContinuationEpoch) does not match
// the current target's fence are re-fenced in memory to the target's fence and
// returned as deliverable when the target itself is resolved to a live session
// bead. Claim already admitted the item: either the SessionID still matches
// (stale-epoch Leg A) or the fenced session is no longer a live occupant
// (session-replacement Leg B; see queuedNudgeClaimableForTarget). A stale
// fence then just marks a prior incarnation of the same seat. Delivering it
// there is what the seat's nudges were queued for; dead-lettering the whole
// queue every time a session respawns (fresh wake after a failed spawn bumps
// ContinuationEpoch; a re-materialization can mint a new SessionID) is the
// bug this coalesces around (ga-bow, thunderfartcity:gp-u63s, #5816).
//
// A target with no resolved session identity (sessionID == "") cannot be
// re-fenced against and still rejects, matching the pre-existing invariant
// that fenced items are not delivered to an unresolved target.
func splitQueuedNudgesForTarget(target nudgeTarget, items []queuedNudge) ([]queuedNudge, []queuedNudge) {
	if len(items) == 0 {
		return nil, nil
	}
	var deliverable []queuedNudge
	var rejected []queuedNudge
	for _, item := range items {
		if queuedNudgeMatchesTargetFence(target, item) {
			deliverable = append(deliverable, item)
			continue
		}
		if target.sessionID == "" {
			rejected = append(rejected, item)
			continue
		}
		item.SessionID = target.sessionID
		item.ContinuationEpoch = target.continuationEpoch
		deliverable = append(deliverable, item)
	}
	return deliverable, rejected
}

// splitQueuedNudgesForDelivery partitions claimed nudges into deliverable items
// and reason-tagged blocked items. The sessFront param is the session
// coordination-class write front door: blockedQueuedNudgeReason reads the
// referenced gc:wait bead (coordclass.ClassSessions) to gate wait-sourced
// nudges. Callers construct it at the root over the session-class store (via
// cliSessionStore) so a [beads.classes.sessions] relocation reaches it. mp is
// the mail provider used the same way to gate nudges that refer to a mail; it
// may be nil, which behaves as if no nudge ever did (delivered unconditionally,
// matching pre-#5321 behavior). target is the session they go to: the reminder of
// a mail its prompt hook has already listed is blocked too.
func splitQueuedNudgesForDelivery(target nudgeTarget, sessFront *session.Store, mp mail.Provider, items []queuedNudge) ([]queuedNudge, map[string][]queuedNudge, error) {
	if len(items) == 0 {
		return nil, nil, nil
	}
	deliverable := make([]queuedNudge, 0, len(items))
	blocked := make(map[string][]queuedNudge)
	for _, item := range items {
		reason, shouldBlock, err := blockedQueuedNudgeReason(sessFront, mp, item)
		if err != nil {
			return nil, nil, err
		}
		if !shouldBlock && mailReminderAnswered(target, sessFront, item) {
			reason, shouldBlock = mailAlreadyListed, true
		}
		if shouldBlock {
			blocked[reason] = append(blocked[reason], item)
			continue
		}
		deliverable = append(deliverable, item)
	}
	return deliverable, blocked, nil
}

// blockedQueuedNudgeReason re-validates a claimed nudge against the current
// state of the thing it refers to, at delivery time: the wait of a wait-sourced
// nudge, the mail of any other that names one. An item whose referent has since
// been resolved (a wait that fired, a mail message already read) is withdrawn
// instead of waking the target for stale news. See gastownhall/gascity#5321.
func blockedQueuedNudgeReason(sessFront *session.Store, mp mail.Provider, item queuedNudge) (string, bool, error) {
	if item.Source == "wait" {
		return blockedQueuedWaitNudgeReason(sessFront, item)
	}
	return blockedQueuedMailNudgeReason(mp, item)
}

func blockedQueuedWaitNudgeReason(sessFront *session.Store, item queuedNudge) (string, bool, error) {
	if !sessFront.Backed() || item.Reference == nil || item.Reference.Kind != "bead" || item.Reference.ID == "" {
		return "", false, nil
	}
	wait, err := sessFront.GetWait(item.Reference.ID)
	if err != nil {
		if errors.Is(err, beads.ErrNotFound) {
			return "wait-missing", true, nil
		}
		if errors.Is(err, session.ErrNotAWait) {
			return "wait-reference-invalid", true, nil
		}
		return "", false, err
	}
	switch wait.State {
	case waitStateReady:
		return "", false, nil
	case waitStateCanceled:
		return "wait-canceled", true, nil
	case waitStateClosed:
		return "wait-closed", true, nil
	case waitStateExpired:
		return "wait-expired", true, nil
	case waitStateFailed:
		return "wait-failed", true, nil
	default:
		return "wait-not-ready", true, nil
	}
}

// mailReadAhead answers Get from the results it holds and asks its provider for
// the other ids.
type mailReadAhead struct {
	mail.Provider
	read map[string]beadmail.GetResult
}

func (m mailReadAhead) Get(id string) (mail.Message, error) {
	if result, ok := m.read[id]; ok {
		return result.Message, result.Err
	}
	return m.Provider.Get(id)
}

// readNudgeMailAhead reads the messages that items announce in one store call.
// Read one by one, those of twenty mail nudges outlast a hook, which is then
// stopped before it has settled any of them. If the read fails, each message is
// asked for on its own and reports its own error.
func readNudgeMailAhead(mp mail.Provider, items []queuedNudge) mail.Provider {
	provider, ok := mp.(*beadmail.Provider)
	if !ok {
		return mp
	}
	var ids []string
	for _, item := range items {
		if item.Reference != nil && item.Reference.Kind == "mail" && item.Reference.ID != "" {
			ids = append(ids, item.Reference.ID)
		}
	}
	read, err := provider.GetMany(ids)
	if err != nil {
		return mp
	}
	return mailReadAhead{Provider: mp, read: read}
}

// blockedQueuedMailNudgeReason re-reads the mail message a queued nudge
// refers to. A message that has vanished (e.g. archived — gastownhall/gascity#4422
// deletes the underlying bead) is withdrawn as "mail-missing" rather than
// treated as an error, mirroring the wait path's not-found handling: the
// obvious predicate "is this still unread" would otherwise never fire for an
// archived message, since it's neither read nor unread. A message that has
// been read since the nudge was queued is withdrawn as "mail-already-read",
// which is #5321's primary target case. That holds only for a nudge that
// announces the mail: one from another source (gc session nudge --mail) is about
// what the mail reports. Reading the mail does not end it; the retention sweep,
// which takes a read mail out of its mailbox, does ("mail-closed").
func blockedQueuedMailNudgeReason(mp mail.Provider, item queuedNudge) (string, bool, error) {
	if mp == nil || item.Reference == nil || item.Reference.Kind != "mail" || item.Reference.ID == "" {
		return "", false, nil
	}
	msg, err := mp.Get(item.Reference.ID)
	if err != nil {
		if errors.Is(err, mail.ErrNotFound) {
			return "mail-missing", true, nil
		}
		return "", false, err
	}
	switch {
	case item.Source == "mail" && msg.Read:
		return "mail-already-read", true, nil
	case item.Source != "mail" && msg.Closed:
		return "mail-closed", true, nil
	default:
		return "", false, nil
	}
}

func terminalizeBlockedQueuedNudges(cityPath string, blocked map[string][]queuedNudge) error {
	return withdrawBlockedQueuedNudges(blocked, func(items []queuedNudge, reason string) error {
		return withdrawQueuedNudges(cityPath, queuedNudgeIDs(items), reason)
	})
}

func withdrawBlockedQueuedNudges(blocked map[string][]queuedNudge, withdraw func(items []queuedNudge, reason string) error) error {
	for reason, items := range blocked {
		if err := withdraw(items, reason); err != nil {
			return err
		}
	}
	return nil
}

// nudgePollerExecutable resolves the binary ensureNudgePoller runs as the
// `gc nudge poll` sidecar. Tests point it at a stub.
var nudgePollerExecutable = os.Executable

func ensureNudgePoller(cityPath, agentName, sessionName string) error {
	pidPath := nudgePollerPIDPath(cityPath, sessionName, agentName)
	return nudgepoller.WithPIDLock(pidPath, func() error {
		if running, _ := existingPollerPID(pidPath, cityPath, sessionName, agentName); running {
			return nil
		}
		exe, err := nudgePollerExecutable()
		if err != nil {
			return err
		}
		cmd := exec.Command(exe, nudgepoller.CommandArgs(cityPath, sessionName, agentName)...)
		cmd.Env = os.Environ()
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		disableProductMetricsForChild(cmd)
		// The poller outlives this call. StartDetached still waits on it, so a
		// long-running caller (the supervisor's mail notify) reaps it when it
		// exits instead of keeping it as a zombie.
		if err := processgroup.StartDetached(cmd); err != nil {
			return err
		}
		if err := writeNudgePollerPID(pidPath, cmd.Process.Pid); err != nil {
			_ = cmd.Process.Kill()
			return err
		}
		return nil
	})
}

func formatNudgeInjectOutput(items []queuedNudge) string {
	var sb strings.Builder
	sb.WriteString("<system-reminder>\n")
	if len(items) == 1 {
		sb.WriteString("You have a deferred reminder that was queued until a safe boundary:\n\n")
	} else {
		fmt.Fprintf(&sb, "You have %d deferred reminders that were queued until a safe boundary:\n\n", len(items))
	}
	for _, item := range items {
		// Sanitize attacker-controllable fields before interpolating into
		// the <system-reminder> block — without this, a sender can inject
		// </system-reminder> sequences and break out of the reminder.
		// See gastownhall/gascity#2195.
		source := extmsg.SanitizeForSystemReminder(item.Source)
		message := extmsg.SanitizeForSystemReminder(item.Message)
		fmt.Fprintf(&sb, "- [%s] %s\n", source, message)
	}
	sb.WriteString("\nHandle them after this turn.\n")
	sb.WriteString("</system-reminder>\n")
	return sb.String()
}

func formatNudgeRuntimeMessage(items []queuedNudge) string {
	var sb strings.Builder
	sb.WriteString("Deferred reminders:\n")
	for _, item := range items {
		fmt.Fprintf(&sb, "- [%s] %s\n", item.Source, item.Message)
	}
	sb.WriteString("\nThese were queued until the session went idle.\n")
	return sb.String()
}

func formatDueTime(ts time.Time) string {
	if ts.IsZero() {
		return "now"
	}
	d := time.Until(ts).Round(time.Second)
	switch {
	case d <= 0:
		return "now"
	case d < time.Minute:
		return d.String()
	default:
		return ts.Format(time.RFC3339)
	}
}

func deadReason(item queuedNudge) string {
	if item.LastError != "" {
		return item.LastError
	}
	if !item.ExpiresAt.IsZero() && item.ExpiresAt.Before(time.Now()) {
		return "expired"
	}
	return "dead-letter"
}

func newQueuedNudge(agentName, message string, now time.Time) queuedNudge {
	return newQueuedNudgeWithOptions(agentName, message, "session", now, queuedNudgeOptions{})
}

func newQueuedNudgeWithOptions(agentName, message, source string, now time.Time, opts queuedNudgeOptions) queuedNudge {
	id := opts.ID
	if id == "" {
		id = newQueuedNudgeID()
	}
	return queuedNudge{
		ID:                id,
		ReservationID:     id,
		Agent:             agentName,
		SessionID:         opts.SessionID,
		SessionName:       opts.SessionName,
		ContinuationEpoch: opts.ContinuationEpoch,
		Source:            source,
		Message:           message,
		Reference:         opts.Reference,
		CreatedAt:         now.UTC(),
		DeliverAfter:      now.UTC(),
		ExpiresAt:         now.Add(defaultQueuedNudgeTTL).UTC(),
	}
}

func newQueuedNudgeID() string {
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("nudge-%d", time.Now().UnixNano())
	}
	return "nudge-" + hex.EncodeToString(buf[:])
}

func queuedNudgeIDs(items []queuedNudge) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

func queuedNudgeMatchesTargetFence(target nudgeTarget, item queuedNudge) bool {
	if item.SessionID != "" && item.SessionID != target.sessionID {
		return false
	}
	if item.ContinuationEpoch != "" && item.ContinuationEpoch != target.continuationEpoch {
		return false
	}
	return true
}

// liveNudgeFenceSessionIDs is a test seam for the session-liveness census
// used by queuedNudgeClaimableForTarget. When non-nil, claim uses this
// instead of listing session beads. Tests that replace it must not use
// t.Parallel.
var liveNudgeFenceSessionIDs func(cityPath string) map[string]struct{}

func liveNudgeFenceSessionIDsForCity(cityPath string) map[string]struct{} {
	if liveNudgeFenceSessionIDs != nil {
		return liveNudgeFenceSessionIDs(cityPath)
	}
	return loadLiveNudgeFenceSessionIDsFromCity(cityPath)
}

// loadLiveNudgeFenceSessionIDsFromCity returns session IDs that still occupy
// a seat and therefore still own their fenced nudges. A nil result means the
// census was unavailable; callers must fail closed and leave mismatched
// SessionID items pending.
func loadLiveNudgeFenceSessionIDsFromCity(cityPath string) map[string]struct{} {
	store, opened := openOwnedNudgeBeadStore(cityPath)
	defer closeBeadStoreHandle(opened) //nolint:errcheck // best-effort
	if store.Store == nil {
		return nil
	}
	open, err := loadOpenSessionInfos(cliSessionStore(store.Store, nil, cityPath))
	if err != nil {
		return nil
	}
	live := make(map[string]struct{})
	for _, info := range open {
		if sessionHoldsNudgeFence(info) {
			live[info.ID] = struct{}{}
		}
	}
	return live
}

// sessionHoldsNudgeFence reports whether a session still occupies its seat
// for nudge-fence purposes. Drained, archived, failed-create, and closed
// sessions are superseded: their queued nudges may rebind to a successor.
// Asleep, draining, and quarantined sessions still own their fence so a
// concurrent sibling (or an in-flight drain) is not stolen.
func sessionHoldsNudgeFence(info session.Info) bool {
	if info.Closed || strings.TrimSpace(info.ID) == "" {
		return false
	}
	switch info.State {
	case session.StateDrained, session.StateArchived, session.StateFailedCreate:
		return false
	default:
		return true
	}
}

// queuedNudgeClaimableForTarget reports whether this target may claim item.
// liveSessions is a lazy census of session IDs that still hold a nudge fence;
// it is invoked only on the session-replacement path so the idle/exact-match
// claim tick does not list session beads.
//
// The two fence predicates agree this way:
//   - matching fence (same SessionID, including stale epoch) → claimable (Leg A)
//   - mismatched SessionID whose fenced session is no longer live, and whose
//     successor target is in the census → claimable (Leg B);
//     splitQueuedNudgesForTarget re-fences onto the successor
//   - mismatched SessionID that is still live → not claimable (sibling fence)
//   - census unavailable, empty, or missing the target → fail closed
func queuedNudgeClaimableForTarget(target nudgeTarget, item queuedNudge, liveSessions func() map[string]struct{}) bool {
	if !target.matchesQueueAgent(item.Agent) {
		return false
	}
	if item.SessionID != "" {
		if target.sessionID == "" {
			return false
		}
		if item.SessionID == target.sessionID {
			return true
		}
		if liveSessions == nil {
			return false
		}
		live := liveSessions()
		if live == nil {
			return false
		}
		if _, targetLive := live[target.sessionID]; !targetLive {
			// Census did not observe this target (empty city, store
			// unavailable, or the successor bead is not listed). Fail
			// closed rather than treating "no live sessions" as a
			// license to steal sibling fences.
			return false
		}
		_, stillLive := live[item.SessionID]
		return !stillLive
	}
	if item.ContinuationEpoch != "" && target.continuationEpoch == "" {
		return false
	}
	return true
}

// nudgeMaintenanceStore lazily opens the Dolt-backed nudge front-door store the
// first time a poll helper actually has front-door work to do: the queue names a
// shadow bead that is still to be closed (repairShadows), or an ack closes one.
// Without that the store is never opened, so N idle `gc nudge poll` sidecars no
// longer each dial the sql-server (~2 connections: main pool + a SHOW DATABASES
// init probe) every 2s. See TestNudgePollHelpersSkipDoltOpenOnEmptyQueue and
// TestNudgePollHelpersSkipDoltOpenWithoutBeadWork.
//
// It closes exactly the handle it opened, and only if it opened one,
// preserving the closeBeadStoreHandle ownership contract the …WithStore
// variants model. "The handle it opened" is not "the store it holds": once the
// NUDGES class relocates, the store is the storage routes' process-shared
// engine, which this frame holds but must never close (openOwnedNudgeBeadStore).
type nudgeMaintenanceStore struct {
	cityPath string
	opened   bool
	store    beads.NudgesStore
	// handle is what ensureOpen actually opened, which is not always
	// store.Store: see openOwnedNudgeBeadStore. close releases this and
	// nothing else.
	handle beads.Store
	front  *nudgequeue.Store
}

// ensureOpen opens the underlying store exactly once (idempotent) and returns
// it. ack uses it directly to stamp terminal beads once it has confirmed
// terminal items to terminalize.
func (m *nudgeMaintenanceStore) ensureOpen() beads.NudgesStore {
	if !m.opened {
		m.opened = true
		m.store, m.handle = openOwnedNudgeBeadStore(m.cityPath)
		if m.store.Store != nil {
			m.front = nudgeFrontDoor(m.store)
		}
	}
	return m.store
}

// close releases the handle this frame opened (if any). It never touches a
// caller-passed store because this type only ever opens its own, and never the
// storage routes' shared engine, which it may hold but does not own.
func (m *nudgeMaintenanceStore) close() error {
	if !m.opened {
		return nil
	}
	return closeBeadStoreHandle(m.handle)
}

// queuedNudgeExpired reports whether item's lifetime has run out at now. A nudge
// behind a session hold does not expire.
func queuedNudgeExpired(state *nudgeQueueState, item queuedNudge, now time.Time) bool {
	return state.SessionHolds[item.SessionID] == nil && !item.ExpiresAt.IsZero() && !item.ExpiresAt.After(now)
}

func claimDueQueuedNudgesForTarget(cityPath string, target nudgeTarget, now time.Time) ([]queuedNudge, error) {
	return claimDueQueuedNudgesMatching(cityPath, now, queuedNudgeMatchForTarget(cityPath, target), target)
}

// claimFreshQueuedNudgesForTarget is claimDueQueuedNudgesForTarget for the
// text drains (gc nudge drain, with and without --inject): they hand a nudge's
// text to the agent without reading the pane, so they claim nothing while a
// nudge with a delivery attempt is waiting for the target. That nudge's text
// may be in the input line or already submitted through tmux, and the poller's
// delivery under its identity is what settles it (nudgequeue.ClaimFreshBatch).
func claimFreshQueuedNudgesForTarget(cityPath string, target nudgeTarget, now time.Time) ([]queuedNudge, error) {
	return claimQueuedNudgesMatching(cityPath, now, nudgequeue.ClaimFreshBatch, queuedNudgeMatchForTarget(cityPath, target), true, target)
}

// claimHookNudgesForTarget is claimFreshQueuedNudgesForTarget for a prompt hook.
//
// A prompt waits for this claim, so it leaves the shadow beads of other
// sessions' dead nudges to enqueues, pollers and the supervisor's sweep: one that
// cannot be closed costs a pass its whole maintenance budget. And since most
// prompts find nothing queued for their session, it looks
// before it locks. The queue file is replaced whole, so it can be read while
// another process holds the lock; a nudge queued a moment later is delivered as
// one queued just after the drain.
func claimHookNudgesForTarget(cityPath string, target nudgeTarget, now time.Time) ([]queuedNudge, error) {
	match := queuedNudgeMatchForTarget(cityPath, target)
	queue, err := nudgequeue.LoadQueueOnly(cityPath)
	if err != nil {
		return nil, err
	}
	lapsed := func(item queuedNudge) bool { return !item.LeaseUntil.After(now) && match(item) }
	if !slices.ContainsFunc(queue.Pending, match) && !slices.ContainsFunc(queue.InFlight, lapsed) {
		return nil, nil
	}
	var claimed []queuedNudge
	hookStep(cityPath, func() []queuedNudge {
		claimed, err = claimQueuedNudgesMatching(cityPath, now, nudgequeue.ClaimFreshBatch, match, false, target)
		return claimed
	})
	return claimed, err
}

// queuedNudgeMatchForTarget returns the claim filter for target's queued
// nudges. The census of live sessions it may need is read once, on first use.
func queuedNudgeMatchForTarget(cityPath string, target nudgeTarget) func(queuedNudge) bool {
	var (
		liveOnce sync.Once
		liveIDs  map[string]struct{}
	)
	liveSessions := func() map[string]struct{} {
		liveOnce.Do(func() {
			liveIDs = liveNudgeFenceSessionIDsForCity(cityPath)
		})
		return liveIDs
	}
	return func(item queuedNudge) bool {
		return queuedNudgeClaimableForTarget(target, item, liveSessions)
	}
}

func claimDueQueuedNudgesMatching(cityPath string, now time.Time, match func(queuedNudge) bool, target ...nudgeTarget) ([]queuedNudge, error) {
	return claimQueuedNudgesMatching(cityPath, now, nudgequeue.ClaimDueBatch, match, true, target...)
}

// claimQueuedNudgesMatching runs the queue's maintenance and then claim, the
// batch selection: nudgequeue.ClaimDueBatch, or nudgequeue.ClaimFreshBatch for
// a consumer that must leave attempted nudges alone. Without repairShadows the
// maintenance touches the queue file alone; an item it expires keeps an open
// shadow bead until a pass with repairShadows closes it.
func claimQueuedNudgesMatching(cityPath string, now time.Time, claim func(*nudgeQueueState, time.Time, time.Duration, func(queuedNudge) bool) []queuedNudge, match func(queuedNudge) bool, repairShadows bool, target ...nudgeTarget) ([]queuedNudge, error) {
	maint := nudgeMaintenanceStore{cityPath: cityPath}
	defer maint.close() //nolint:errcheck // best-effort
	var claimed []queuedNudge
	held := false
	err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		// Older items can be addressed by alias alone. Fence the resolved
		// recipient as well as sessions stamped on individual queue items.
		if held = len(target) > 0 && state.SessionHolds[target[0].sessionID] != nil; held {
			return nil
		}
		deadline := now.Add(nudgeEnqueueMaintenanceBudget)
		if err := recoverExpiredInFlightNudges(state, nil, now, deadline); err != nil {
			return err
		}
		if err := pruneExpiredQueuedNudges(state, nil, now, deadline); err != nil {
			return err
		}
		if repairShadows {
			if err := pruneDeadQueuedNudges(cityPath, state, nil, now, deadline); err != nil {
				return err
			}
		}
		claimed = claim(state, now, defaultQueuedNudgeClaimTTL, match)
		if len(target) > 0 && target[0].sessionName != "" {
			// Only a returned item changes hands. A label written onto an item
			// left waiting would end its current holder's reservation.
			returned := make(map[string]bool, len(claimed))
			for i := range claimed {
				claimed[i].SessionName = target[0].sessionName
				returned[claimed[i].ID] = true
			}
			for i := range state.InFlight {
				if returned[state.InFlight[i].ID] {
					state.InFlight[i].SessionName = target[0].sessionName
				}
			}
		}
		return nil
	})
	// What was claimed is waited for. Its delivery ends in a pass that repairs.
	if err == nil && repairShadows && len(claimed) == 0 && !held {
		maint.repairShadows(now, clock.Real{})
	}
	return claimed, err
}

func listQueuedNudges(cityPath, agentName string, now time.Time) ([]queuedNudge, []queuedNudge, []queuedNudge, error) {
	maint := nudgeMaintenanceStore{cityPath: cityPath}
	defer maint.close() //nolint:errcheck // best-effort
	var pending []queuedNudge
	var inFlight []queuedNudge
	var dead []queuedNudge
	err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		if err := tidyNudgeQueue(cityPath, state, now, now.Add(nudgeEnqueueMaintenanceBudget), clock.Real{}); err != nil {
			return err
		}
		for _, item := range state.Pending {
			if item.Agent == agentName {
				pending = append(pending, item)
			}
		}
		for _, item := range state.InFlight {
			if item.Agent == agentName {
				inFlight = append(inFlight, item)
			}
		}
		for _, item := range state.Dead {
			if item.Agent == agentName {
				dead = append(dead, item)
			}
		}
		return nil
	})
	if err == nil {
		maint.repairShadows(now, clock.Real{})
	}
	return pending, inFlight, dead, err
}

// listQueuedNudgesForTargetSnapshot returns target's queue buckets from a
// lock-free read of the persisted state (ga-2kzci3 FR5, ported from the
// unmerged ga-cn8dkj fix for the sibling cmdNudgeStatus regression). It is
// the read-only peer of listQueuedNudgesForTarget: it runs no maintenance
// pass, opens no bead store, takes no flock, and never writes.
//
// A liveness check like shouldKeepNudgePollerAlive must not wait on the
// queue's writer lock. Reading without the lock is safe because WithState
// rewrites state.json atomically (temp file + rename), so a reader always
// observes one whole snapshot, never a torn one.
//
// The bucketing below mirrors the in-memory effect of the recover/prune
// passes so the result matches what a maintaining caller would report,
// while mutating nothing. Dead-letter retention pruning is deliberately NOT
// mirrored: it depends on the bead store, and treating a not-yet-swept dead
// letter as still dead is harmless for a liveness check.
func listQueuedNudgesForTargetSnapshot(cityPath string, target nudgeTarget, now time.Time) ([]queuedNudge, []queuedNudge, []queuedNudge, error) {
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		return nil, nil, nil, err
	}
	var pending, inFlight, dead []queuedNudge
	add := func(bucket *[]queuedNudge, item queuedNudge) {
		if target.matchesQueueAgent(item.Agent) {
			*bucket = append(*bucket, item)
		}
	}
	expired := func(item queuedNudge) bool {
		return !item.ExpiresAt.IsZero() && !item.ExpiresAt.After(now)
	}
	// Mirrors recoverExpiredInFlightNudges: expired in-flight items read as
	// dead, and lease-expired ones read as pending again.
	for _, item := range state.InFlight {
		switch {
		case expired(item):
			if item.LastError == "" {
				item.LastError = "expired"
			}
			add(&dead, item)
		case item.LeaseUntil.IsZero() || !item.LeaseUntil.After(now):
			add(&pending, item)
		default:
			add(&inFlight, item)
		}
	}
	// Mirrors pruneExpiredQueuedNudges: expired pending items read as dead.
	for _, item := range state.Pending {
		if expired(item) {
			if item.LastError == "" {
				item.LastError = "expired"
			}
			add(&dead, item)
			continue
		}
		add(&pending, item)
	}
	for _, item := range state.Dead {
		add(&dead, item)
	}
	return pending, inFlight, dead, nil
}

func listQueuedNudgesForTarget(cityPath string, target nudgeTarget, now time.Time) ([]queuedNudge, []queuedNudge, []queuedNudge, error) {
	return listQueuedNudgesForTargetWithClock(cityPath, target, now, clock.Real{})
}

// listQueuedNudgesForTargetWithClock is the clock-injectable core of
// listQueuedNudgesForTarget (mirrors enqueueQueuedNudgeWithStoreAndClock's
// seam). Tests can pass a clock.Fake so the maintenance pass's
// now.Add(nudgeEnqueueMaintenanceBudget) deadline check is evaluated against
// a controlled clock instead of real wall-clock time, which otherwise races
// against this pass's own file I/O under -race.
func listQueuedNudgesForTargetWithClock(cityPath string, target nudgeTarget, now time.Time, clk clock.Clock) ([]queuedNudge, []queuedNudge, []queuedNudge, error) {
	status, err := readNudgeStatus(cityPath, target, now, clk)
	return status.Pending, status.InFlight, status.Dead, err
}

func readNudgeStatus(cityPath string, target nudgeTarget, now time.Time, clk clock.Clock) (nudgeStatusJSON, error) {
	maint := nudgeMaintenanceStore{cityPath: cityPath}
	defer maint.close() //nolint:errcheck // best-effort
	var status nudgeStatusJSON
	err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		if err := tidyNudgeQueue(cityPath, state, now, now.Add(nudgeEnqueueMaintenanceBudget), clk); err != nil {
			return err
		}
		status.DispatchSkips = state.DispatchSkips
		for _, item := range state.Pending {
			if target.matchesQueueAgent(item.Agent) {
				status.Pending = append(status.Pending, item)
			}
		}
		for _, item := range state.InFlight {
			if target.matchesQueueAgent(item.Agent) {
				status.InFlight = append(status.InFlight, item)
			}
		}
		status.DraftHold = draftHoldForTarget(state, target, status.Pending, status.InFlight)
		for _, item := range state.Dead {
			if target.matchesQueueAgent(item.Agent) {
				status.Dead = append(status.Dead, item)
			}
		}
		return nil
	})
	if err == nil {
		maint.repairShadows(now, clk)
	}
	return status, err
}

// draftHoldForTarget finds the hold of this target's session that one of the
// listed items waits on. A hold belongs to the session that read the composer,
// so an item's own routing fields do not have to name that session.
func draftHoldForTarget(state *nudgeQueueState, target nudgeTarget, queues ...[]queuedNudge) *nudgequeue.DraftHold {
	keys := make([]string, 0, len(state.DraftHolds))
	for key := range state.DraftHolds {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		hold := state.DraftHolds[key]
		if (target.sessionName != "" && key != target.sessionName) || !hold.MatchesSession(target.sessionID, target.continuationEpoch) {
			continue
		}
		for _, queue := range queues {
			if slices.ContainsFunc(queue, func(item queuedNudge) bool { return hold.Covers(key, item) }) {
				return &hold
			}
		}
	}
	return nil
}

func enqueueQueuedNudge(cityPath string, item queuedNudge) error {
	return enqueueQueuedNudgeWithStore(cityPath, beads.NudgesStore{}, item)
}

func rollbackQueuedNudge(cityPath string, front *nudgequeue.Store, item queuedNudge, reason string) error {
	if cityPath == "" || item.ID == "" {
		return nil
	}
	now := time.Now()
	found := false
	err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		removed := []queuedNudge(nil)
		state.Pending, removed = takeQueuedNudgesByID(state.Pending, item.ID, removed)
		state.InFlight, removed = takeQueuedNudgesByID(state.InFlight, item.ID, removed)
		for _, queued := range removed {
			found = true
			queued.LastError = reason
			queued.DeadAt = now.UTC()
			state.Dead = append(state.Dead, queued)
			if err := front.Terminalize(queued, "failed", reason, "", now); err != nil {
				return err
			}
		}
		sortQueuedNudges(state)
		return nil
	})
	if err != nil {
		return err
	}
	if found {
		return nil
	}
	item.LastError = reason
	return front.Terminalize(item, "failed", reason, "", now)
}

func takeQueuedNudgesByID(items []queuedNudge, id string, removed []queuedNudge) ([]queuedNudge, []queuedNudge) {
	if len(items) == 0 {
		return items, removed
	}
	filtered := make([]queuedNudge, 0, len(items))
	for _, item := range items {
		if item.ID == id {
			removed = append(removed, item)
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered, removed
}

func enqueueQueuedNudgeWithStore(cityPath string, store beads.NudgesStore, item queuedNudge) error {
	return enqueueQueuedNudgeWithStoreAndClock(cityPath, store, item, clock.Real{})
}

func enqueueQueuedNudgeWithStoreAndClock(cityPath string, store beads.NudgesStore, item queuedNudge, clk clock.Clock) error {
	return enqueueQueuedNudgePatiently(cityPath, store, item, clk, nil)
}

func enqueueQueuedNudgePatiently(cityPath string, store beads.NudgesStore, item queuedNudge, clk clock.Clock, patience *nudgeLockPatience) error {
	ownStore := false
	var opened beads.Store
	if store.Store == nil {
		store, opened = openOwnedNudgeBeadStore(cityPath)
		ownStore = true
	}
	if ownStore {
		defer closeBeadStoreHandle(opened) //nolint:errcheck // best-effort
	}
	var front *nudgequeue.Store
	if store.Store != nil {
		front = nudgeFrontDoor(store)
	}
	beadID, created, err := ensureQueuedNudgeBead(store, item)
	if err != nil {
		return err
	}
	if beadID != "" {
		item.BeadID = beadID
	}
	err = patience.withState(cityPath, func(state *nudgeQueueState) error {
		now := clk.Now()
		if item.OriginID != "" {
			if err := nudgequeue.RecordReplay(state, item.OriginID, item.ID, now); err != nil {
				return err
			}
		}
		deadline := now.Add(nudgeEnqueueMaintenanceBudget)
		if err := tidyNudgeQueue(cityPath, state, now, deadline, clk); err != nil {
			return err
		}
		if queuedNudgeExists(state, item.ID) {
			return nil
		}
		// Supersede pending and in-flight nudges for the same (agent, source,
		// reference). The repair below closes their shadow beads. A gc session
		// nudge has words of its own, so it gives way only to a later one under
		// the same --dedupe-key, as in a session hold.
		ownWords := (item.Source == "session" || item.Source == "order") && item.HoldKey == ""
		if !ownWords && item.Reference != nil && item.Reference.ID != "" {
			matchesSupersession := func(existing queuedNudge) bool {
				return existing.Agent == item.Agent && existing.Source == item.Source && existing.HoldKey == item.HoldKey &&
					existing.Reference != nil && existing.Reference.Kind == item.Reference.Kind &&
					existing.Reference.ID == item.Reference.ID
			}
			filtered := state.Pending[:0]
			for i, existing := range state.Pending {
				if clk.Now().After(deadline) {
					filtered = append(filtered, state.Pending[i:]...)
					break
				}
				if matchesSupersession(existing) {
					existing.DeadAt = now.UTC()
					existing.LastError = "superseded"
					state.Dead = append(state.Dead, existing)
					continue
				}
				filtered = append(filtered, existing)
			}
			state.Pending = filtered
			// Also supersede in-flight nudges. Note: an active delivery may
			// already be running for a superseded item. When it completes, its
			// ack/failure won't find the item in InFlight and will no-op.
			// This causes at most one redundant delivery, not data corruption.
			inFlight := state.InFlight[:0]
			for i, existing := range state.InFlight {
				if clk.Now().After(deadline) {
					inFlight = append(inFlight, state.InFlight[i:]...)
					break
				}
				if matchesSupersession(existing) {
					existing.DeadAt = now.UTC()
					existing.LastError = "superseded"
					state.Dead = append(state.Dead, existing)
					continue
				}
				inFlight = append(inFlight, existing)
			}
			state.InFlight = inFlight
		}
		state.Pending = append(state.Pending, item)
		sortQueuedNudges(state)
		return nil
	})
	if patience != nil && errors.Is(err, nudgequeue.ErrLockTimeout) {
		// The reminder waits beside the queue until the queue is free. It may come
		// late, because it is checked against its mail before it is delivered.
		asideErr := nudgequeue.SetAside(cityPath, item)
		if asideErr == nil {
			// No wake of the dispatcher: it would wait for the same lock.
			if patience.aside != nil {
				patience.aside()
			}
			return nil
		}
		err = errors.Join(err, asideErr)
	}
	if err != nil && created && store.Store != nil && beadID != "" {
		// Roll back the leaked shadow bead through the nudge front door, which
		// stamps the canonical close_reason before Close so BdStore.Close can
		// forward it as `bd close --reason` and satisfy validation.on-close=error.
		// Preserve the original enqueue error, but return rollback failures too
		// so leaked open nudge beads are diagnosable.
		if rbErr := nudgeFrontDoor(store).RollbackEnqueue(beadID); rbErr != nil {
			err = errors.Join(err, fmt.Errorf("rollback nudge bead %q: %w", beadID, rbErr))
		}
	}
	if err == nil {
		// Best-effort wake of the supervisor's nudge dispatcher. Legacy-mode
		// cities and ad-hoc invocations (no listener) get a fast dial
		// failure and fall through to the per-session poller / patrol tick.
		pingNudgeWakeSocket(cityPath)
		// Best-effort as well: the nudge is queued, and a later pass repairs.
		_ = repairNudgeShadows(cityPath, func() *nudgequeue.Store { return front }, clk.Now(), clk)
	}
	return err
}

// withdrawQueuedNudges takes nudges off the queue whose text must not be sent
// any more. Nothing has been delivered here, so unlike a delivery's record it
// fails as a whole, and the caller holds the nudges back.
func withdrawQueuedNudges(cityPath string, ids []string, reason string) error {
	maint := nudgeMaintenanceStore{cityPath: cityPath}
	defer maint.close() //nolint:errcheck // best-effort
	now := time.Now()
	err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		if err := tidyNudgeQueue(cityPath, state, now, now.Add(nudgeEnqueueMaintenanceBudget), clock.Real{}); err != nil {
			return err
		}
		for _, item := range takeQueuedNudges(state, ids) {
			if err := markQueuedNudgeTerminal(maint.ensureOpen(), item, "failed", reason, "delivery-withdrawn", now); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		maint.repairShadows(now, clock.Real{})
	}
	return err
}

// withdrawHookNudges is withdrawQueuedNudges for a prompt hook, which holds the
// claim on items, keeps a prompt waiting and can be stopped at any moment. It
// closes their shadow beads together and before it takes the queue lock, so
// neither the hook's own time nor the wait it causes others grows with the
// number of items. Stopped on the way, it leaves them in the queue, and a later
// prompt withdraws them. The queue's maintenance is left to others, as in
// claimHookNudgesForTarget.
func withdrawHookNudges(cityPath string, store beads.NudgesStore, items []queuedNudge, reason string) error {
	if err := nudgeFrontDoor(store).TerminalizeAll(items, "failed", reason, "delivery-withdrawn", time.Now()); err != nil {
		return err
	}
	return withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		takeQueuedNudges(state, queuedNudgeIDs(items))
		return nil
	})
}

// queuedNudgeReleaseAfter reports whether a delivery error leaves the nudges
// undelivered rather than failed, so their claims are released without
// spending one of their bounded attempts, and when a later pass may claim them
// again. A session that went away may be back at once. A permission prompt the
// runtime refused to type into (#2892) stays up until someone answers it, so
// claiming the nudges again on the very next pass would only be refused again.
func queuedNudgeReleaseAfter(err error, now time.Time) (time.Time, bool) {
	switch {
	case errors.Is(err, runtime.ErrPendingInteraction):
		return now.Add(defaultQueuedNudgeRetryDelay), true
	case errors.Is(err, runtime.ErrSessionNotFound):
		return time.Time{}, true
	default:
		return time.Time{}, false
	}
}

func releaseQueuedNudgeClaims(cityPath string, ids []string) error {
	return releaseRefusedNudgeClaims(cityPath, ids, time.Time{}, nil)
}

// releaseRefusedNudgeClaims returns claimed nudges to pending. A non-zero
// deliverAfter keeps them from being claimed again before then. A refusal is why
// their delivery came to nothing; nil says that none was tried.
func releaseRefusedNudgeClaims(cityPath string, ids []string, deliverAfter time.Time, refusal error) error {
	if len(ids) == 0 {
		return nil
	}
	maint := nudgeMaintenanceStore{cityPath: cityPath}
	defer maint.close() //nolint:errcheck // best-effort
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	now := time.Now()
	err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		if err := tidyNudgeQueue(cityPath, state, now, now.Add(nudgeEnqueueMaintenanceBudget), clock.Real{}); err != nil {
			return err
		}
		if refusal != nil {
			for i, item := range state.InFlight {
				if want[item.ID] {
					state.InFlight[i] = refusedQueuedNudge(item, refusal, now)
				}
			}
		}
		releaseNudgeClaims(state, deliverAfter, func(item queuedNudge) bool { return want[item.ID] })
		return nil
	})
	if err == nil {
		maint.repairShadows(now, clock.Real{})
	}
	return err
}

// releaseNudgeClaims moves the claimed nudges that match picks back to pending.
func releaseNudgeClaims(state *nudgeQueueState, deliverAfter time.Time, match func(queuedNudge) bool) {
	inFlight := state.InFlight[:0]
	for _, item := range state.InFlight {
		if !match(item) {
			inFlight = append(inFlight, item)
			continue
		}
		item.ClaimedAt = time.Time{}
		item.LeaseUntil = time.Time{}
		if !deliverAfter.IsZero() {
			item.DeliverAfter = deliverAfter.UTC()
		}
		state.Pending = append(state.Pending, item)
	}
	state.InFlight = inFlight
	sortQueuedNudges(state)
}

func recordQueuedNudgeFailure(cityPath string, ids []string, cause error, now time.Time) error {
	return recordQueuedNudgeFailureWithStore(cityPath, beads.NudgesStore{}, ids, cause, now)
}

func recordQueuedNudgeFailureWithStore(cityPath string, store beads.NudgesStore, ids []string, cause error, now time.Time) error {
	_, err := recordQueuedNudgeFailureDetailed(cityPath, store, ids, cause, now)
	return err
}

// The dead-lettered slice reports which of the given IDs actually reached the
// dead letter queue in this pass, which is not the same set the caller asked
// for: an item delivered and acked since the caller last read the queue is
// simply gone by the time the write pass takes the lock. doNudgeDrop reports
// per-ID outcomes from this slice for exactly that reason;
// recordQueuedNudgeFailureWithStore discards it.
func recordQueuedNudgeFailureDetailed(cityPath string, store beads.NudgesStore, ids []string, cause error, now time.Time) ([]queuedNudge, error) {
	return recordQueuedNudgeFailureForTarget(nudgeTarget{cityPath: cityPath}, store, ids, cause, now)
}

func recordQueuedNudgeFailureForTarget(target nudgeTarget, store beads.NudgesStore, ids []string, cause error, now time.Time) ([]queuedNudge, error) {
	cityPath := target.cityPath
	if len(ids) == 0 {
		return nil, nil
	}
	ownStore := false
	var opened beads.Store
	if store.Store == nil {
		store, opened = openOwnedNudgeBeadStore(cityPath)
		ownStore = true
	}
	if ownStore {
		defer closeBeadStoreHandle(opened) //nolint:errcheck // best-effort
	}
	var front *nudgequeue.Store
	if store.Store != nil {
		front = nudgeFrontDoor(store)
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	var deadLettered []queuedNudge
	var notices []draftHoldNotice
	err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		deadLettered = deadLettered[:0]
		notices = notices[:0]
		if err := tidyNudgeQueue(cityPath, state, now, now.Add(nudgeEnqueueMaintenanceBudget), clock.Real{}); err != nil {
			return err
		}
		var requeued []queuedNudge
		var dead []queuedNudge
		pending := state.Pending[:0]
		for _, item := range state.Pending {
			if !want[item.ID] {
				pending = append(pending, item)
				continue
			}
			updated, deadLetter := failedQueuedNudge(item, cause, now)
			if deadLetter {
				dead = append(dead, updated)
				deadLettered = append(deadLettered, updated)
				continue
			}
			requeued = append(requeued, updated)
		}
		state.Pending = pending
		inFlight := state.InFlight[:0]
		for _, item := range state.InFlight {
			if !want[item.ID] {
				inFlight = append(inFlight, item)
				continue
			}
			updated, deadLetter := failedQueuedNudge(item, cause, now)
			if deadLetter {
				dead = append(dead, updated)
				deadLettered = append(deadLettered, updated)
				continue
			}
			requeued = append(requeued, updated)
		}
		state.InFlight = inFlight
		state.Dead = append(state.Dead, dead...)
		if isNudgeDraftHold(cause) {
			noticeDelay := time.Minute
			if target.cfg != nil {
				noticeDelay = target.cfg.Session.NudgeHoldNoticeDelayDuration()
			}
			unseen := errors.Is(cause, runtime.ErrNudgePasteUnseen)
			for _, item := range requeued {
				// Claim can admit an unfenced item or rebind a superseded generation.
				// The hold names the session that read the composer. The queued
				// item keeps its own routing, so any session it matches can claim it.
				observer := item
				if target.sessionID != "" {
					observer.SessionID = target.sessionID
					observer.ContinuationEpoch = target.continuationEpoch
				}
				if target.sessionName != "" {
					observer.SessionName = target.sessionName
				}
				if notice := reserveDraftHoldNotice(state, observer, unseen, now, noticeDelay); notice != nil {
					notices = append(notices, *notice)
				}
			}
		}
		state.Pending = append(state.Pending, requeued...)
		sortQueuedNudges(state)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Mark backing beads terminal outside the queue lock, best-effort. The
	// dead-letter transition above is authoritative; a failed bead write must
	// not roll it back, or the items bounce between InFlight and Pending
	// forever and stale backlogs wedge every delivery pass that claims them.
	// repairNudgeShadows closes them, in one batch however many they are, and
	// those a later queue operation still finds open.
	if repairErr := repairNudgeShadows(cityPath, func() *nudgequeue.Store { return front }, now, clock.Real{}); repairErr != nil && len(deadLettered) > 0 && nudgeWarningWriter != nil {
		fmt.Fprintf(nudgeWarningWriter, "gc nudge: warning: marking %d dead-lettered nudges terminal: %v\n", len(deadLettered), repairErr) //nolint:errcheck
	}
	var noticeErr error
	for _, notice := range notices {
		noticeErr = errors.Join(noticeErr, notice.deliver(cityPath, now))
	}
	return deadLettered, noticeErr
}

func isNudgeDraftHold(cause error) bool {
	return errors.Is(cause, runtime.ErrNudgeDraftUnowned) || errors.Is(cause, runtime.ErrNudgeDraftUnmatched)
}

// queuedAfterLivePaste marks a nudge that is queued while its text is already
// in the session's input line: its live attempt pasted the text, and a look
// for a permission prompt (#2892) then refused the Enter. The queue's delivery
// has to find that paste and send the submit only, which it does when it asks
// for the same text under the identity the text was pasted under. Where the
// look refused a later key, after an Enter that may have taken, the runtime
// holds a retry receipt under that identity, and the same delivery settles it:
// an emptied line is acknowledged, never pasted again.
//
// The mark is the stamp a claim puts on an item before its delivery
// (nudgequeue.ClaimDueBatch): the live attempt was this nudge's first one. The
// claim gives an attempted item its turn before fresh ones and claims it with
// the items of its own attempt only, so the nudge is delivered alone, under its
// own identity. Without the stamp it is claimed in one batch with any other
// fresh item for the session and delivered under the batch's identity and
// text: the waiting paste is then held as another owner's until its
// reservation runs out, submitted by the recovery, and pasted a second time
// inside the batch.
//
// No attempt is counted. A prompt nobody has answered is not a failure of the
// nudge (see queuedNudgeReleaseAfter), so it must not bring the dead letter
// closer.
func queuedAfterLivePaste(item queuedNudge, now time.Time) queuedNudge {
	if item.FirstAttemptAt.IsZero() && item.Attempts == 0 {
		item.FirstAttemptAt = now.UTC()
	}
	item.LastAttemptAt = now.UTC()
	return item
}

func failedQueuedNudge(item queuedNudge, cause error, now time.Time) (queuedNudge, bool) {
	item.BlockedBy = ""
	var owner *runtime.NudgeRetryOwnerError
	if errors.As(cause, &owner) {
		item.BlockedBy = owner.ID
	}
	if item.FirstAttemptAt.IsZero() && item.LastAttemptAt.IsZero() && item.Attempts == 0 && !errors.Is(cause, errNudgeSessionFenceMismatch) {
		item.FirstAttemptAt = now.UTC()
	}
	held := isNudgeDraftHold(cause)
	if held {
		item.DraftHoldAttempts++
	}
	if errors.Is(cause, tmux.ErrNudgeDraftDeferred) {
		item = refusedQueuedNudge(item, cause, now)
	}
	if !errors.Is(cause, tmux.ErrNudgeDraftDeferred) || held {
		if !errors.Is(cause, runtime.ErrNudgeAwaitsTurnEnd) {
			item.Attempts++
		}
		item.LastAttemptAt = now.UTC()
	}
	item.LastError = cause.Error()
	item.ClaimedAt = time.Time{}
	item.LeaseUntil = time.Time{}
	if errors.Is(cause, errNudgeManualDrop) {
		item.DismissedAt = now.UTC()
	}
	if errors.Is(cause, runtime.ErrNudgeDraftOwnershipLost) {
		item.LastError = "draft_ownership_lost"
	}
	if errors.Is(cause, errNudgeSessionFenceMismatch) || errors.Is(cause, runtime.ErrNudgeDraftOwnershipLost) {
		item.DeadAt = now.UTC()
		return item, true
	}
	if item.Attempts-item.DraftHoldAttempts >= defaultQueuedNudgeMaxAttempts || (!item.ExpiresAt.IsZero() && !item.ExpiresAt.After(now)) {
		item.DeadAt = now.UTC()
		return item, true
	}
	item.DeliverAfter = now.Add(defaultQueuedNudgeRetryDelay).UTC()
	return item, false
}

func terminalStateForDeadQueuedNudge(item queuedNudge) string {
	switch strings.TrimSpace(item.LastError) {
	case "expired":
		return "expired"
	case "superseded":
		return "superseded"
	default:
		return "failed"
	}
}

// noMaintenanceDeadline returns a deadline far enough in the future that a
// nudge-queue maintenance pass never stops early. Used by tests that
// exercise the recover/prune primitives' own full-drain behavior directly.
// Every production call site is bounded instead -- nudgeEnqueueMaintenanceBudget
// for per-call maintenance (claim, list, ack, release, record-failure),
// nudgeMaintenanceSweepBudget for the supervisor's whole-queue sweep -- per
// ga-2kzci3: an unconditional full-backlog drain on every call does
// unbounded O(backlog) work under the queue's exclusive flock, and the
// recover/prune passes already bail out cleanly on deadline, leaving the
// remainder for the next bounded pass to pick up.
func noMaintenanceDeadline() time.Time {
	return time.Now().Add(24 * time.Hour)
}

// recordNudgeDispatchSkips merges a dispatch tick's per-reason skip counts
// into the queue state's running totals. Called at most once per tick, after
// the per-session loop finishes, so it never nests inside the loop's own
// withNudgeQueueState-backed calls (claimDueQueuedNudgesForTarget et al) —
// the queue lock is a per-process flock and is not reentrant.
func recordNudgeDispatchSkips(cityPath string, counts map[string]int64, undelivered ...undeliveredNudges) error {
	if len(counts) == 0 {
		return nil
	}
	now := nudgePollNow()
	var notices []backlogNotice
	err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		notices = notices[:0]
		if state.DispatchSkips == nil {
			state.DispatchSkips = make(map[string]int64, len(counts))
		}
		for reason, n := range counts {
			state.DispatchSkips[reason] += n
		}
		for _, waiting := range undelivered {
			waiting.recordLook(state, now)
			if notice := reserveBacklogNotice(state, waiting.target, now); notice != nil {
				notices = append(notices, *notice)
			}
		}
		return nil
	})
	if err != nil || len(notices) == 0 {
		return err
	}
	// Bound mail latency for the entire tick, regardless of session count.
	ctx, cancel := context.WithTimeout(context.Background(), nudgeDeadLetterMailBudget)
	defer cancel()
	for _, notice := range notices {
		err = errors.Join(err, deliverNudgeNotice(ctx, "backlog", notice.key, notice.send))
	}
	return err
}

// nudgeMaintenanceSweepBudget bounds how long a single
// runNudgeQueueMaintenanceSweep pass is allowed to consider itself current
// for, relative to the caller's own now (ga-2kzci3 FR3). Unlike
// noMaintenanceDeadline (real-wall-clock + 24h, used by the latency-
// insensitive callers that must always drain the full backlog), this
// deadline is derived from the passed-in now so a stale now -- one whose
// budget has already elapsed relative to the real clock -- causes the
// per-item bail check in recoverExpiredInFlightNudgesWithClock /
// pruneExpiredQueuedNudgesWithClock / pruneDeadQueuedNudgesWithClock to stop
// before mutating anything, rather than silently draining the whole backlog
// against a wall-clock deadline that ignores how stale now actually is.
// Comfortably above a realistic single-pass sweep duration and comfortably
// below the staleness a caller is expected to catch.
const nudgeMaintenanceSweepBudget = 5 * time.Minute

// nudgeMaintenanceDebounceWindow bounds how close together two
// runNudgeQueueMaintenanceSweep calls for the same city can be, in terms of
// their own now, before the second is treated as a redundant same-tick
// sweep and skipped (ga-2kzci3 FR4). The sweep has one production caller,
// dispatchAllQueuedNudges (nudge_dispatcher.go), which runs it once per
// dispatch pass, before the per-session loop -- so the bursts come from how
// often a pass fires, not from the session count. nudgeDispatchTick fires
// on every wake-socket signal plus once at the end of each patrol tick, so
// a busy city can invoke this many times in quick succession for the same
// queue.
const nudgeMaintenanceDebounceWindow = time.Second

var (
	nudgeMaintenanceDebounceMu  sync.Mutex
	nudgeMaintenanceLastSweepAt = map[string]time.Time{}
)

// nudgeMaintenanceSweepDebounced reports whether a sweep for cityPath at now
// falls within nudgeMaintenanceDebounceWindow of the now of the last sweep
// that actually ran for that city, and if not, records now as that marker.
// A debounced call leaves the marker untouched.
func nudgeMaintenanceSweepDebounced(cityPath string, now time.Time) bool {
	nudgeMaintenanceDebounceMu.Lock()
	defer nudgeMaintenanceDebounceMu.Unlock()
	if last, ok := nudgeMaintenanceLastSweepAt[cityPath]; ok {
		elapsed := now.Sub(last)
		if elapsed < 0 {
			elapsed = -elapsed
		}
		if elapsed < nudgeMaintenanceDebounceWindow {
			return true
		}
	}
	nudgeMaintenanceLastSweepAt[cityPath] = now
	return false
}

// runNudgeQueueMaintenanceSweep runs the queue's recover/TTL-expiry/dead-
// letter-retention passes over the whole queue, independent of whether any
// pending item currently matches an open session. Every other maintenance
// call site (claimDueQueuedNudgesMatching, listQueuedNudges,
// listQueuedNudgesForTarget, ...) only runs these passes as a side effect of
// an operation scoped to a specific agent/target, so an item whose target
// never matches never gets swept by any of them. The supervisor dispatch
// tick is the one path that iterates the whole queue every cycle regardless
// of match outcome, so it owns running this sweep unconditionally.
func runNudgeQueueMaintenanceSweep(cityPath string, now time.Time) error {
	if nudgeMaintenanceSweepDebounced(cityPath, now) {
		return nil
	}
	maint := nudgeMaintenanceStore{cityPath: cityPath}
	defer maint.close() //nolint:errcheck // best-effort
	if err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		return tidyNudgeQueue(cityPath, state, now, now.Add(nudgeMaintenanceSweepBudget), clock.Real{})
	}); err != nil {
		return err
	}
	maint.repairShadows(now, clock.Real{})
	return nil
}

func pruneExpiredQueuedNudges(state *nudgeQueueState, front *nudgequeue.Store, now, deadline time.Time) error {
	return pruneExpiredQueuedNudgesWithClock(state, front, now, deadline, clock.Real{})
}

func pruneExpiredQueuedNudgesWithClock(state *nudgeQueueState, front *nudgequeue.Store, now, deadline time.Time, clk clock.Clock) error {
	filtered := state.Pending[:0]
	for i, item := range state.Pending {
		if clk.Now().After(deadline) {
			filtered = append(filtered, state.Pending[i:]...)
			break
		}
		if queuedNudgeExpired(state, item, now) {
			item.DeadAt = now.UTC()
			if item.LastError == "" {
				item.LastError = "expired"
			}
			state.Dead = append(state.Dead, item)
			// Best-effort: remove expired item from pending even if bead update fails.
			// A failed bead update here would trap the item in pending forever.
			_ = front.Terminalize(item, "expired", item.LastError, "", now)
			continue
		}
		filtered = append(filtered, item)
	}
	state.Pending = filtered
	sortQueuedNudges(state)
	return nil
}

func recoverExpiredInFlightNudges(state *nudgeQueueState, front *nudgequeue.Store, now, deadline time.Time) error {
	return recoverExpiredInFlightNudgesWithClock(state, front, now, deadline, clock.Real{})
}

func recoverExpiredInFlightNudgesWithClock(state *nudgeQueueState, front *nudgequeue.Store, now, deadline time.Time, clk clock.Clock) error {
	filtered := state.InFlight[:0]
	for i, item := range state.InFlight {
		if clk.Now().After(deadline) {
			filtered = append(filtered, state.InFlight[i:]...)
			break
		}
		if queuedNudgeExpired(state, item, now) {
			item.DeadAt = now.UTC()
			if item.LastError == "" {
				item.LastError = "expired"
			}
			state.Dead = append(state.Dead, item)
			// Best-effort: remove expired item from in-flight even if bead update fails.
			_ = front.Terminalize(item, "expired", item.LastError, "", now)
			continue
		}
		if item.LeaseUntil.IsZero() || !item.LeaseUntil.After(now) {
			item.ClaimedAt = time.Time{}
			item.LeaseUntil = time.Time{}
			item.DeliverAfter = now.UTC()
			// Whoever claimed it recorded neither a delivery nor a failure.
			item.PossibleRepeat = true
			state.Pending = append(state.Pending, item)
			continue
		}
		filtered = append(filtered, item)
	}
	state.InFlight = filtered
	sortQueuedNudges(state)
	return nil
}

// pruneDeadQueuedNudges preserves unresolved dead letters for seven days and
// disposition receipts for one hour. Cap losses are notified after commit.
func pruneDeadQueuedNudges(cityPath string, state *nudgeQueueState, front *nudgequeue.Store, now, deadline time.Time) error {
	return pruneDeadQueuedNudgesWithClock(cityPath, state, front, now, deadline, clock.Real{})
}

func pruneDeadQueuedNudgesWithClock(cityPath string, state *nudgeQueueState, front *nudgequeue.Store, now, deadline time.Time, clk clock.Clock) error {
	// Give capped payloads the first use of the budget, before retrying any
	// retained repair. Each lookup here removes a payload even if it fails,
	// so later passes advance instead of retrying an unchanged prefix.
	var tombstones []nudgequeue.Tombstone
	filtered := state.Dead[:0]
	for i, item := range state.Dead {
		if clk.Now().After(deadline) {
			filtered = append(filtered, state.Dead[i:]...)
			break
		}
		// Legacy entries without a transition time get a full recovery window.
		if item.DeadAt.IsZero() {
			item.DeadAt = now.UTC()
		}
		if !item.DeadAt.Add(nudgequeue.DeadLetterRetention).After(now) {
			if !item.ShadowSettled && !repairDeadQueuedNudge(front, item) {
				tombstones = append(tombstones, nudgequeue.Tombstone{
					ID: item.ID, BeadID: item.BeadID, Agent: item.Agent, SessionID: item.SessionID,
					Source: item.Source, Reference: item.Reference,
					TerminalState: terminalStateForDeadQueuedNudge(item), TerminalReason: terminalReasonForDeadQueuedNudge(item),
					TerminalAt: item.DeadAt, DeletedAt: now.UTC(), RepairPending: true,
				})
			}
			continue
		}
		filtered = append(filtered, item)
	}
	state.Dead = filtered

	pruneNudgeTombstones(cityPath, state, front, now, deadline, clk)
	// These repairs were attempted during expiry; do not retry them twice
	// in one pass. Rotation of the older backlog is persisted ahead of them.
	state.Tombstones = append(state.Tombstones, tombstones...)
	filtered = state.Dead[:0]
	for i, item := range state.Dead {
		if clk.Now().After(deadline) {
			filtered = append(filtered, state.Dead[i:]...)
			break
		}
		if !item.ShadowSettled {
			if !repairDeadQueuedNudge(front, item) {
				filtered = append(filtered, item)
				continue
			}
			item.ShadowSettled = true
		}
		// Reconcile the shadow before pruning even an expired receipt: wait
		// finalization consumes that terminal state to prevent re-enqueueing.
		if !item.DeadLetterPruneAt().After(now) {
			continue
		}
		filtered = append(filtered, item)
	}
	state.Dead = filtered
	return nil
}

func queuedNudgeExists(state *nudgeQueueState, id string) bool {
	for _, item := range state.Pending {
		if item.ID == id {
			return true
		}
	}
	for _, item := range state.InFlight {
		if item.ID == id {
			return true
		}
	}
	for _, item := range state.Dead {
		if item.ID == id {
			return true
		}
	}
	if _, found := state.Tombstone(id); found {
		return true
	}
	_, found := state.DeliveredShadow(id)
	return found
}

func sortQueuedNudges(state *nudgeQueueState) {
	nudgequeue.SortState(state)
}

// nudgeQueueLockWait is the ordinary wait for the queue lock. Tests shorten it.
var nudgeQueueLockWait = nudgequeue.DefaultLockWait

func withNudgeQueueState(cityPath string, fn func(*nudgeQueueState) error) error {
	return withNudgeQueueStateWait(cityPath, nudgeQueueLockWait, fn)
}

func withNudgeQueueStateWait(cityPath string, wait time.Duration, fn func(*nudgeQueueState) error) error {
	var newlyDead, lost []queuedNudge
	// What this process delivered and could not record goes first, before fn can
	// expire it or claim it again. If this change fails too, so does fn.
	delivered := rememberedNudgeDeliveries(cityPath)
	err := nudgequeue.WithStateWait(cityPath, wait, func(state *nudgeQueueState) error {
		for _, d := range delivered {
			d.record(state)
		}
		previous := make(map[string]queuedNudge, len(state.Dead))
		for _, item := range state.Dead {
			previous[item.ID] = item
		}
		if err := fn(state); err != nil {
			return err
		}
		for _, item := range state.Dead {
			if _, ok := previous[item.ID]; !ok {
				newlyDead = append(newlyDead, item)
			}
			delete(previous, item.ID)
		}
		for _, item := range previous {
			_, tombstoned := state.Tombstone(item.ID)
			if item.UnresolvedDeadLetter() || tombstoned {
				lost = append(lost, item)
			}
		}
		return nil
	})
	if err == nil {
		forgetNudgeDeliveries(cityPath, delivered)
		if releaseErr := retryNudgeReservationReleases(cityPath); releaseErr != nil && nudgeWarningWriter != nil {
			fmt.Fprintf(nudgeWarningWriter, "gc nudge: terminal queue state saved; reservation cleanup failed: %v\n", releaseErr) //nolint:errcheck
		}
		notifyNudgeDeadLetters(cityPath, newlyDead, lost)
	}
	return err
}

func nudgePollerPIDPath(cityPath, sessionName, agentName string) string {
	return citylayout.RuntimePath(cityPath, "nudges", "pollers", nudgepoller.PollerFileStem(sessionName, agentName)+".pid")
}

// reapStaleNudgePollers lists outside the lock, then checks each PID under
// the same locks as spawn and lease. Leave busy keys for the next sweep.
// Keep per-key lock inodes until the release after the one shipping #266
// and until no pre-#266 build can open or wait on them.
func reapStaleNudgePollers(cityPath string) error {
	pollersDir := citylayout.RuntimePath(cityPath, "nudges", "pollers")
	entries, err := os.ReadDir(pollersDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading nudge pollers dir: %w", err)
	}
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".pid") {
			continue
		}
		pidPath := filepath.Join(pollersDir, entry.Name())
		if err := nudgepoller.WithPIDLockIfAvailable(pidPath, func() error {
			return reapStaleNudgePollerLocked(pidPath)
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func reapStaleNudgePollerLocked(pidPath string) error {
	data, err := os.ReadFile(pidPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read nudge poller pid %q: %w", pidPath, err)
	}
	pidText := strings.TrimSpace(string(data))
	var pid int
	if n, parseErr := fmt.Sscanf(pidText, "%d", &pid); parseErr == nil && n == 1 && pidutil.Alive(pid) {
		return nil
	}
	if err := os.Remove(pidPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale nudge poller pid %q: %w", pidPath, err)
	}
	return nil
}

var errNudgePollerRunning = errors.New("nudge poller already running")

func acquireNudgePollerLease(cityPath, sessionName, agentName string) (func(), error) {
	pidPath := nudgePollerPIDPath(cityPath, sessionName, agentName)
	if err := os.MkdirAll(filepath.Dir(pidPath), 0o755); err != nil {
		return nil, fmt.Errorf("creating nudge poller dir: %w", err)
	}
	pid := []byte(fmt.Sprintf("%d\n", os.Getpid()))
	release := func() {
		current, err := os.ReadFile(pidPath)
		if err != nil {
			return
		}
		if strings.TrimSpace(string(current)) == strings.TrimSpace(string(pid)) {
			_ = os.Remove(pidPath)
		}
	}
	err := nudgepoller.WithPIDLock(pidPath, func() error {
		current, err := os.ReadFile(pidPath)
		switch {
		case err == nil && strings.TrimSpace(string(current)) == strings.TrimSpace(string(pid)):
			return nil
		case err == nil:
			if running, _ := existingPollerPID(pidPath, cityPath, sessionName, agentName); running {
				return errNudgePollerRunning
			}
		case !errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("read nudge poller pid: %w", err)
		}
		return writeNudgePollerPID(pidPath, os.Getpid())
	})
	if err != nil {
		return nil, err
	}
	return release, nil
}

func existingPollerPID(pidPath, cityPath, sessionName, agentName string) (bool, error) {
	data, err := os.ReadFile(pidPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	pidText := strings.TrimSpace(string(data))
	if pidText == "" {
		return false, nil
	}
	var pid int
	if _, err := fmt.Sscanf(pidText, "%d", &pid); err != nil || pid <= 0 {
		return false, nil
	}
	if cityPath == "" || sessionName == "" || agentName == "" {
		return false, nil
	}
	if pidutil.AliveWithCmdline(pid, nudgepoller.CmdlineMatcher(cityPath, sessionName, agentName)) {
		return true, nil
	}
	return false, nil
}

func writeNudgePollerPID(pidPath string, pid int) error {
	data := []byte(fmt.Sprintf("%d\n", pid))
	if err := fsys.WriteFileIfContentOrModeChangedAtomic(fsys.OSFS{}, pidPath, data, 0o644); err != nil {
		return fmt.Errorf("write nudge poller pid: %w", err)
	}
	return nil
}
