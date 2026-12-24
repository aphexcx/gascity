package api

// ExtMsg Huma input/output types. Mirror cmd/gc handlers in
// huma_handlers_extmsg.go. Split out of the original huma_types.go
// for navigability.

import (
	"github.com/gastownhall/gascity/internal/api/apierr"
	"github.com/gastownhall/gascity/internal/extmsg"
)

// --- ExtMsg types ---

// ExtMsgInboundInput is the Huma input for POST /v0/city/{cityName}/extmsg/inbound.
//
// Provider and AccountID are runtime-state-dependent: required only
// when Message is nil (the "raw payload" path). When Message is set,
// the payload is already normalized and provider/account aren't used.
// That dispatch lives in the handler, so the body fields stay
// optional here; the handler enforces the raw-path requirement.
type ExtMsgInboundInput struct {
	CityScope
	Body struct {
		Message   *extmsg.ExternalInboundMessage `json:"message,omitempty" doc:"Pre-normalized inbound message."`
		Provider  string                         `json:"provider,omitempty" doc:"Provider name for raw payloads (required when message is absent)."`
		AccountID string                         `json:"account_id,omitempty" doc:"Account ID for raw payloads (required when message is absent)."`
		Payload   []byte                         `json:"payload,omitempty" doc:"Raw payload bytes."`
	}
}

// ExtMsgInboundOutput is the Huma output for POST /v0/extmsg/inbound.
type ExtMsgInboundOutput struct {
	Body extmsg.InboundResult
}

// ExtMsgInboundReceiptInput is the Huma input for
// GET /v0/city/{cityName}/extmsg/inbound/receipts/{receipt_id}.
type ExtMsgInboundReceiptInput struct {
	CityScope
	ReceiptID string `path:"receipt_id" doc:"Receipt id from an inbound response's delivery block (delivery.receipt_id)."`
}

// ExtMsgMessageReceiptInput identifies an inbound by its full provider identity.
type ExtMsgMessageReceiptInput struct {
	CityScope
	Provider             string                  `query:"provider" required:"true" minLength:"1"`
	AccountID            string                  `query:"account_id" required:"true" minLength:"1"`
	ScopeID              string                  `query:"scope_id" required:"true" minLength:"1"`
	ConversationID       string                  `query:"conversation_id" required:"true" minLength:"1"`
	ParentConversationID string                  `query:"parent_conversation_id"`
	Kind                 extmsg.ConversationKind `query:"kind" required:"true" enum:"dm,room,thread"`
	ProviderMessageID    string                  `query:"provider_message_id" required:"true" minLength:"1"`
}

// ExtMsgInboundReceiptOutput is the Huma output for
// GET /v0/city/{cityName}/extmsg/inbound/receipts/{receipt_id}. Always 200:
// an id gc does not know is reported as state "unknown" in the body, never
// as a 404, so a caller can tell it apart from a gc that lacks this endpoint.
type ExtMsgInboundReceiptOutput struct {
	Body extmsg.InboundReceiptStatus
}

// ExtMsgOutboundInput is the Huma input for POST /v0/city/{cityName}/extmsg/outbound.
type ExtMsgOutboundInput struct {
	CityScope
	Body struct {
		SessionID        string                 `json:"session_id" minLength:"1" doc:"Session ID."`
		Conversation     extmsg.ConversationRef `json:"conversation,omitempty" doc:"Target conversation."`
		Text             string                 `json:"text,omitempty" doc:"Message text."`
		ReplyToMessageID string                 `json:"reply_to_message_id,omitempty" doc:"Message ID to reply to."`
		IdempotencyKey   string                 `json:"idempotency_key,omitempty" doc:"Idempotency key."`
	}
}

// ExtMsgOutboundOutput is the Huma output for POST /v0/extmsg/outbound.
type ExtMsgOutboundOutput struct {
	Body extmsg.OutboundResult
}

// ExtMsgOutboundReceiptInput identifies a send by its original session and key.
type ExtMsgOutboundReceiptInput struct {
	CityScope
	SessionID      string `query:"session_id" required:"true" minLength:"1" doc:"Session ID used on the outbound request."`
	IdempotencyKey string `query:"idempotency_key" required:"true" minLength:"1" doc:"Original outbound idempotency key."`
}

// ExtMsgOutboundReceiptOutput reports null delivery for absent or unsettled sends.
type ExtMsgOutboundReceiptOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		IdempotencyKey string
		Delivered      *bool `nullable:"true" doc:"True for acceptance, false for refusal, null for an unknown outcome. Never repost on null."`
		MessageID      string
		FailureKind    extmsg.PublishFailureKind
	}
}

// ExtMsgBindingListInput is the Huma input for GET /v0/city/{cityName}/extmsg/bindings.
type ExtMsgBindingListInput struct {
	CityScope
	SessionID            string `query:"session_id" required:"false" doc:"Session ID to list bindings for."`
	ScopeID              string `query:"scope_id" doc:"Conversation scope ID."`
	Provider             string `query:"provider" doc:"Conversation provider."`
	AccountID            string `query:"account_id" doc:"Conversation adapter account ID."`
	Kind                 string `query:"kind" doc:"Conversation kind: dm, room, or thread."`
	ConversationID       string `query:"conversation_id" doc:"Conversation ID; use conversation fields or session_id, exclusively."`
	ParentConversationID string `query:"parent_conversation_id" doc:"Parent conversation ID for a thread."`
}

// ExtMsgBindInput is the Huma input for POST /v0/city/{cityName}/extmsg/bind.
//
// Exactly one of SessionID and AgentName must be set. The schema cannot
// express required-exactly-one-of-siblings, so both stay optional here and
// the handler enforces the rule (same pattern as ExtMsgInboundInput).
type ExtMsgBindInput struct {
	CityScope
	Body struct {
		Conversation extmsg.ConversationRef `json:"conversation,omitempty" doc:"Conversation to bind."`
		SessionID    string                 `json:"session_id,omitempty" doc:"Session ID to bind (mutually exclusive with agent_name)."`
		AgentName    string                 `json:"agent_name,omitempty" doc:"Configured agent identity to bind; its live session is resolved at delivery time, cold-waking one when none is live (mutually exclusive with session_id)."`
		Replace      bool                   `json:"replace,omitempty" doc:"Rebind (handoff) a conversation whose active binding targets someone else instead of returning a conflict."`
		Metadata     map[string]string      `json:"metadata,omitempty" doc:"Optional binding metadata."`
	}
}

// ExtMsgBindOutput is the Huma output for POST /v0/extmsg/bind.
type ExtMsgBindOutput struct {
	Body extmsg.SessionBindingRecord
}

// ExtMsgUnbindInput is the Huma input for POST /v0/city/{cityName}/extmsg/unbind.
//
// Select either unconditional filters, BindingID alone, or Conversation plus
// both expected fields. The binding service enforces selector compatibility.
type ExtMsgUnbindInput struct {
	CityScope
	Body struct {
		Conversation      *extmsg.ConversationRef `json:"conversation,omitempty" doc:"Conversation to unbind (nil = filter by session_id/agent_name)."`
		SessionID         string                  `json:"session_id,omitempty" doc:"Session ID to unbind."`
		AgentName         string                  `json:"agent_name,omitempty" doc:"Configured agent identity to unbind."`
		BindingID         string                  `json:"binding_id,omitempty" minLength:"1" doc:"Remove exactly this active binding; exclusive with other selectors. Stale IDs return 404."`
		ExpectedAgentName string                  `json:"expected_agent_name,omitempty" minLength:"1" doc:"With conversation and expected_caller_id, remove only a matching active binding; otherwise return 409 with active_binding."`
		ExpectedCallerID  string                  `json:"expected_caller_id,omitempty" minLength:"1" doc:"Caller ID expected on the active binding; requires expected_agent_name and conversation."`
	}
}

// ExtMsgUnbindBody is the response body for POST /v0/extmsg/unbind.
type ExtMsgUnbindBody struct {
	Unbound []extmsg.SessionBindingRecord `json:"unbound" doc:"Bindings that were removed."`
}

// ExtMsgUnbindOutput is the Huma output for POST /v0/extmsg/unbind.
type ExtMsgUnbindOutput struct {
	Body ExtMsgUnbindBody
}

// ExtMsgBindingConflict is the typed conditional-unbind problem detail.
type ExtMsgBindingConflict struct {
	apierr.ErrorModel
	ActiveBinding *extmsg.SessionBindingRecord `json:"active_binding,omitempty" doc:"Binding observed under the conversation lock; absent when none is active."`
}

// ExtMsgGroupLookupInput is the Huma input for GET /v0/city/{cityName}/extmsg/groups.
type ExtMsgGroupLookupInput struct {
	CityScope
	ScopeID        string `query:"scope_id" required:"false" doc:"Scope ID."`
	Provider       string `query:"provider" required:"false" doc:"Provider name."`
	AccountID      string `query:"account_id" required:"false" doc:"Account ID."`
	ConversationID string `query:"conversation_id" required:"false" doc:"Conversation ID."`
	Kind           string `query:"kind" required:"false" doc:"Conversation kind."`
}

// ExtMsgGroupOutput is the Huma output for GET /v0/extmsg/groups.
type ExtMsgGroupOutput struct {
	Body extmsg.ConversationGroupRecord
}

// ExtMsgGroupEnsureInput is the Huma input for POST /v0/city/{cityName}/extmsg/groups.
type ExtMsgGroupEnsureInput struct {
	CityScope
	Body struct {
		RootConversation extmsg.ConversationRef `json:"root_conversation,omitempty" doc:"Root conversation reference."`
		Mode             extmsg.GroupMode       `json:"mode,omitempty" doc:"Group mode (launcher, etc.)."`
		DefaultHandle    string                 `json:"default_handle,omitempty" doc:"Default handle for the group."`
		Metadata         map[string]string      `json:"metadata,omitempty" doc:"Group metadata."`
	}
}

// ExtMsgGroupEnsureOutput is the Huma output for POST /v0/extmsg/groups.
type ExtMsgGroupEnsureOutput struct {
	Body extmsg.ConversationGroupRecord
}

// ExtMsgParticipantUpsertInput is the Huma input for POST /v0/city/{cityName}/extmsg/participants.
type ExtMsgParticipantUpsertInput struct {
	CityScope
	Body struct {
		GroupID   string            `json:"group_id" minLength:"1" doc:"Group ID."`
		Handle    string            `json:"handle" minLength:"1" doc:"Participant handle."`
		SessionID string            `json:"session_id" minLength:"1" doc:"Session ID."`
		Public    bool              `json:"public,omitempty" doc:"Whether participant is public."`
		Metadata  map[string]string `json:"metadata,omitempty" doc:"Participant metadata."`
	}
}

// ExtMsgParticipantOutput is the Huma output for POST /v0/extmsg/participants.
type ExtMsgParticipantOutput struct {
	Body extmsg.ConversationGroupParticipant
}

// ExtMsgParticipantRemoveInput is the Huma input for DELETE /v0/city/{cityName}/extmsg/participants.
type ExtMsgParticipantRemoveInput struct {
	CityScope
	Body struct {
		GroupID string `json:"group_id" minLength:"1" doc:"Group ID."`
		Handle  string `json:"handle" minLength:"1" doc:"Participant handle."`
	}
}

// ExtMsgTranscriptListInput is the Huma input for GET /v0/city/{cityName}/extmsg/transcript.
type ExtMsgTranscriptListInput struct {
	CityScope
	ScopeID              string `query:"scope_id" required:"false" doc:"Scope ID."`
	Provider             string `query:"provider" required:"false" doc:"Provider name."`
	AccountID            string `query:"account_id" required:"false" doc:"Account ID."`
	ConversationID       string `query:"conversation_id" required:"false" doc:"Conversation ID."`
	ParentConversationID string `query:"parent_conversation_id" required:"false" doc:"Parent conversation ID."`
	Kind                 string `query:"kind" required:"false" doc:"Conversation kind."`
	AfterSequence        int64  `query:"after_sequence" required:"false" doc:"Return entries with sequence greater than this cursor (default 0)."`
	Limit                int    `query:"limit" required:"false" doc:"Maximum number of entries to return (default 100, max 500)."`
	Order                string `query:"order" required:"false" enum:"asc,desc" doc:"Sort order by sequence: asc (oldest-first, default) or desc (newest-first)."`
}

// ExtMsgTranscriptAckInput is the Huma input for POST /v0/city/{cityName}/extmsg/transcript/ack.
type ExtMsgTranscriptAckInput struct {
	CityScope
	Body struct {
		Conversation extmsg.ConversationRef `json:"conversation,omitempty" doc:"Conversation to acknowledge."`
		SessionID    string                 `json:"session_id" minLength:"1" doc:"Session ID."`
		Sequence     int64                  `json:"sequence,omitempty" doc:"Sequence number to acknowledge up to."`
	}
}

// ExtMsgAdapterListInput is the Huma input for GET /v0/city/{cityName}/extmsg/adapters.
type ExtMsgAdapterListInput struct {
	CityScope
}

// ExtMsgAdapterRegisterInput is the Huma input for POST /v0/city/{cityName}/extmsg/adapters.
type ExtMsgAdapterRegisterInput struct {
	CityScope
	IdempotencyKey string `header:"Idempotency-Key" required:"false" doc:"Idempotency key for safe retries."`
	Body           struct {
		Provider     string                     `json:"provider" minLength:"1" doc:"Provider name."`
		AccountID    string                     `json:"account_id" minLength:"1" doc:"Account ID."`
		Name         string                     `json:"name,omitempty" doc:"Adapter display name."`
		CallbackURL  string                     `json:"callback_url,omitempty" doc:"Callback URL for outbound messages."`
		Capabilities extmsg.AdapterCapabilities `json:"capabilities,omitempty" doc:"Adapter capabilities."`
		// ReplyInstructions is the adapter-supplied reply-instruction
		// template rendered into inbound-message nudges in place of the
		// generic "gc <provider> reply-current ..." fallback. Placeholders:
		// {conversation_id}, {message_ts}, {thread_ts}, {handle};
		// [bracketed segments] are dropped when a placeholder inside
		// resolves empty. See extmsg.ReplyInstructionsProvider.
		ReplyInstructions string `json:"reply_instructions,omitempty" doc:"Reply-instruction template for inbound nudges (placeholders: {conversation_id}, {message_ts}, {thread_ts}, {handle})."`
		EnvelopeFormat    string `json:"envelope_format,omitempty" enum:",long,short" doc:"Reminder envelope labels: long (default when omitted or empty) or short."`
	}
}

// ExtMsgAdapterRegisterOutput is the Huma output for POST /v0/extmsg/adapters.
type ExtMsgAdapterRegisterOutput struct {
	Body struct {
		Status    string `json:"status" doc:"Operation result." example:"registered"`
		Provider  string `json:"provider" doc:"Provider name."`
		AccountID string `json:"account_id" doc:"Account ID."`
		Name      string `json:"name" doc:"Adapter name."`
	}
}

// ExtMsgAdapterUnregisterInput is the Huma input for DELETE /v0/city/{cityName}/extmsg/adapters.
type ExtMsgAdapterUnregisterInput struct {
	CityScope
	Body struct {
		Provider  string `json:"provider" minLength:"1" doc:"Provider name."`
		AccountID string `json:"account_id" minLength:"1" doc:"Account ID."`
	}
}
