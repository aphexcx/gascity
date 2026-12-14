package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/api/apierr"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
)

// --- Huma helpers for extmsg ---

// humaExtmsgServices returns the extmsg services from state, returning an error
// if unavailable.
func (s *Server) humaExtmsgServices() (*extmsg.Services, error) {
	svc := s.state.ExtMsgServices()
	if svc == nil {
		return nil, apierr.ServiceUnavailable.Msg("external messaging not enabled")
	}
	return svc, nil
}

// humaExtmsgAdapterRegistry returns the adapter registry from state, returning
// an error if unavailable.
func (s *Server) humaExtmsgAdapterRegistry() (*extmsg.AdapterRegistry, error) {
	reg := s.state.AdapterRegistry()
	if reg == nil {
		return nil, apierr.ServiceUnavailable.Msg("adapter registry not available")
	}
	return reg, nil
}

// --- Inbound ---

// humaHandleExtMsgInboundReceipt is the Huma-typed handler for
// GET /v0/city/{cityName}/extmsg/inbound/receipts/{receipt_id}.
//
// It answers the question an adapter is left with after an inbound response
// said "pending": did gc's background send ever land? The state set is closed
// (pending | concluded | unknown) and every state is a 200 — "unknown" is a
// definite statement ("nobody in this process is still trying") that the
// caller acts on, and must not share a status code with "no such route",
// which the caller has to fail open on. See extmsg.InboundReceiptStatus.
//
// It is a SupervisorMux method, registered without bindCity, on purpose:
// the store is process-wide and the fan-out goroutine it describes belongs
// to the process, while the city Server bindCity resolves is replaced (and
// briefly absent) whenever the city's State changes. Answering 404 in that
// window would read to the adapter as "no such endpoint" — the fail-open
// arm — for a send that is still running here (codex r3 P2).
//
// The lookup is scoped to the city in the path without resolving it: a
// receipt issued for another city answers unknown (codex r4 P2).
func (sm *SupervisorMux) humaHandleExtMsgInboundReceipt(_ context.Context, input *ExtMsgInboundReceiptInput) (*ExtMsgInboundReceiptOutput, error) {
	return &ExtMsgInboundReceiptOutput{
		Body: sm.inboundReceiptStore().Lookup(strings.TrimSpace(input.GetCityName()), strings.TrimSpace(input.ReceiptID)),
	}, nil
}

// inboundReceiptStore returns the process-wide inbound receipt store, or
// the one a test injected.
func (sm *SupervisorMux) inboundReceiptStore() *extmsg.InboundReceiptStore {
	if sm.inboundReceipts != nil {
		return sm.inboundReceipts
	}
	return extmsg.DefaultInboundReceipts()
}

// humaHandleExtMsgInbound is the Huma-typed handler for POST /v0/extmsg/inbound.
func (s *Server) humaHandleExtMsgInbound(ctx context.Context, input *ExtMsgInboundInput) (*ExtMsgInboundOutput, error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}
	reg, err := s.humaExtmsgAdapterRegistry()
	if err != nil {
		return nil, err
	}

	deps := extmsg.InboundDeps{
		Services:                    *svc,
		Registry:                    reg,
		EmitEvent:                   s.extmsgEmitEvent(),
		DefaultAgentForConversation: s.extmsgDefaultAgentForConversation(),
		LogDefaultRouteYield: func(ref extmsg.ConversationRef, binding extmsg.SessionBindingRecord) {
			log.Printf("extmsg: default route yielded for %s/%s/%s (scope=%q) to binding %s (agent=%q session=%q caller=%s/%q)",
				ref.Provider, ref.AccountID, ref.ConversationID, ref.ScopeID, binding.ID,
				binding.AgentName, binding.SessionID, binding.Caller.Kind, binding.Caller.ID)
		},
	}

	// Pre-normalized path.
	if input.Body.Message != nil {
		result, handleErr := extmsg.HandleInboundNormalized(ctx, deps, *input.Body.Message)
		if handleErr != nil {
			log.Printf("extmsg: normalized inbound routing failed: %v", handleErr)
			// HandleInboundNormalized fails in one of two classes. Permanent
			// rejections (a malformed/unroutable conversation, or an invariant
			// violation such as duplicate active bindings) are a 4xx the adapter
			// should drop: retrying re-resolves the same corrupt state and fails
			// identically, so reporting 5xx would pin the adapter's ordered poll
			// offset behind one poison message and wedge the whole account stream.
			// Transient binding/route/transcript store faults are retryable, so a
			// 5xx the adapter should hold and redeliver. Out-of-process adapters
			// treat 4xx as a permanent drop and 5xx as retryable, so a transient
			// fault must never surface as a permanent 4xx and a permanent fault
			// must never surface as a retryable 5xx. This is a subset of the bind
			// handler's split below: no ErrBindingConflict (409) arm, because the
			// inbound path resolves existing bindings rather than creating them.
			switch {
			// Permanent conditions the normalized path can surface: an
			// unroutable/malformed conversation (ErrInvalidConversation), and an
			// invariant violation (ErrInvariantViolation) from binding, group-route,
			// or transcript resolution — corrupt state that retrying cannot repair,
			// so it is dropped rather than allowed to wedge the stream. The
			// ErrInvalidInput arm is the bind switch's input-validation arm carried
			// over for symmetry; the normalized path hard-codes Kind/Provenance so
			// it has no live ErrInvalidInput source today.
			case errors.Is(handleErr, extmsg.ErrInvalidInput),
				errors.Is(handleErr, extmsg.ErrInvalidConversation),
				errors.Is(handleErr, extmsg.ErrInvariantViolation):
				return nil, apierr.InvalidRequest.Msg(handleErr.Error())
			default:
				return nil, apierr.Internal.Msg(handleErr.Error())
			}
		}
		if result != nil && result.TargetSessionID == "" && result.TargetAgentName == "" {
			msg := input.Body.Message
			log.Printf("extmsg: inbound %s/%s from %q dropped: no binding, no group route, no default route (explicit_target=%q)",
				msg.Conversation.Provider, msg.Conversation.ConversationID, msg.Actor.DisplayName, msg.ExplicitTarget)
		}
		message := *input.Body.Message
		// Synchronous: the response carries a delivery receipt describing what
		// actually reached agent terminals, so a caller holding a dedup claim
		// can gate on it. See extmsgNotifyInboundWithReceipt for the budget and
		// for why an over-budget fan-out reports pending instead of being
		// canceled.
		//
		// The fan-out is CLAIMED per message before it runs: a message the
		// receipt store already accounts for (a fan-out still running, or one
		// that delivered) is answered from that evidence and skips the
		// fan-out; a first delivery, or a redelivery of a message whose
		// fan-out failed or was partial — exactly what the adapter is
		// retrying — claims and runs. The transcript row (result.Duplicate)
		// is not the evidence: it is written before the fan-out starts, and
		// claim and lookup are one atomic store operation so two requests
		// carrying the same message cannot both fan out. See
		// extmsgClaimInboundFanout (hq-703om).
		receiptID, delivery, held := s.extmsgClaimInboundFanout(result, message)
		if !held {
			delivery = s.extmsgNotifyInboundWithReceipt(ctx, message, receiptID)
		}
		out := &ExtMsgInboundOutput{}
		if result != nil {
			out.Body = *result
		}
		out.Body.Delivery = &delivery
		return out, nil
	}

	// Raw payload path. Provider and AccountID are only required when
	// Message is nil (the branch above handles the normalized case), so
	// the check stays here rather than in the schema — the schema can't
	// express conditional-on-sibling requiredness cleanly.
	if input.Body.Provider == "" || input.Body.AccountID == "" {
		return nil, apierr.InvalidRequest.Msg("provider and account_id are required for raw payloads")
	}

	key := extmsg.AdapterKey{Provider: input.Body.Provider, AccountID: input.Body.AccountID}
	result, err := extmsg.HandleInbound(ctx, deps, key, extmsg.InboundPayload{
		Body:       input.Body.Payload,
		ReceivedAt: time.Now(),
	})
	if err != nil {
		log.Printf("extmsg: inbound routing failed for %s/%s: %v", key.Provider, key.AccountID, err)
		// Unlike the normalized branch above, this raw path maps every failure to
		// a single 422 and does not split transient store faults (5xx) from
		// permanent rejections (4xx). That split is intentionally deferred: the
		// only registered adapter type, HTTPAdapter, rejects raw verification with
		// ErrAdapterUnsupported before any binding/transcript step
		// (internal/extmsg/http_adapter.go), so this branch cannot currently reach
		// a transient storage fault and there is no live data-loss window. A
		// future adapter that actually verifies raw payloads must apply the same
		// errors.Is split used above (4xx for the deterministic adapter/input
		// rejections, 5xx for transient store faults).
		return nil, apierr.ValidationFailed.Msg(err.Error())
	}
	out := &ExtMsgInboundOutput{}
	if result != nil {
		out.Body = *result
	}
	return out, nil
}

// --- Outbound ---

// extmsgOutboundTransientStoreNeedles mirrors the native Dolt and controller
// transient storage error signatures so outbound calls surface store outages
// as 503 instead of permanent 422 validation errors.
var extmsgOutboundTransientStoreNeedles = []string{
	"invalid connection",
	"bad connection",
	"connection reset",
	"broken pipe",
	"dial tcp",
	"unexpected eof",
	"use of closed network connection",
	"connection refused",
	"server has gone away",
	"too many connections",
	"database is locked",
	"database table is locked",
	"sqlite_busy",
	"deadlock found",
	"lock wait timeout",
	"dolt circuit breaker is open",
	"server appears down",
	"dolt server unreachable",
	"native dolt reconnect",
	"native dolt read retry budget exhausted",
}

func isExtMsgOutboundPermanentError(step string, err error) bool {
	if errors.Is(err, extmsg.ErrInvalidInput) ||
		errors.Is(err, extmsg.ErrInvalidConversation) ||
		errors.Is(err, extmsg.ErrUnauthorized) ||
		errors.Is(err, extmsg.ErrBindingNotFound) ||
		errors.Is(err, extmsg.ErrBindingMismatch) ||
		errors.Is(err, extmsg.ErrInvariantViolation) {
		return true
	}
	return step == string(extmsg.OutboundStepAdapterLookup) &&
		!errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, context.Canceled)
}

func isExtMsgOutboundTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || beads.IsTimeoutError(err) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "i/o timeout")
}

func isExtMsgOutboundTransientStoreError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, beads.ErrCacheUnavailable) ||
		errors.Is(err, beads.ErrStoreClosed) ||
		beads.IsPartialResult(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range extmsgOutboundTransientStoreNeedles {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func classifyExtMsgOutboundError(err error) (string, *apierr.ErrorModel) {
	step := "unknown"
	detail := err.Error()
	var stepErr *extmsg.OutboundStepError
	if errors.As(err, &stepErr) && stepErr.Step != "" {
		step = string(stepErr.Step)
		if !strings.Contains(detail, "step="+step) {
			detail = fmt.Sprintf("step=%s: %s", step, detail)
		}
	} else {
		detail = fmt.Sprintf("step=%s: %s", step, detail)
	}

	switch {
	case isExtMsgOutboundPermanentError(step, err):
		return step, apierr.ValidationFailed.Msg(detail)
	case isExtMsgOutboundTimeoutError(err):
		return step, apierr.GatewayTimeout.Msg(detail)
	case isExtMsgOutboundTransientStoreError(err):
		if step == string(extmsg.OutboundStepAdapterPublish) {
			return step, apierr.ServiceUnavailable.Msg(detail)
		}
		return step, apierr.StoreUnavailable.Msg(detail)
	case errors.Is(err, context.Canceled):
		return step, apierr.ServiceUnavailable.Msg(detail)
	default:
		return step, apierr.ValidationFailed.Msg(detail)
	}
}

// humaHandleExtMsgOutbound is the Huma-typed handler for POST /v0/extmsg/outbound.
func (s *Server) humaHandleExtMsgOutbound(ctx context.Context, input *ExtMsgOutboundInput) (*ExtMsgOutboundOutput, error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}
	reg, err := s.humaExtmsgAdapterRegistry()
	if err != nil {
		return nil, err
	}

	started := time.Now()
	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "api"}
	deps := extmsg.OutboundDeps{
		Services:               *svc,
		Registry:               reg,
		EmitEvent:              s.extmsgEmitEvent(),
		ResolveSessionSelector: s.extmsgResolveSessionSelector(),
		PrePublishTimeout:      s.extmsgOutboundPrePublishTimeout,
	}

	result, err := extmsg.HandleOutbound(ctx, deps, caller, extmsg.OutboundRequest{
		SessionID:        input.Body.SessionID,
		Conversation:     input.Body.Conversation,
		Text:             input.Body.Text,
		ReplyToMessageID: input.Body.ReplyToMessageID,
		IdempotencyKey:   input.Body.IdempotencyKey,
	})
	if err != nil {
		elapsed := time.Since(started)
		step, apiErr := classifyExtMsgOutboundError(err)
		log.Printf("extmsg: outbound failed step=%s status=%d elapsed=%s conversation=%s/%s: %v",
			step, apiErr.Status, elapsed.Round(time.Millisecond),
			input.Body.Conversation.Provider, input.Body.Conversation.ConversationID, err)
		return nil, apiErr
	}
	if result != nil && len(result.PostPublishErrors) > 0 {
		elapsed := time.Since(started)
		for _, stepErr := range result.PostPublishErrors {
			log.Printf("extmsg: outbound post-publish warning step=%s elapsed=%s conversation=%s/%s: %v",
				stepErr.Step, elapsed.Round(time.Millisecond),
				input.Body.Conversation.Provider, input.Body.Conversation.ConversationID, stepErr)
		}
	}
	if result != nil && result.Receipt.Delivered {
		notifyConversation := input.Body.Conversation
		if result.Receipt.Conversation != (extmsg.ConversationRef{}) {
			notifyConversation = result.Receipt.Conversation
		}
		sourceDisplay := s.extmsgSessionHandleForSelector(input.Body.SessionID)
		broadcast := extmsgNotifyBroadcast{
			Conversation:      notifyConversation,
			ActorDisplay:      sourceDisplay,
			ActorKind:         "agent",
			Text:              input.Body.Text,
			ExcludeSelector:   input.Body.SessionID,
			ProviderMessageID: result.Receipt.MessageID,
			ReplyToMessageID:  input.Body.ReplyToMessageID,
		}
		s.runBackground(func(ctx context.Context) {
			// Fire-and-forget by design: the outbound fan-out reports nothing
			// back to the caller; the inbound path with a receipt is
			// extmsgNotifyInboundWithReceipt.
			_, _ = s.extmsgNotifyMembers(ctx, broadcast)
		})
	}
	out := &ExtMsgOutboundOutput{}
	if result != nil {
		out.Body = *result
	}
	return out, nil
}

// --- Bindings ---

// humaHandleExtMsgBindingList is the Huma-typed handler for GET /v0/extmsg/bindings.
func (s *Server) humaHandleExtMsgBindingList(ctx context.Context, input *ExtMsgBindingListInput) (*ListOutput[extmsg.SessionBindingRecord], error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}

	conversation := extmsg.ConversationRef{
		ScopeID: input.ScopeID, Provider: input.Provider, AccountID: input.AccountID,
		Kind: extmsg.ConversationKind(input.Kind), ConversationID: input.ConversationID, ParentConversationID: input.ParentConversationID,
	}
	hasConversation := conversation != (extmsg.ConversationRef{})
	if (strings.TrimSpace(input.SessionID) != "") == hasConversation {
		return nil, apierr.InvalidRequest.Msg("use session_id or conversation query fields, exclusively")
	}
	var bindings []extmsg.SessionBindingRecord
	if hasConversation {
		bindings, err = svc.Bindings.ListByConversation(ctx, conversation)
	} else {
		bindings, err = svc.Bindings.ListBySession(ctx, input.SessionID)
	}
	if err != nil {
		if errors.Is(err, extmsg.ErrInvalidConversation) {
			return nil, apierr.InvalidRequest.Msg(err.Error())
		}
		return nil, apierr.Internal.Msg(err.Error())
	}
	if bindings == nil {
		bindings = []extmsg.SessionBindingRecord{}
	}
	return &ListOutput[extmsg.SessionBindingRecord]{
		Index: s.latestIndex(),
		Body:  ListBody[extmsg.SessionBindingRecord]{Items: bindings, Total: len(bindings)},
	}, nil
}

// humaHandleExtMsgBind is the Huma-typed handler for POST /v0/extmsg/bind.
func (s *Server) humaHandleExtMsgBind(ctx context.Context, input *ExtMsgBindInput) (*ExtMsgBindOutput, error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}

	// Exactly one of session_id and agent_name — conditional requiredness
	// the schema can't express, enforced here (see ExtMsgInboundInput).
	sessionID := strings.TrimSpace(input.Body.SessionID)
	agentName := strings.TrimSpace(input.Body.AgentName)
	switch {
	case sessionID == "" && agentName == "":
		return nil, apierr.InvalidRequest.Msg("session_id or agent_name is required")
	case sessionID != "" && agentName != "":
		return nil, apierr.InvalidRequest.Msg("session_id and agent_name are mutually exclusive")
	}
	if agentName != "" {
		// Agent bindings are resolved at delivery time, so the name must
		// map to a configured named-session identity — the only identity
		// the delivery layer can cold-wake a session for. Persist the
		// configured identity so the binding stays unambiguous even when
		// a later config change makes the bare name ambiguous.
		spec, ok, err := s.findNamedSessionSpecForTarget(s.state.SessionsBeadStore().Store, agentName)
		if err != nil {
			return nil, apierr.InvalidRequest.Msg(fmt.Sprintf("resolving agent %q: %s", agentName, err))
		}
		if !ok {
			return nil, apierr.InvalidRequest.Msg(fmt.Sprintf("agent %q does not resolve to a configured named session; agent bindings require a named-session-backed agent", agentName))
		}
		agentName = spec.Identity
	}

	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "api"}
	binding, err := svc.Bindings.Bind(ctx, caller, extmsg.BindInput{
		Conversation: input.Body.Conversation,
		SessionID:    sessionID,
		AgentName:    agentName,
		Replace:      input.Body.Replace,
		Metadata:     input.Body.Metadata,
		Now:          time.Now(),
	})
	if err != nil {
		switch {
		case errors.Is(err, extmsg.ErrBindingConflict):
			return nil, apierr.ConflictWrongState.Msg(err.Error())
		case errors.Is(err, extmsg.ErrInvalidInput) || errors.Is(err, extmsg.ErrInvalidConversation):
			return nil, apierr.InvalidRequest.Msg(err.Error())
		default:
			log.Printf("extmsg: bind failed: %v", err)
			return nil, apierr.Internal.Msg(err.Error())
		}
	}

	subject := sessionID
	if subject == "" {
		subject = agentName
	}
	// A handoff (Replace=true) ends the displaced binding and creates the
	// replacement atomically, but emits only ExtMsgBound — not a paired
	// ExtMsgUnbound for the displaced binding. ExtMsgBound with an incremented
	// binding generation is the canonical handoff lifecycle signal; the bound
	// payload identifies the new target, and the displaced binding's end is
	// implied by the conversation now resolving to that new binding (whose
	// generation is greater than 1). Consumers tracking binding lifecycle should
	// reconcile against the active binding rather than wait for an ExtMsgUnbound
	// that handoff intentionally does not emit.
	s.extmsgEmitEvent()(events.ExtMsgBound, subject, extmsg.BoundEventPayload{
		Provider:       input.Body.Conversation.Provider,
		ConversationID: input.Body.Conversation.ConversationID,
		SessionID:      sessionID,
		AgentName:      agentName,
	})
	out := &ExtMsgBindOutput{}
	out.Body = binding
	return out, nil
}

// humaHandleExtMsgUnbind is the Huma-typed handler for POST /v0/extmsg/unbind.
func (s *Server) humaHandleExtMsgUnbind(ctx context.Context, input *ExtMsgUnbindInput) (*ExtMsgUnbindOutput, error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}

	sessionID := strings.TrimSpace(input.Body.SessionID)
	agentName := strings.TrimSpace(input.Body.AgentName)
	if input.Body.Conversation == nil && sessionID == "" && agentName == "" && input.Body.BindingID == "" && input.Body.ExpectedAgentName == "" && input.Body.ExpectedCallerID == "" {
		return nil, apierr.InvalidRequest.Msg("conversation, session_id, or agent_name is required")
	}

	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "api"}
	unbound, err := svc.Bindings.Unbind(ctx, caller, extmsg.UnbindInput{
		Conversation:      input.Body.Conversation,
		SessionID:         sessionID,
		AgentName:         agentName,
		BindingID:         input.Body.BindingID,
		ExpectedAgentName: input.Body.ExpectedAgentName,
		ExpectedCallerID:  input.Body.ExpectedCallerID,
		Now:               time.Now(),
	})
	if err != nil {
		var conflict *extmsg.BindingPreconditionError
		if errors.As(err, &conflict) {
			return nil, &ExtMsgBindingConflict{ErrorModel: *apierr.ConflictConcurrentModify.Msg(err.Error()), ActiveBinding: conflict.ActiveBinding}
		}
		if errors.Is(err, extmsg.ErrBindingNotFound) {
			return nil, apierr.ExtmsgBindingNotFound.Msg(err.Error())
		}
		return nil, apierr.ValidationFailed.Msg(err.Error())
	}

	subject := sessionID
	if subject == "" {
		subject = agentName
	}
	s.extmsgEmitEvent()(events.ExtMsgUnbound, subject, extmsg.UnboundEventPayload{
		SessionID: sessionID,
		Count:     len(unbound),
	})
	out := &ExtMsgUnbindOutput{}
	out.Body = ExtMsgUnbindBody{Unbound: unbound}
	return out, nil
}

// --- Groups ---

// humaHandleExtMsgGroupLookup is the Huma-typed handler for GET /v0/extmsg/groups.
func (s *Server) humaHandleExtMsgGroupLookup(ctx context.Context, input *ExtMsgGroupLookupInput) (*ExtMsgGroupOutput, error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}

	ref := extmsg.ConversationRef{
		ScopeID:        input.ScopeID,
		Provider:       input.Provider,
		AccountID:      input.AccountID,
		ConversationID: input.ConversationID,
		Kind:           extmsg.ConversationKind(input.Kind),
	}

	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "api"}
	group, err := svc.Groups.FindByConversation(ctx, caller, ref)
	if err != nil {
		if errors.Is(err, extmsg.ErrGroupNotFound) {
			return nil, apierr.ExtmsgGroupNotFound.Msg("group not found for conversation")
		}
		return nil, apierr.Internal.Msg(err.Error())
	}
	out := &ExtMsgGroupOutput{}
	if group != nil {
		out.Body = *group
	}
	return out, nil
}

// humaHandleExtMsgGroupEnsure is the Huma-typed handler for POST /v0/extmsg/groups.
func (s *Server) humaHandleExtMsgGroupEnsure(ctx context.Context, input *ExtMsgGroupEnsureInput) (*ExtMsgGroupEnsureOutput, error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}

	mode := input.Body.Mode
	if mode == "" {
		mode = extmsg.GroupModeLauncher
	}

	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "api"}
	group, err := svc.Groups.EnsureGroup(ctx, caller, extmsg.EnsureGroupInput{
		RootConversation: input.Body.RootConversation,
		Mode:             mode,
		DefaultHandle:    input.Body.DefaultHandle,
		Metadata:         input.Body.Metadata,
	})
	if err != nil {
		return nil, apierr.ValidationFailed.Msg(err.Error())
	}

	s.extmsgEmitEvent()(events.ExtMsgGroupCreated, group.ID, extmsg.GroupCreatedEventPayload{
		Provider:       input.Body.RootConversation.Provider,
		ConversationID: input.Body.RootConversation.ConversationID,
		Mode:           string(mode),
	})
	out := &ExtMsgGroupEnsureOutput{}
	out.Body = group
	return out, nil
}

// --- Participants ---

// humaHandleExtMsgParticipantUpsert is the Huma-typed handler for POST /v0/extmsg/participants.
func (s *Server) humaHandleExtMsgParticipantUpsert(ctx context.Context, input *ExtMsgParticipantUpsertInput) (*ExtMsgParticipantOutput, error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}

	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "api"}
	participant, err := svc.Groups.UpsertParticipant(ctx, caller, extmsg.UpsertParticipantInput{
		GroupID:   input.Body.GroupID,
		Handle:    input.Body.Handle,
		SessionID: input.Body.SessionID,
		Public:    input.Body.Public,
		Metadata:  input.Body.Metadata,
	})
	if err != nil {
		return nil, apierr.ValidationFailed.Msg(err.Error())
	}
	out := &ExtMsgParticipantOutput{}
	out.Body = participant
	return out, nil
}

// humaHandleExtMsgParticipantRemove is the Huma-typed handler for DELETE /v0/extmsg/participants.
func (s *Server) humaHandleExtMsgParticipantRemove(ctx context.Context, input *ExtMsgParticipantRemoveInput) (*OKResponse, error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}

	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "api"}
	err = svc.Groups.RemoveParticipant(ctx, caller, extmsg.RemoveParticipantInput{
		GroupID: input.Body.GroupID,
		Handle:  input.Body.Handle,
	})
	if err != nil {
		return nil, apierr.ValidationFailed.Msg(err.Error())
	}
	out := &OKResponse{}
	out.Body.Status = "removed"
	return out, nil
}

// --- Transcript ---

// humaHandleExtMsgTranscriptList is the Huma-typed handler for GET /v0/extmsg/transcript.
func (s *Server) humaHandleExtMsgTranscriptList(ctx context.Context, input *ExtMsgTranscriptListInput) (*ListOutput[extmsg.ConversationTranscriptRecord], error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}

	ref := extmsg.ConversationRef{
		ScopeID:              input.ScopeID,
		Provider:             input.Provider,
		AccountID:            input.AccountID,
		ConversationID:       input.ConversationID,
		ParentConversationID: input.ParentConversationID,
		Kind:                 extmsg.ConversationKind(input.Kind),
	}

	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "api"}
	entries, err := svc.Transcript.List(ctx, extmsg.ListTranscriptInput{
		Caller:        caller,
		Conversation:  ref,
		AfterSequence: input.AfterSequence,
		Limit:         input.Limit,
		Order:         extmsg.TranscriptOrder(input.Order),
	})
	if err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	if entries == nil {
		entries = []extmsg.ConversationTranscriptRecord{}
	}
	return &ListOutput[extmsg.ConversationTranscriptRecord]{
		Index: s.latestIndex(),
		Body:  ListBody[extmsg.ConversationTranscriptRecord]{Items: entries, Total: len(entries)},
	}, nil
}

// humaHandleExtMsgTranscriptAck is the Huma-typed handler for POST /v0/extmsg/transcript/ack.
func (s *Server) humaHandleExtMsgTranscriptAck(ctx context.Context, input *ExtMsgTranscriptAckInput) (*OKResponse, error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}

	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "api"}
	err = svc.Transcript.Ack(ctx, extmsg.AckMembershipInput{
		Caller:       caller,
		Conversation: input.Body.Conversation,
		SessionID:    input.Body.SessionID,
		Sequence:     input.Body.Sequence,
	})
	if err != nil {
		return nil, apierr.ValidationFailed.Msg(err.Error())
	}
	out := &OKResponse{}
	out.Body.Status = "acked"
	return out, nil
}

// --- Adapters ---

// extmsgAdapterInfo is the response shape for each entry in GET /v0/extmsg/adapters.
type extmsgAdapterInfo struct {
	Provider  string `json:"provider" doc:"Adapter provider key."`
	AccountID string `json:"account_id" doc:"Adapter account ID."`
	Name      string `json:"name" doc:"Adapter display name."`
}

// humaHandleExtMsgAdapterList is the Huma-typed handler for GET /v0/extmsg/adapters.
func (s *Server) humaHandleExtMsgAdapterList(_ context.Context, _ *ExtMsgAdapterListInput) (*ListOutput[extmsgAdapterInfo], error) {
	reg, err := s.humaExtmsgAdapterRegistry()
	if err != nil {
		return nil, err
	}

	keys := reg.List()
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Provider != keys[j].Provider {
			return keys[i].Provider < keys[j].Provider
		}
		return keys[i].AccountID < keys[j].AccountID
	})
	items := make([]extmsgAdapterInfo, 0, len(keys))
	for _, k := range keys {
		a := reg.Lookup(k)
		name := ""
		if a != nil {
			name = a.Name()
		}
		items = append(items, extmsgAdapterInfo{
			Provider:  k.Provider,
			AccountID: k.AccountID,
			Name:      name,
		})
	}
	return &ListOutput[extmsgAdapterInfo]{
		Index: s.latestIndex(),
		Body:  ListBody[extmsgAdapterInfo]{Items: items, Total: len(items)},
	}, nil
}

// humaHandleExtMsgAdapterRegister is the Huma-typed handler for POST /v0/extmsg/adapters.
func (s *Server) humaHandleExtMsgAdapterRegister(_ context.Context, input *ExtMsgAdapterRegisterInput) (*ExtMsgAdapterRegisterOutput, error) {
	// Idempotency: register at most once per Idempotency-Key. Register itself
	// is an add-or-replace upsert; the win is suppressing a duplicate
	// ExtMsgAdapterAdded event on retry. The cached value is the resolved
	// adapter name — the other body fields are echoes of the input, which the
	// body hash pins to be identical on replay.
	name, err := withIdempotency(s.idem, "/v0/extmsg/adapters", input.IdempotencyKey, input.Body,
		func() (string, error) {
			reg, regErr := s.humaExtmsgAdapterRegistry()
			if regErr != nil {
				return "", regErr
			}

			resolved := input.Body.Name
			if resolved == "" {
				resolved = input.Body.Provider + "/" + input.Body.AccountID
			}

			adapter := extmsg.NewHTTPAdapter(resolved, input.Body.CallbackURL, input.Body.Capabilities).
				WithReplyInstructions(input.Body.ReplyInstructions).
				WithEnvelopeFormat(input.Body.EnvelopeFormat).
				WithLocalTransport(s.state.CityName(), s.selfTransport)
			key := extmsg.AdapterKey{Provider: input.Body.Provider, AccountID: input.Body.AccountID}
			reg.Register(key, adapter)

			s.extmsgEmitEvent()(events.ExtMsgAdapterAdded, resolved, extmsg.AdapterEventPayload{
				Provider:  input.Body.Provider,
				AccountID: input.Body.AccountID,
			})
			return resolved, nil
		})
	if err != nil {
		return nil, err
	}
	out := &ExtMsgAdapterRegisterOutput{}
	out.Body.Status = "registered"
	out.Body.Provider = input.Body.Provider
	out.Body.AccountID = input.Body.AccountID
	out.Body.Name = name
	return out, nil
}

// humaHandleExtMsgAdapterUnregister is the Huma-typed handler for DELETE /v0/extmsg/adapters.
func (s *Server) humaHandleExtMsgAdapterUnregister(_ context.Context, input *ExtMsgAdapterUnregisterInput) (*OKResponse, error) {
	reg, err := s.humaExtmsgAdapterRegistry()
	if err != nil {
		return nil, err
	}

	key := extmsg.AdapterKey{Provider: input.Body.Provider, AccountID: input.Body.AccountID}
	reg.Unregister(key)

	s.extmsgEmitEvent()(events.ExtMsgAdapterRemoved, input.Body.Provider+"/"+input.Body.AccountID, extmsg.AdapterEventPayload{
		Provider:  input.Body.Provider,
		AccountID: input.Body.AccountID,
	})
	out := &OKResponse{}
	out.Body.Status = "unregistered"
	return out, nil
}
