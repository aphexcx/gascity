package extmsg

import (
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/nudgequeue"
)

// Extmsg event payloads. Each type implements events.Payload so it
// flows through the bus's central registry and emerges on the typed
// /v0/events/stream wire with a named schema (Principle 7).
//
// Event type constants live in internal/events (events.ExtMsg*).

// InboundEventPayload is emitted on events.ExtMsgInbound ("extmsg.inbound").
// Actor is the inbound speaker's display name; TargetSession is the
// resolved recipient session and TargetAgent the bound agent identity for
// agent-bound conversations (both empty if no routing match).
type InboundEventPayload struct {
	Provider       string `json:"provider"`
	ConversationID string `json:"conversation_id"`
	Actor          string `json:"actor"`
	TargetSession  string `json:"target_session"`
	TargetAgent    string `json:"target_agent,omitempty"`
}

// IsEventPayload marks InboundEventPayload as an events.Payload variant.
func (InboundEventPayload) IsEventPayload() {}

// InboundDroppedEventPayload is emitted on events.ExtMsgInboundDropped when
// an accepted inbound message resolves to no binding, no group route, and no
// default route. The message is acknowledged to the adapter but delivered
// nowhere — this payload makes the drop observable rather than silent
// (RCA hq-ar4). ExplicitTarget carries the adapter-supplied address-by-handle
// target, when any; the usual fix is binding the conversation or configuring
// an [[extmsg.default_route]] for the provider.
type InboundDroppedEventPayload struct {
	Provider       string `json:"provider"`
	ConversationID string `json:"conversation_id"`
	Actor          string `json:"actor"`
	ExplicitTarget string `json:"explicit_target,omitempty"`
}

// IsEventPayload marks InboundDroppedEventPayload as an events.Payload variant.
func (InboundDroppedEventPayload) IsEventPayload() {}

// InboundDuplicateEventPayload is emitted on events.ExtMsgInboundDuplicate
// when an accepted inbound message is a redelivery of one already recorded in
// the conversation transcript (same conversation + provider message id). The
// transcript append deduplicated, and the caller suppresses the member
// notification fan-out so the redelivery cannot re-inject the message as an
// extra turn (RCA hq-703om). ProviderMessageID is the identity the dedup
// keyed on; TargetSession/TargetAgent mirror the routing result the original
// delivery already notified.
type InboundDuplicateEventPayload struct {
	Provider          string `json:"provider"`
	ConversationID    string `json:"conversation_id"`
	Actor             string `json:"actor"`
	ProviderMessageID string `json:"provider_message_id"`
	TargetSession     string `json:"target_session"`
	TargetAgent       string `json:"target_agent,omitempty"`
}

// IsEventPayload marks InboundDuplicateEventPayload as an events.Payload variant.
func (InboundDuplicateEventPayload) IsEventPayload() {}

// InboundNotSubmittedEventPayload is emitted on
// events.ExtMsgInboundNotSubmitted when an inbound message was pasted into a
// member session's input line and the runtime read it still sitting there
// ([runtime.NudgeSubmitNotSubmitted]). TargetSession is the member whose line
// holds the paste and Selector the membership selector that resolved to it.
// Bytes and Digest are the pasted reminder's size and content address, the
// same values on the member's receipt row and on the runtime's
// "nudge-receipt" log line; the message text is never carried.
type InboundNotSubmittedEventPayload struct {
	Provider          string `json:"provider"`
	ConversationID    string `json:"conversation_id"`
	ProviderMessageID string `json:"provider_message_id,omitempty"`
	TargetSession     string `json:"target_session"`
	Selector          string `json:"selector,omitempty"`
	Bytes             int    `json:"bytes"`
	Digest            string `json:"digest"`
}

// IsEventPayload marks InboundNotSubmittedEventPayload as an events.Payload variant.
func (InboundNotSubmittedEventPayload) IsEventPayload() {}

// InboundUndeliveredEventPayload is emitted on events.ExtMsgInboundUndelivered
// when gc gives up an inbound message for one member session. TargetSession is
// that member and Selector the membership selector that resolved to it; both are
// empty when gc failed before it knew the members. Refusal
// is the fixed word for what kept the message out, the same as on the member's
// receipt row, and WaitedMS the time since the message arrived. The message
// text is never carried.
type InboundUndeliveredEventPayload struct {
	Provider          string             `json:"provider"`
	ConversationID    string             `json:"conversation_id"`
	ProviderMessageID string             `json:"provider_message_id,omitempty"`
	TargetSession     string             `json:"target_session"`
	Selector          string             `json:"selector,omitempty"`
	Refusal           nudgequeue.Refusal `json:"refusal"`
	WaitedMS          int64              `json:"waited_ms" minimum:"0"`
}

// IsEventPayload marks InboundUndeliveredEventPayload as an events.Payload variant.
func (InboundUndeliveredEventPayload) IsEventPayload() {}

// OutboundEventPayload is emitted on "extmsg.outbound" events.
type OutboundEventPayload struct {
	Provider       string `json:"provider"`
	ConversationID string `json:"conversation_id"`
	Session        string `json:"session"`
	MessageID      string `json:"message_id"`
}

// IsEventPayload marks OutboundEventPayload as an events.Payload variant.
func (OutboundEventPayload) IsEventPayload() {}

// OutboundChannelMismatchPayload is emitted on
// events.ExtMsgOutboundChannelMismatch when a session tries to publish to a
// conversation owned by a different session. PostingSession is the caller
// that attempted the publish; OwnerSession is the session that actually owns
// the target conversation's binding. The publish is rejected — this payload
// makes the cross-wire observable rather than silent (RCA gc-5aie6).
type OutboundChannelMismatchPayload struct {
	Provider       string `json:"provider"`
	ConversationID string `json:"conversation_id"`
	PostingSession string `json:"posting_session"`
	OwnerSession   string `json:"owner_session"`
}

// IsEventPayload marks OutboundChannelMismatchPayload as an events.Payload variant.
func (OutboundChannelMismatchPayload) IsEventPayload() {}

// BoundEventPayload is emitted on events.ExtMsgBound (binding a
// conversation to a session or to a configured agent identity).
type BoundEventPayload struct {
	Provider       string `json:"provider"`
	ConversationID string `json:"conversation_id"`
	SessionID      string `json:"session_id"`
	AgentName      string `json:"agent_name,omitempty"`
}

// IsEventPayload marks BoundEventPayload as an events.Payload variant.
func (BoundEventPayload) IsEventPayload() {}

// UnboundEventPayload is emitted on events.ExtMsgUnbound.
type UnboundEventPayload struct {
	SessionID string `json:"session_id"`
	Count     int    `json:"count"`
}

// IsEventPayload marks UnboundEventPayload as an events.Payload variant.
func (UnboundEventPayload) IsEventPayload() {}

// GroupCreatedEventPayload is emitted on events.ExtMsgGroupCreated.
type GroupCreatedEventPayload struct {
	Provider       string `json:"provider"`
	ConversationID string `json:"conversation_id"`
	Mode           string `json:"mode"`
}

// IsEventPayload marks GroupCreatedEventPayload as an events.Payload variant.
func (GroupCreatedEventPayload) IsEventPayload() {}

// AdapterEventPayload is emitted on events.ExtMsgAdapterAdded and
// events.ExtMsgAdapterRemoved — both carry the same (provider, account)
// identity pair.
type AdapterEventPayload struct {
	Provider  string `json:"provider"`
	AccountID string `json:"account_id"`
}

// IsEventPayload marks AdapterEventPayload as an events.Payload variant.
func (AdapterEventPayload) IsEventPayload() {}

func init() {
	events.RegisterPayload(events.ExtMsgBound, BoundEventPayload{})
	events.RegisterPayload(events.ExtMsgUnbound, UnboundEventPayload{})
	events.RegisterPayload(events.ExtMsgGroupCreated, GroupCreatedEventPayload{})
	events.RegisterPayload(events.ExtMsgAdapterAdded, AdapterEventPayload{})
	events.RegisterPayload(events.ExtMsgAdapterRemoved, AdapterEventPayload{})
	events.RegisterPayload(events.ExtMsgInbound, InboundEventPayload{})
	events.RegisterPayload(events.ExtMsgInboundDropped, InboundDroppedEventPayload{})
	events.RegisterPayload(events.ExtMsgInboundDuplicate, InboundDuplicateEventPayload{})
	events.RegisterPayload(events.ExtMsgInboundNotSubmitted, InboundNotSubmittedEventPayload{})
	events.RegisterPayload(events.ExtMsgInboundUndelivered, InboundUndeliveredEventPayload{})
	events.RegisterPayload(events.ExtMsgOutbound, OutboundEventPayload{})
	events.RegisterPayload(events.ExtMsgOutboundChannelMismatch, OutboundChannelMismatchPayload{})
}
