package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/api/apierr"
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
// Keep both lookups on the supervisor so replacing a city's Server does
// not turn a live receipt into a 404. Anonymous receipts are process-local.
func (sm *SupervisorMux) humaHandleExtMsgInboundReceipt(_ context.Context, input *ExtMsgInboundReceiptInput) (*ExtMsgInboundReceiptOutput, error) {
	return sm.readInboundReceipt(input.GetCityName(), "", strings.TrimSpace(input.ReceiptID))
}

func (sm *SupervisorMux) humaHandleExtMsgMessageReceipt(_ context.Context, input *ExtMsgMessageReceiptInput) (*ExtMsgInboundReceiptOutput, error) {
	ref := extmsg.ConversationRef{Provider: input.Provider, AccountID: input.AccountID, ScopeID: input.ScopeID, ConversationID: input.ConversationID, ParentConversationID: input.ParentConversationID, Kind: input.Kind}
	key := extmsg.InboundMessageKey(ref, input.ProviderMessageID)
	if key == "" {
		return nil, apierr.InvalidRequest.Msg("provider_message_id required")
	}
	return sm.readInboundReceipt(input.GetCityName(), key, "")
}

func (sm *SupervisorMux) readInboundReceipt(city, key, id string) (*ExtMsgInboundReceiptOutput, error) {
	city = strings.TrimSpace(city)
	store := sm.inboundReceiptStore()
	st := store.Lookup(city, id)
	if st.State == extmsg.InboundReceiptUnknown && sm.resolver != nil {
		var root string
		if state := sm.resolver.CityState(city); state != nil {
			root = state.CityPath()
		} else {
			for _, c := range sm.resolver.ListCities() {
				if c.Name == city {
					root = c.Path
					break
				}
			}
		}
		if root != "" {
			var err error
			st, err = store.ReadReceipt(root, city, key, id)
			if err != nil {
				log.Printf("extmsg: read inbound receipt: %v", err)
				return nil, apierr.Internal.Msg("cannot read inbound receipt")
			}
		}
	}
	return &ExtMsgInboundReceiptOutput{Body: st}, nil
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
		msg := *input.Body.Message
		if strings.TrimSpace(msg.ProviderMessageID) != "" {
			return s.admitInbound(ctx, deps, msg)
		}
		result, err := extmsg.HandleInboundNormalized(ctx, deps, msg)
		if err != nil {
			return nil, inboundRoutingError(err)
		}
		id := extmsg.NextInboundReceiptID()
		s.inboundReceiptStore().Begin(s.state.CityName(), id)
		delivery := s.extmsgNotifyInboundWithReceipt(ctx, msg, id)
		result.Delivery = &delivery
		return &ExtMsgInboundOutput{Body: *result}, nil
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

	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "api"}
	deps := extmsg.OutboundDeps{
		Services:               *svc,
		Registry:               reg,
		EmitEvent:              s.extmsgEmitEvent(),
		ResolveSessionSelector: s.extmsgResolveSessionSelector(),
	}

	result, err := extmsg.HandleOutbound(ctx, deps, caller, extmsg.OutboundRequest{
		SessionID:        input.Body.SessionID,
		Conversation:     input.Body.Conversation,
		Text:             input.Body.Text,
		ReplyToMessageID: input.Body.ReplyToMessageID,
		IdempotencyKey:   input.Body.IdempotencyKey,
	})
	if err != nil {
		if errors.Is(err, extmsg.ErrOutboundStore) {
			return nil, apierr.ServiceUnavailable.Msg(err.Error())
		}
		return nil, apierr.ValidationFailed.Msg(err.Error())
	}
	if result != nil && !result.Replayed && result.Receipt.Accepted() {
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

// humaHandleExtMsgOutboundReceipt reads an existing attempt without publishing.
func (s *Server) humaHandleExtMsgOutboundReceipt(_ context.Context, input *ExtMsgOutboundReceiptInput) (*ExtMsgOutboundReceiptOutput, error) {
	svc, err := s.humaExtmsgServices()
	if err != nil {
		return nil, err
	}
	receipt, err := svc.OutboundReceipt(input.SessionID, input.IdempotencyKey)
	if err != nil {
		return nil, apierr.Internal.Msg(err.Error())
	}
	out := &ExtMsgOutboundReceiptOutput{CacheControl: "no-store"}
	out.Body.IdempotencyKey = input.IdempotencyKey
	out.Body.Delivered = receipt.Delivered
	out.Body.MessageID = receipt.MessageID
	out.Body.FailureKind = receipt.FailureKind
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
