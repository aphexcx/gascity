package runtime

import (
	"errors"
	"fmt"
	"time"
)

// NudgeSubmit is a vouching runtime's verdict on the submit keypress that
// follows a pasted nudge. It is a separate axis from delivery on purpose: the
// payload reaching the terminal and the agent taking the turn are two
// different facts, and the 2026-08-28 duplicate storm (gp-2io) came from
// collapsing them — a submit that could not be confirmed was reported as a
// delivery that never happened, and the consumer did what "never happened"
// licenses: it sent the message again.
type NudgeSubmit string

const (
	// NudgeSubmitConfirmed means the agent was observed taking the turn (its
	// busy indicator appeared after the submit). The strongest claim a runtime
	// makes.
	NudgeSubmitConfirmed NudgeSubmit = "confirmed"
	// NudgeSubmitUnconfirmed means the payload is in the pane — the receipt
	// vouches for that — but the runtime could not establish that the agent
	// accepted it: either a busy probe ran and never saw the agent go busy,
	// or the submit key sequence itself could not be delivered after the
	// paste. That is "not yet": the agent may be mid-turn with the paste
	// queued, or the draft may be sitting unsubmitted. A consumer must HOLD
	// on this, never redeliver; a redelivery duplicates the message in the
	// first case, and the runtime's own retry path (ErrNudgeSubmitUnconfirmed
	// from Nudge) already covers the second.
	NudgeSubmitUnconfirmed NudgeSubmit = "unconfirmed"
	// NudgeSubmitUnverified means the submit was sent but no usable acceptance
	// observation exists: the transport has no probe, its baseline was busy,
	// or the pane could not be read. Ongoing activity cannot acknowledge new
	// input. This counts as terminal delivery, not proof of harness ingestion;
	// consumers must not replay a payload that already landed.
	NudgeSubmitUnverified NudgeSubmit = "unverified"
	// NudgeSubmitOwnershipLost means a previously pasted draft lost its input
	// ownership before acceptance could be established. The draft is preserved,
	// but its submit can no longer be attributed to this payload. This is a
	// terminal outcome: consumers must record the loss and never replay it.
	NudgeSubmitOwnershipLost NudgeSubmit = "ownership_lost"
	// NudgeSubmitNotSubmitted means the runtime READ its own paste still
	// sitting unchanged in the input line after its bounded submits, or sent
	// no submit because it could not recognize how the pane shows the paste.
	// Unlike unconfirmed, which is an absence of evidence, this is evidence
	// that the agent has not taken the message. It is never a delivery: a
	// consumer surfaces it and does not redeliver, because one submit on the
	// pane sends the paste that is already there. It always travels with
	// [ErrNudgeNotSubmitted].
	NudgeSubmitNotSubmitted NudgeSubmit = "not_submitted"
)

// ErrNudgeSubmitUnconfirmed is the retry signal for callers that have no
// evidence channel: the payload was handed to the session but the submit
// could not be confirmed, so the message may be sitting drafted-but-
// unsubmitted in the pane. A retry-capable caller (the nudge queue
// dispatcher, the idle-claim backstop) must treat it like an undelivered
// nudge — leave the item unacked so it requeues after the normal retry delay
// and spends one of its bounded attempts (ga-bwm proved that acking an
// unconfirmed submit is what lets a stalled nudge go undetected for many
// minutes).
//
// It is NOT a delivery-failure claim. Callers that carry evidence
// ([NudgeDelivery]) must never derive "nothing landed" from it; see
// [NudgeDelivery.UnconfirmedSubmitError] for the one place the translation
// is made.
var ErrNudgeSubmitUnconfirmed = errors.New("nudge: payload delivered to tmux but submit not confirmed")

// ErrNudgeNotSubmitted reports a paste the runtime read still sitting in the
// input line ([NudgeSubmitNotSubmitted]). It wraps
// [ErrNudgeSubmitUnconfirmed] so every retry-capable caller keeps its signal:
// a retry of the same payload finds the owned draft and sends a submit, never
// a second paste. A caller that carries evidence reads the verdict instead.
var ErrNudgeNotSubmitted = fmt.Errorf("%w: the payload is still in the input line", ErrNudgeSubmitUnconfirmed)

// ErrNudgeAwaitsTurnEnd accompanies [ErrNudgeSubmitUnconfirmed] for a delivery
// with [NudgeDelivery.AwaitsTurnEnd]: a retry submits the payload once the turn
// is over. A queue retries as for any unconfirmed submit and counts no failed
// attempt: a turn can outlast all of them, and a nudge that ran out of them
// gives up the ownership that submits its row.
var ErrNudgeAwaitsTurnEnd = errors.New("nudge: the payload waits in the input line for the end of the running turn")

// ErrNudgeDraftDeferred means the composer could not safely accept a paste, so
// the runtime typed nothing.
var ErrNudgeDraftDeferred = errors.New("nudge: preserved draft deferred delivery")

// ErrNudgePromptHookPhase is a plain deferral: the pane showed a prompt's
// UserPromptSubmit hooks running, so this attempt pasted and submitted
// nothing. Like every plain [ErrNudgeDraftDeferred] the queue requeues it
// with no attempt spent. It carries no draft-hold error: a hook phase is a
// few seconds of an ordinary turn, not input preserved for an operator.
var ErrNudgePromptHookPhase = fmt.Errorf("%w: the pane shows a prompt's UserPromptSubmit hooks running", ErrNudgeDraftDeferred)

// ErrNudgeDraftUnowned means a preserved draft lacks evidence tying it to the
// pending payload. A queue must bound these deferrals and surface exhaustion.
var ErrNudgeDraftUnowned = errors.New("nudge: draft has no matching paste provenance")

// ErrNudgeDraftUnmatched means paste provenance exists but the rendered draft
// cannot be matched to the payload. Preserve the input and bound queue retries.
var ErrNudgeDraftUnmatched = errors.New("nudge: owned draft does not match the pending payload")

// ErrNudgePasteUnseen marks a hold on an empty composer: the terminal accepted
// an earlier paste in full and the composer never showed it. It accompanies
// ErrNudgeDraftUnmatched. The runtime ends this hold itself once the composer
// has stayed empty, with no client attached, for its configured limit, or for
// [NudgeQuietClientFactor] times as long while the program in the pane draws
// nothing. A retry whose own paste such a program may have unread waits until it
// draws. The text of the error says what the hold waits for, and until when.
var ErrNudgePasteUnseen = errors.New("nudge: earlier paste accepted but never shown")

// NudgeQuietClientFactor is how many times its configured limit a hold with
// [ErrNudgePasteUnseen] lasts while the program in the pane draws nothing. Such a
// program may not have read its input yet, and another paste would only wait
// there beside the first. A retry does not paste its own message again meanwhile.
const NudgeQuietClientFactor = 12

// ErrNudgeDraftOwnershipLost is a terminal delivery failure: the prior paste
// lost ownership before acceptance was established. Preserve it; never replay.
var ErrNudgeDraftOwnershipLost = errors.New("nudge: draft ownership lost before acceptance; preserved input requires attention, automatic replay stopped")

// NudgeHeld describes a composer that prevented this payload from landing.
// Since is the first observation of this hold (or the owned paste's time).
// A consumer preserves the message and surfaces the hold; after the composer
// clears it may retry. This differs from a pending, possibly landed payload.
type NudgeHeld struct {
	State string    `json:"state" enum:"unowned_draft,own_paste,unreadable_composer"`
	Since time.Time `json:"since"`
	AgeMS int64     `json:"age_ms" minimum:"0"`
}

// NudgeDelivery is a vouching runtime's evidence about ONE nudge. It is the
// typed answer behind [NudgeVouchingProvider]: the fields are independent
// observations, not projections of one another, so a consumer classifying the
// outcome reads each on its own — through [NudgeDelivery.Landed] for the one
// question every consumer asks.
//
// The zero value means "nothing was delivered and the runtime has nothing to
// add", which is the honest answer for a session that no longer exists.
//
// An error never erases evidence. A runtime that learns the paste landed and
// then fails (the submit sequence, a client that closed mid-write) returns
// the non-zero delivery TOGETHER with the error, and every layer between the
// runtime and a consumer passes both through untouched. A consumer that
// wants a retry signal reads the error; a consumer that must not duplicate
// (the inbound delivery receipt) reads the evidence first, because an error
// that zeroed a landed payload is exactly what turns "hold" into a clean
// re-post of a message already in the terminal.
type NudgeDelivery struct {
	// Queued means session delivery durably accepted this message for a hook
	// or a later incarnation. It is not paste evidence and must not be replayed.
	Queued bool
	// AtToolCall says of a queued message that the session is at work and its
	// next tool hook hands it over.
	AtToolCall bool
	// Delivered reports that a paste was handed to the session's terminal.
	// It is the summary flag; Bytes says how much of the payload that paste
	// carried. On tmux a paste either lands whole or errors, so Delivered
	// with Bytes short of the payload is not a state that runtime produces —
	// but a consumer must still read Bytes rather than infer completeness
	// from this flag. Implementations must never set it unless a paste
	// actually reached the session.
	Delivered bool
	// Bytes is how much of the payload the runtime handed over — the number
	// its own receipt carries. It is evidence only when Submit is set: a
	// runtime that did not vouch (Submit == "") counted nothing, and a
	// consumer must not read its zero as "zero bytes landed". When Submit is
	// set, a positive Bytes is proof that at least that much is in the
	// terminal, whatever Delivered says.
	Bytes int
	// Submit is the runtime's verdict on the submit keypress. Empty when the
	// runtime made no claim at all (Delivered was inferred from a nil error
	// by a caller that only had [Provider.Nudge]); otherwise one of the
	// NudgeSubmit constants.
	Submit NudgeSubmit
	// AwaitsTurnEnd says of an unsubmitted payload that the runtime read it in
	// the input line, unchanged, in one row with earlier pastes of its own, while
	// a turn ran in the session.
	AwaitsTurnEnd bool
	// Held is present when preserved composer input prevented delivery.
	Held *NudgeHeld
}

// Landed is the ONE definition of "the runtime says something reached the
// terminal", shared by every consumer of this evidence — the inbound
// receipt's classifier, the retry-signal translation below, and the ack
// sites that decide whether a nudge is live-delivered. It is true when the
// runtime raised the Delivered flag, or when a vouching runtime (Submit set)
// counted a positive number of pasted bytes: the count is proof on its own,
// whatever the flag says. A runtime that did not vouch (Submit == "") has no
// count to read, so only its flag speaks.
//
// Two consumers reading "landed" from two different operands was the shape
// of the second gp-2io gate failure: the classifier trusted the byte count
// while the ack path trusted the flag, so evidence the classifier would hold
// on (a whole live copy) could be released and re-pasted by the queue.
func (d NudgeDelivery) Landed() bool {
	return d.Delivered || (d.Submit != "" && d.Bytes > 0)
}

// UnconfirmedSubmitError is the ONE translation from delivery evidence to
// the error that callers without an evidence channel rely on:
// [ErrNudgeSubmitUnconfirmed] when the payload landed ([Landed]) but the submit
// is unconfirmed, [ErrNudgeNotSubmitted] when the runtime read the payload
// still sitting in the input line, or terminal [ErrNudgeDraftOwnershipLost]
// when ownership was lost before acceptance. Only the last forbids a retry. tmux's NudgeSession/NudgeNow
// wrappers apply it on the way out, and every consumer that acks, commits,
// or reports success on a delivery applies it before doing so.
//
// It is never applied on the evidence path (the inbound delivery receipt):
// there the same outcome classifies as pending — landed, hold, do not
// redeliver — which is the whole point of carrying the evidence (gp-2io).
func (d NudgeDelivery) UnconfirmedSubmitError(target string) error {
	if d.Submit == NudgeSubmitOwnershipLost {
		return fmt.Errorf("%w: session %q", ErrNudgeDraftOwnershipLost, target)
	}
	var unconfirmed error
	switch {
	case d.Landed() && d.Submit == NudgeSubmitNotSubmitted:
		unconfirmed = ErrNudgeNotSubmitted
	case d.Landed() && d.Submit == NudgeSubmitUnconfirmed:
		unconfirmed = ErrNudgeSubmitUnconfirmed
	default:
		return nil
	}
	if d.AwaitsTurnEnd {
		return fmt.Errorf("%w: session %q: %w", unconfirmed, target, ErrNudgeAwaitsTurnEnd)
	}
	return fmt.Errorf("%w: session %q", unconfirmed, target)
}
