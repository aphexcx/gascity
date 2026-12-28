package worker

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/pricing"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/usage"
)

var (
	// ErrHandleConfig reports that a worker handle was constructed with an
	// incomplete or invalid configuration.
	ErrHandleConfig = errors.New("worker handle configuration is invalid")
	// ErrHistoryUnavailable reports that the worker has no discoverable
	// transcript yet.
	ErrHistoryUnavailable = errors.New("worker history is unavailable")
)

// StateHandle exposes worker lifecycle state queries.
type StateHandle interface {
	State(context.Context) (State, error)
}

// LifecycleHandle exposes worker lifecycle control operations.
type LifecycleHandle interface {
	Start(context.Context) error
	StartResolved(context.Context, string, runtime.Config) error
	StartResolvedWithPreparation(context.Context, string, runtime.Config, func(runtime.Config) (runtime.Config, error)) (bool, error)
	Attach(context.Context) error
	Create(context.Context, CreateMode) (sessionpkg.Info, error)
	Reset(context.Context) error
	Stop(context.Context) error
	// StopForShutdown is Stop with CITY-SHUTDOWN intent, for the `gc stop` /
	// `gc restart` sweep only. It carries latitude on lifecycle states that have
	// no live turn to suspend (notably draining), which a targeted operator Stop
	// must keep rejecting.
	StopForShutdown(context.Context) error
	Kill(context.Context) error
	Close(context.Context) error
	CloseDetailed(context.Context) (sessionpkg.CloseResult, error)
	Rename(context.Context, string) error
	StateHandle
}

// MessagingHandle exposes live input delivery operations.
type MessagingHandle interface {
	Message(context.Context, MessageRequest) (MessageResult, error)
	Interrupt(context.Context, InterruptRequest) error
	Nudge(context.Context, NudgeRequest) (NudgeResult, error)
}

// HistoryHandle exposes normalized transcript history reads.
type HistoryHandle interface {
	History(context.Context, HistoryRequest) (*HistorySnapshot, error)
}

// TranscriptHandle exposes provider transcript reads and agent transcript access.
type TranscriptHandle interface {
	HistoryHandle
	Transcript(context.Context, TranscriptRequest) (*TranscriptResult, error)
	TranscriptPath(context.Context) (string, error)
	TranscriptRecords(context.Context) ([]json.RawMessage, error)
	AgentMappings(context.Context) ([]AgentMapping, error)
	AgentTranscript(context.Context, string) (*AgentTranscriptResult, error)
}

// InteractionHandle exposes worker blocking-interaction queries and responses.
type InteractionHandle interface {
	Pending(context.Context) (*PendingInteraction, error)
	PendingStatus(context.Context) (*PendingInteraction, bool, error)
	Respond(context.Context, InteractionResponse) error
}

// PeekHandle exposes best-effort live output peeking.
type PeekHandle interface {
	Peek(context.Context, int) (string, error)
}

// LiveObservationHandle exposes runtime presence observations for a worker target.
type LiveObservationHandle interface {
	LiveObservation(context.Context) (LiveObservation, error)
}

// Handle is the canonical in-memory worker API.
type Handle interface {
	LifecycleHandle
	MessagingHandle
	TranscriptHandle
	InteractionHandle
	PeekHandle
	LiveObservationHandle
}

// Phase captures the worker-level lifecycle state surfaced by [Handle.State].
type Phase string

const (
	// PhaseUnknown reports that the worker lifecycle phase is not yet known.
	PhaseUnknown Phase = "unknown"
	// PhaseStarting reports that the worker is starting up.
	PhaseStarting Phase = "starting"
	// PhaseReady reports that the worker is idle and ready for input.
	PhaseReady Phase = "ready"
	// PhaseBusy reports that the worker is actively processing work.
	PhaseBusy Phase = "busy"
	// PhaseBlocked reports that the worker is waiting on an interaction.
	PhaseBlocked Phase = "blocked"
	// PhaseStopping reports that shutdown is in progress.
	PhaseStopping Phase = "stopping"
	// PhaseStopped reports that the worker is not running.
	PhaseStopped Phase = "stopped"
	// PhaseFailed reports that the worker reached a terminal failure.
	PhaseFailed Phase = "failed"
)

// State is the worker-level lifecycle view.
type State struct {
	Phase       Phase               `json:"phase"`
	SessionID   string              `json:"session_id,omitempty"`
	SessionName string              `json:"session_name,omitempty"`
	Provider    string              `json:"provider,omitempty"`
	Detail      string              `json:"detail,omitempty"`
	Pending     *PendingInteraction `json:"pending,omitempty"`
}

// DeliveryIntent controls how a message should be delivered.
type DeliveryIntent string

const (
	// DeliveryIntentDefault submits a normal follow-up turn.
	DeliveryIntentDefault DeliveryIntent = "default"
	// DeliveryIntentFollowUp explicitly marks the turn as a follow-up.
	DeliveryIntentFollowUp DeliveryIntent = "follow_up"
	// DeliveryIntentInterruptNow replaces current work immediately if possible.
	DeliveryIntentInterruptNow DeliveryIntent = "interrupt_now"
)

// MessageRequest submits a user turn to the worker.
type MessageRequest struct {
	Text     string         `json:"text"`
	Delivery DeliveryIntent `json:"delivery,omitempty"`
}

// MessageResult reports whether a worker turn was queued or delivered now.
type MessageResult struct {
	Queued bool `json:"queued"`
}

// CreateMode controls how a worker session should be materialized.
type CreateMode string

const (
	// CreateModeDeferred creates the session without starting live runtime work.
	CreateModeDeferred CreateMode = "deferred"
	// CreateModeStarted creates the session and starts the live runtime.
	CreateModeStarted CreateMode = "started"
)

// InterruptRequest is reserved for future interrupt controls.
type InterruptRequest struct{}

// NudgeDelivery controls how a nudge should be delivered.
type NudgeDelivery string

const (
	// NudgeDeliveryDefault uses the provider's default nudge path.
	NudgeDeliveryDefault NudgeDelivery = "default"
	// NudgeDeliveryImmediate delivers the nudge as soon as possible.
	NudgeDeliveryImmediate NudgeDelivery = "immediate"
	// NudgeDeliveryWaitIdle waits for an idle boundary before nudging.
	NudgeDeliveryWaitIdle NudgeDelivery = "wait_idle"
)

// NudgeRequest delivers a best-effort wake or redirect message.
type NudgeRequest struct {
	// DeliveryID reserves staged-input retries for this caller. It is never model input.
	DeliveryID string          `json:"-"`
	Text       string          `json:"text"`
	Delivery   NudgeDelivery   `json:"delivery,omitempty"`
	Source     string          `json:"source,omitempty"`
	Wake       NudgeWakePolicy `json:"wake,omitempty"`
}

// NudgeResult reports whether the requested live delivery actually happened.
type NudgeResult struct {
	// Queued means durable delivery is owned by the session queue.
	Queued bool `json:"queued,omitempty"`
	// AtToolCall says of a queued message that the session's next tool hook
	// hands it over ([runtime.NudgeDelivery]).
	AtToolCall bool `json:"at_tool_call,omitempty"`
	Delivered  bool `json:"delivered"`
	// Undelivered names WHY a live delivery did not happen, for the callers
	// that downgrade to the queue and have to tell a human what they did.
	// Empty when Delivered is true, and empty for a downgrade this type does
	// not (yet) distinguish — a caller must treat it as a hint, never as a
	// second copy of Delivered.
	Undelivered NudgeUndeliveredReason `json:"undelivered,omitempty"`
	// Bytes and Submit carry the runtime's own evidence through unchanged
	// when it vouched for the delivery ([runtime.NudgeDelivery]); both are
	// zero when it did not. They exist for the one caller that has to
	// classify a delivery truthfully rather than as a bool — the inbound
	// delivery receipt — and are hints for everyone else.
	Bytes  int                 `json:"bytes,omitempty"`
	Submit runtime.NudgeSubmit `json:"submit,omitempty"`
	// AwaitsTurnEnd says that the payload waits in the input line for the running
	// turn to end ([runtime.NudgeDelivery]).
	AwaitsTurnEnd bool `json:"awaits_turn_end,omitempty"`
	// Held preserves the runtime's composer hold, including its first-seen age.
	Held *runtime.NudgeHeld `json:"held,omitempty"`
}

// nudgeResultFromDelivery projects a runtime's delivery evidence onto the
// handle's result without reinterpreting any of it.
func nudgeResultFromDelivery(d runtime.NudgeDelivery) NudgeResult {
	return NudgeResult{Queued: d.Queued, AtToolCall: d.AtToolCall, Delivered: d.Delivered, Bytes: d.Bytes, Submit: d.Submit, AwaitsTurnEnd: d.AwaitsTurnEnd, Held: d.Held}
}

// UnconfirmedSubmitError is the retry signal a caller without an evidence
// channel must apply before acking, committing, or reporting success on
// Delivered: non-nil ([runtime.ErrNudgeSubmitUnconfirmed]) when the runtime
// handed the payload to the session but never saw the agent take it. Before
// gp-2io that condition reached these callers as an error from Nudge; the
// evidence path now returns it as a result instead, so a consumer that acks
// on Delivered alone would ack a nudge that may be sitting drafted in the
// pane (ga-bwm). The one consumer that wants the evidence without the error
// — the inbound delivery receipt — classifies it as pending instead.
func (r NudgeResult) UnconfirmedSubmitError(target string) error {
	return r.delivery().UnconfirmedSubmitError(target)
}

// Landed reports whether the runtime's evidence says something reached the
// session's terminal — [runtime.NudgeDelivery.Landed], the one definition
// every ack site and the inbound receipt share. Callers deciding whether a
// nudge was live-delivered read this, not Delivered alone: a vouching
// runtime's positive byte count is proof whatever the flag says.
func (r NudgeResult) Landed() bool {
	return r.delivery().Landed()
}

func (r NudgeResult) delivery() runtime.NudgeDelivery {
	return runtime.NudgeDelivery{Queued: r.Queued, AtToolCall: r.AtToolCall, Delivered: r.Delivered, Bytes: r.Bytes, Submit: r.Submit, AwaitsTurnEnd: r.AwaitsTurnEnd, Held: r.Held}
}

// NudgeUndeliveredReason is the closed set of reasons a live nudge did not
// reach the session. It is a typed enum rather than free text because it is
// interpolated into operator-facing output.
type NudgeUndeliveredReason string

const (
	// NudgeUndeliveredProviderUnsupported means this provider/transport cannot
	// take a live wait-idle delivery at all, so the nudge can only be queued. It
	// is a property of the runtime, not of the session's current state.
	NudgeUndeliveredProviderUnsupported NudgeUndeliveredReason = "live_delivery_unsupported"
	// NudgeUndeliveredNoIdleBoundary means the provider CAN take live delivery
	// but the session never reached the idle boundary within the wait window.
	NudgeUndeliveredNoIdleBoundary NudgeUndeliveredReason = "no_idle_boundary"
	// NudgeUndeliveredSessionNotLive means the send path completed without
	// error but the runtime reported that nothing reached a terminal — the
	// canonical case being a session (or tmux server) that no longer exists,
	// which runtimes surface as a successful no-op rather than an error.
	NudgeUndeliveredSessionNotLive NudgeUndeliveredReason = "session_not_live"
	// NudgeUndeliveredPendingInteraction means the session is waiting on a
	// pending interaction such as a tool permission prompt. Typing into it
	// would answer the prompt, so the nudge waits until it is resolved.
	NudgeUndeliveredPendingInteraction NudgeUndeliveredReason = "pending_interaction"
)

// NudgeWakePolicy controls whether a nudge may wake a stopped session.
type NudgeWakePolicy string

const (
	// NudgeWakeIfNeeded allows the nudge to wake a stopped session first.
	NudgeWakeIfNeeded NudgeWakePolicy = "wake_if_needed"
	// NudgeWakeLiveOnly only delivers the nudge to already-live sessions.
	NudgeWakeLiveOnly NudgeWakePolicy = "live_only"
)

func normalizeNudgeWakePolicy(policy NudgeWakePolicy) NudgeWakePolicy {
	if policy == NudgeWakeLiveOnly {
		return policy
	}
	return NudgeWakeIfNeeded
}

// HistoryRequest scopes transcript loading for a worker.
type HistoryRequest struct {
	TailCompactions int    `json:"tail_compactions,omitempty"`
	LogicalID       string `json:"logical_conversation_id,omitempty"`
	BeforeEntryID   string `json:"before_entry_id,omitempty"`
	AfterEntryID    string `json:"after_entry_id,omitempty"`
}

// PendingInteraction is the worker-level view of a blocking interaction.
type PendingInteraction struct {
	RequestID string            `json:"request_id,omitempty"`
	Kind      string            `json:"kind,omitempty"`
	Prompt    string            `json:"prompt,omitempty"`
	Options   []string          `json:"options,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// InteractionResponse resolves a pending interaction.
type InteractionResponse struct {
	RequestID string            `json:"request_id,omitempty"`
	Action    string            `json:"action"`
	Text      string            `json:"text,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// SessionSpec describes the concrete session materialized by a session-backed
// worker handle.
type SessionSpec struct {
	ID           string
	Profile      Profile
	Template     string
	Title        string
	Alias        string
	ExplicitName string
	Command      string
	WorkDir      string
	Provider     string
	Transport    string
	Env          map[string]string
	Resume       sessionpkg.ProviderResume
	Hints        runtime.Config
	Metadata     map[string]string
}

// SessionHandleConfig configures a [SessionHandle].
type SessionHandleConfig struct {
	Manager     *sessionpkg.Manager
	SearchPaths []string
	Adapter     SessionLogAdapter
	Recorder    events.Recorder
	UsageSink   usage.Sink
	Session     SessionSpec
	// Pricing estimates per-invocation cost for telemetry. Nil falls back
	// to the registry built from shipped defaults.
	Pricing *pricing.Registry
}

// SessionHandle is the production worker handle backed by session.Manager.
type SessionHandle struct {
	mu             sync.Mutex
	manager        *sessionpkg.Manager
	adapter        SessionLogAdapter
	recorder       events.Recorder
	usageSink      usage.Sink
	searchPaths    []string
	session        SessionSpec
	sessionID      string
	history        *HistorySnapshot
	historyRaw     historyGeneration
	pricing        *pricing.Registry
	invTelemetryMu sync.Mutex
	// storedUsageCursor is the factory's cursor read past any cache of the
	// store. It is nil on a handle whose factory, if any, holds no store.
	storedUsageCursor func(id string, meta map[string]string) (cursor string, current bool, err error)
	// sidecarDoneID identifies the session whose sidecar is current or whose
	// provider only supports workdir discovery. Guarded by sidecarMu.
	sidecarMu     sync.Mutex
	sidecarDoneID string
	// sidecarRetrySchedule is nil in production, where the sidecar retry uses
	// time.AfterFunc. Tests supply a channel-backed scheduler to drive retries
	// deterministically.
	sidecarRetrySchedule  func(time.Duration, func())
	sidecarRetryID        string
	sidecarRetryAttempts  int
	sidecarRetryScheduled bool
	// resolveStartup delegates launch inputs to the manager's resolver under
	// the operation lock instead of reusing this handle's construction snapshot.
	resolveStartup     bool
	buildSessionLaunch SessionRuntimeResolver
	launchProvider     runtime.Provider
	controllerRunning  func() bool
}

var (
	_ Handle                = (*SessionHandle)(nil)
	_ LifecycleHandle       = (*SessionHandle)(nil)
	_ MessagingHandle       = (*SessionHandle)(nil)
	_ TranscriptHandle      = (*SessionHandle)(nil)
	_ HistoryHandle         = (*SessionHandle)(nil)
	_ InteractionHandle     = (*SessionHandle)(nil)
	_ PeekHandle            = (*SessionHandle)(nil)
	_ LiveObservationHandle = (*SessionHandle)(nil)
)

type historyGeneration struct {
	TranscriptStreamID string
	GenerationID       string
}

func cloneHistoryRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}
