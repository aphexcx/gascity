package extmsg

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gastownhall/gascity/internal/events"
)

// MetadataKeySourceSessionID was the reserved metadata key used to
// propagate the originating gc session id across the publish wire before
// PublishRequest gained a native SessionID field (gc-kvt). It is no
// longer written by gc; it is retained here only because some adapter
// binaries still fall back to it when PublishRequest.SessionID is empty
// (e.g. an old gc binary publishing through a newer adapter). New code
// must populate PublishRequest.SessionID directly.
const MetadataKeySourceSessionID = "source_session_id"

// OutboundStep identifies a stage in the HandleOutbound pipeline.
type OutboundStep string

const (
	// OutboundStepBindingResolve resolves the active conversation binding.
	OutboundStepBindingResolve OutboundStep = "binding-resolve"
	// OutboundStepSessionAuthorize authorizes the calling session against the binding.
	OutboundStepSessionAuthorize OutboundStep = "session-authorize"
	// OutboundStepGroupRoute resolves the group participant fallback route.
	OutboundStepGroupRoute OutboundStep = "group-route"
	// OutboundStepAdapterLookup resolves the registered transport adapter.
	OutboundStepAdapterLookup OutboundStep = "adapter-lookup"
	// OutboundStepAdapterPublish dispatches the outbound message to the adapter.
	OutboundStepAdapterPublish OutboundStep = "adapter-publish"
	// OutboundStepDeliveryRecord records delivery context after a successful publish.
	OutboundStepDeliveryRecord OutboundStep = "delivery-record"
	// OutboundStepTranscriptAppend appends the outbound transcript entry after publish.
	OutboundStepTranscriptAppend OutboundStep = "transcript-append"
)

// DefaultOutboundPrePublishTimeout bounds all stages before adapter.Publish
// (binding resolution, session authorization, group routing, and adapter
// lookup) so gc returns a named step error strictly before outbound API
// clients hit their 30s HTTP socket timeout.
const DefaultOutboundPrePublishTimeout = 20 * time.Second

// OutboundStepError wraps a failure from a specific stage of HandleOutbound.
type OutboundStepError struct {
	Step OutboundStep
	Err  error
}

// Error formats the step identifier alongside the underlying failure.
func (e *OutboundStepError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("step=%s: %v", e.Step, e.Err)
}

// Unwrap returns the underlying stage error so errors.Is and errors.As
// continue into sentinel, context, and store errors.
func (e *OutboundStepError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func wrapOutboundStep(step OutboundStep, err error) error {
	if err == nil {
		return nil
	}
	var existing *OutboundStepError
	if errors.As(err, &existing) && existing.Step == step {
		return existing
	}
	return &OutboundStepError{Step: step, Err: err}
}

// outboundSentinelError preserves historical outbound error strings while
// attaching a sentinel for errors.Is classification at the API boundary.
type outboundSentinelError struct {
	msg      string
	sentinel error
}

func (e *outboundSentinelError) Error() string { return e.msg }
func (e *outboundSentinelError) Unwrap() error { return e.sentinel }

// OutboundRequest specifies what to publish to an external conversation.
type OutboundRequest struct {
	SessionID        string
	Conversation     ConversationRef
	Text             string
	ReplyToMessageID string
	IdempotencyKey   string
	Metadata         map[string]string
}

// OutboundResult captures the outcome of a publish operation.
type OutboundResult struct {
	Receipt         PublishReceipt
	DeliveryContext *DeliveryContextRecord
	TranscriptEntry *ConversationTranscriptRecord
	// PostPublishErrors captures non-fatal delivery-record and
	// transcript-append failures wrapped as *OutboundStepError after
	// adapter.Publish already delivered the message. Omitted from wire JSON
	// so the public OutboundResult schema stays unchanged.
	PostPublishErrors []*OutboundStepError `json:"-"`
}

// OutboundDeps bundles the dependencies for outbound processing.
//
// ResolveSessionSelector resolves a session selector — a configured agent
// identity, session name, alias, or concrete session bead ID — to the
// concrete ID of a live session. The API layer supplies its session target
// resolution; extmsg stays free of session-layer imports. It is required
// only to publish on agent-bound conversations.
type OutboundDeps struct {
	Services               Services
	Registry               *AdapterRegistry
	EmitEvent              func(eventType, subject string, payload events.Payload)
	ResolveSessionSelector func(ctx context.Context, selector string) (string, error)
	// PrePublishTimeout bounds all stages before adapter.Publish. Zero uses
	// DefaultOutboundPrePublishTimeout (20s).
	PrePublishTimeout time.Duration
}

// runWithPrePublishDeadline executes a pre-publish stage under ctx and returns
// ctx.Err() as soon as the deadline expires even if the underlying service
// ignores context cancellation (e.g. a blocked mutex or context-blind store).
func runWithPrePublishDeadline[T any](ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	type outcome struct {
		val T
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		v, err := fn(ctx)
		done <- outcome{val: v, err: err}
	}()
	select {
	case res := <-done:
		return res.val, res.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func authorizeOutbound(
	prePublishCtx context.Context,
	deps OutboundDeps,
	req OutboundRequest,
	binding *SessionBindingRecord,
) (publishingSession string, bindingGeneration int64, agentBound bool, err error) {
	agentBound = binding != nil && binding.AgentName != ""
	switch {
	case agentBound:
		// Agent-bound conversations defer session identity to delivery
		// time: the publish is authorized when the caller's session is
		// the one the bound agent currently resolves to.
		if deps.ResolveSessionSelector == nil {
			return "", 0, true, wrapOutboundStep(OutboundStepSessionAuthorize, &outboundSentinelError{
				msg: fmt.Sprintf("conversation %s/%s is bound to agent %s but no session selector resolution is available",
					req.Conversation.Provider, req.Conversation.ConversationID, binding.AgentName),
				sentinel: ErrUnauthorized,
			})
		}
		agentSessionID, err := runWithPrePublishDeadline(prePublishCtx, func(stepCtx context.Context) (string, error) {
			return deps.ResolveSessionSelector(stepCtx, binding.AgentName)
		})
		if err != nil {
			return "", 0, true, wrapOutboundStep(OutboundStepSessionAuthorize, fmt.Errorf("resolving bound agent %q session: %w", binding.AgentName, err))
		}
		if req.SessionID != "" {
			callerSessionID, err := runWithPrePublishDeadline(prePublishCtx, func(stepCtx context.Context) (string, error) {
				return deps.ResolveSessionSelector(stepCtx, req.SessionID)
			})
			if err != nil {
				return "", 0, true, wrapOutboundStep(OutboundStepSessionAuthorize, fmt.Errorf("resolving publishing session %q: %w", req.SessionID, err))
			}
			if callerSessionID != agentSessionID {
				return "", 0, true, wrapOutboundStep(OutboundStepSessionAuthorize, &outboundSentinelError{
					msg: fmt.Sprintf("session %q does not own binding for conversation %s/%s (bound to agent %s, currently session %s)",
						req.SessionID, req.Conversation.Provider, req.Conversation.ConversationID, binding.AgentName, agentSessionID),
					sentinel: ErrBindingMismatch,
				})
			}
		}
		return agentSessionID, binding.BindingGeneration, true, nil
	case binding != nil:
		if req.SessionID != "" && binding.SessionID != req.SessionID {
			// Cross-wire: the caller is trying to post into a channel owned
			// by another session. Surface it as a structured warning before
			// rejecting, so the otherwise-silent misroute is observable
			// (RCA gc-5aie6). The error contract below is unchanged.
			if deps.EmitEvent != nil {
				deps.EmitEvent(events.ExtMsgOutboundChannelMismatch, req.SessionID, OutboundChannelMismatchPayload{
					Provider:       req.Conversation.Provider,
					ConversationID: req.Conversation.ConversationID,
					PostingSession: req.SessionID,
					OwnerSession:   binding.SessionID,
				})
			}
			return "", 0, false, wrapOutboundStep(OutboundStepSessionAuthorize, &outboundSentinelError{
				msg: fmt.Sprintf("session %q does not own binding for conversation %s/%s (bound to %s)",
					req.SessionID, req.Conversation.Provider, req.Conversation.ConversationID, binding.SessionID),
				sentinel: ErrBindingMismatch,
			})
		}
		return binding.SessionID, binding.BindingGeneration, false, nil
	case req.SessionID == "":
		// No binding and no caller session — preserve the historical error
		// string so external callers that pattern-match it stay green.
		return "", 0, false, wrapOutboundStep(OutboundStepBindingResolve, &outboundSentinelError{
			msg: fmt.Sprintf("no active binding for conversation %s/%s",
				req.Conversation.Provider, req.Conversation.ConversationID),
			sentinel: ErrBindingNotFound,
		})
	default:
		decision, err := runWithPrePublishDeadline(prePublishCtx, func(stepCtx context.Context) (*GroupOutboundDecision, error) {
			return deps.Services.Groups.ResolveOutbound(stepCtx, req.Conversation, req.SessionID)
		})
		if err != nil {
			return "", 0, false, wrapOutboundStep(OutboundStepGroupRoute, fmt.Errorf("resolving group route: %w", err))
		}
		if decision == nil || decision.Match != GroupRouteParticipantMatch {
			return "", 0, false, wrapOutboundStep(OutboundStepGroupRoute, &outboundSentinelError{
				msg: fmt.Sprintf("no active binding for conversation %s/%s",
					req.Conversation.Provider, req.Conversation.ConversationID),
				sentinel: ErrBindingNotFound,
			})
		}
		return req.SessionID, 0, false, nil
	}
}

// HandleOutbound publishes a message from a session to an external conversation.
//
// Pipeline:
//  1. Resolve active binding for the conversation (binding-resolve).
//  2. If a binding exists, verify the caller session owns it (session-authorize).
//     If no binding exists but the caller passed a SessionID, fall back to group
//     routing (group-route): the publish is authorized when the SessionID is a
//     participant of the group bound to the conversation (mirrors the inbound
//     group fallback).
//  3. Look up adapter by conversation ref (adapter-lookup).
//  4. Call adapter.Publish (adapter-publish).
//  5. Record delivery context (delivery-record, non-fatal after publish).
//  6. Append outbound entry to transcript (transcript-append, non-fatal after publish).
//  7. Emit event for the caller to fan out peer notifications.
//
// Steps 1-3 share one pre-publish deadline (DefaultOutboundPrePublishTimeout,
// 20s) strictly shorter than the pack client's 30s HTTP timeout so gc returns
// a typed OutboundStepError before the caller's socket times out.
//
// On the group-fallback path the publishing session is req.SessionID and
// BindingGeneration is zero — the group authorization model has no
// monotonic generation concept. Downstream consumers in the producer path
// do not compare generations against zero today.
func HandleOutbound(ctx context.Context, deps OutboundDeps, caller Caller, req OutboundRequest) (*OutboundResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deps.Registry == nil {
		return nil, wrapOutboundStep(OutboundStepAdapterLookup, errors.New("adapter registry is nil"))
	}

	prePublishTimeout := deps.PrePublishTimeout
	if prePublishTimeout <= 0 {
		prePublishTimeout = DefaultOutboundPrePublishTimeout
	}
	prePublishCtx, cancelPrePublish := context.WithTimeout(ctx, prePublishTimeout)
	defer cancelPrePublish()

	// Step 1: Resolve binding.
	binding, err := runWithPrePublishDeadline(prePublishCtx, func(stepCtx context.Context) (*SessionBindingRecord, error) {
		return deps.Services.Bindings.ResolveByConversation(stepCtx, req.Conversation)
	})
	if err != nil {
		return nil, wrapOutboundStep(OutboundStepBindingResolve, fmt.Errorf("resolving binding: %w", err))
	}

	// Step 2: Authorize the publish (or fall back to group routing).
	//
	// publishingSession is the session we credit for the publish (delivery
	// context owner + event subject). On the binding path this is the
	// binding's session; on the group fallback path it is the caller's
	// session. bindingGeneration is non-zero only on the binding path.
	publishingSession, bindingGeneration, agentBound, err := authorizeOutbound(prePublishCtx, deps, req, binding)
	if err != nil {
		return nil, err
	}

	// Step 3: Look up adapter.
	if err := prePublishCtx.Err(); err != nil {
		return nil, wrapOutboundStep(OutboundStepAdapterLookup, err)
	}
	adapter := deps.Registry.LookupByConversation(req.Conversation)
	if adapter == nil {
		return nil, wrapOutboundStep(OutboundStepAdapterLookup, fmt.Errorf("no adapter for %s/%s", req.Conversation.Provider, req.Conversation.AccountID))
	}

	// End the pre-publish deadline before invoking adapter.Publish so an
	// already-authorized outbound publish is governed by the caller's context
	// rather than whatever time remained from pre-publish work.
	cancelPrePublish()

	// Step 4: Publish. SessionID is propagated to the adapter as a
	// first-class field on PublishRequest (gc-kvt); adapters that need
	// per-session behavior (e.g. Slack identity overrides) read it
	// directly. The caller-supplied metadata flows through unchanged.
	//
	// Field-by-field assignment is intentional even though the structs
	// currently share a shape — OutboundRequest is the API caller's input
	// surface and PublishRequest is the gc-to-adapter wire contract; any
	// future divergence (e.g. an internal-only OutboundRequest field)
	// must not silently leak onto the wire.
	receipt, err := adapter.Publish(ctx, PublishRequest{ //nolint:staticcheck // S1016: field-by-field copy is intentional, not a struct conversion — see comment above
		SessionID:        req.SessionID,
		Conversation:     req.Conversation,
		Text:             req.Text,
		ReplyToMessageID: req.ReplyToMessageID,
		IdempotencyKey:   req.IdempotencyKey,
		Metadata:         req.Metadata,
	})
	if err != nil {
		return nil, wrapOutboundStep(OutboundStepAdapterPublish, fmt.Errorf("adapter publish: %w", err))
	}

	result := &OutboundResult{Receipt: *receipt}

	// If the publish was not delivered, return the receipt without recording.
	if !receipt.Delivered {
		return result, nil
	}

	// Step 5: Record delivery context (session-binding path only).
	//
	// Delivery context tracks per-binding publish state and requires a
	// non-zero BindingGeneration tied to an active binding — neither
	// applies on the group fallback path. Recording is intentionally
	// skipped there; transcript append below still runs and remains the
	// authoritative outbound record for group flows. The agent-binding
	// path is skipped for the same reason: the delivery service
	// revalidates ownership against the binding's session ID, which an
	// agent binding does not pin, so the transcript is the authoritative
	// outbound record there too.
	now := time.Now()
	if binding != nil && !agentBound {
		dc := DeliveryContextRecord{
			SessionID:         publishingSession,
			Conversation:      req.Conversation,
			BindingGeneration: bindingGeneration,
			LastPublishedAt:   now,
			LastMessageID:     receipt.MessageID,
			SourceSessionID:   req.SessionID,
			Metadata:          req.Metadata,
		}
		if err := deps.Services.Delivery.Record(ctx, caller, dc); err != nil {
			// Delivery context recording is important but not fatal.
			// The message was already published.
			result.DeliveryContext = nil
			result.PostPublishErrors = append(result.PostPublishErrors, &OutboundStepError{
				Step: OutboundStepDeliveryRecord,
				Err:  fmt.Errorf("recording delivery context: %w", err),
			})
		} else {
			result.DeliveryContext = &dc
		}
	}

	// Step 6: Append outbound transcript entry. The row carries the reply-to
	// handed to the adapter, so a reader of the store can tie the reply to
	// the line it answers.
	entry, _, err := deps.Services.Transcript.Append(ctx, AppendTranscriptInput{
		Caller:            caller,
		Conversation:      req.Conversation,
		Kind:              TranscriptMessageOutbound,
		Provenance:        TranscriptProvenanceLive,
		ProviderMessageID: receipt.MessageID,
		Text:              req.Text,
		ReplyToMessageID:  req.ReplyToMessageID,
		SourceSessionID:   req.SessionID,
		CreatedAt:         now,
		Metadata:          req.Metadata,
	})
	// Transcript append is non-fatal (whether hydration-pending or otherwise);
	// the message was already published. If it failed, the entry was not written.
	if err == nil {
		result.TranscriptEntry = &entry
	} else {
		result.PostPublishErrors = append(result.PostPublishErrors, &OutboundStepError{
			Step: OutboundStepTranscriptAppend,
			Err:  fmt.Errorf("appending outbound transcript: %w", err),
		})
	}

	// Step 7: Emit event.
	// Wake and peer fanout are handled by the caller. The event subject is
	// the publishing session — identical to binding.SessionID on the
	// binding path (Step 2 enforces equality with req.SessionID), and the
	// caller's session on the group fallback path.
	if deps.EmitEvent != nil {
		deps.EmitEvent(events.ExtMsgOutbound, publishingSession, OutboundEventPayload{
			Provider:       req.Conversation.Provider,
			ConversationID: req.Conversation.ConversationID,
			Session:        req.SessionID,
			MessageID:      receipt.MessageID,
		})
	}

	return result, nil
}
