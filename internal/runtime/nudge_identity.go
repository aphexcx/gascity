package runtime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

// NudgeReservationProvider retires a delivery's retry reservation without
// modifying composer input. Providers without reservations need no operation.
type NudgeReservationProvider interface {
	ReleaseNudgeReservation(name, id string, invalidate bool) error
}

// ReleaseNudgeReservation releases an optional provider reservation by identity.
// Invalidation also revokes automatic recovery of its preserved composer text.
func ReleaseNudgeReservation(p Provider, name, id string, invalidate bool) error {
	if id == "" {
		return nil
	}
	if rp, ok := p.(NudgeReservationProvider); ok {
		return rp.ReleaseNudgeReservation(name, id, invalidate)
	}
	return nil
}

// NudgeRetryOwnerError identifies the queued delivery that must run before this
// caller can use the composer. Cause retains the transport's deferred sentinel.
type NudgeRetryOwnerError struct {
	ID    string
	Cause error
}

// Error describes the reservation blocking this delivery.
func (e *NudgeRetryOwnerError) Error() string {
	return "composer reserved by retry owner " + e.ID + ": " + e.Cause.Error()
}

// Unwrap preserves the delivery deferral classification.
func (e *NudgeRetryOwnerError) Unwrap() error { return e.Cause }

type nudgeIdentityKey struct{}

// ToolContextEnv is "1" in the environment of a session whose client runs gc's
// tool hooks. A message for it can then arrive between two tool calls.
const ToolContextEnv = "GC_TOOL_CONTEXT"

// ToolBoundary says what a message is that may be delivered between two tool
// calls. The zero value is a line that nobody but its sender keeps track of.
type ToolBoundary struct {
	// Source is "mail" for a mail's reminder, and the provider of the
	// conversation for a room line.
	Source string `json:"source,omitempty"`
	// Key is the mail's id, or the room line's key in its conversation.
	Key string `json:"key,omitempty"`
	// CreatedAt is when a room line came in.
	CreatedAt time.Time `json:"created_at,omitzero"`
}

type toolBoundaryKey struct{}

// WithToolBoundary asks for delivery between two tool calls when the session is
// at work and its runtime can do that ([ToolBoundaryProvider]). Every other
// session gets the ordinary delivery.
func WithToolBoundary(ctx context.Context, about ToolBoundary) context.Context {
	return context.WithValue(ctx, toolBoundaryKey{}, about)
}

// ToolBoundaryFrom returns what [WithToolBoundary] put into ctx.
func ToolBoundaryFrom(ctx context.Context) (ToolBoundary, bool) {
	if ctx == nil {
		return ToolBoundary{}, false
	}
	about, ok := ctx.Value(toolBoundaryKey{}).(ToolBoundary)
	return about, ok
}

// ToolBoundaryProvider is an optional extension for runtimes that can hand a
// message to a session between two of its tool calls.
type ToolBoundaryProvider interface {
	// OfferAtToolBoundary reports whether the session's next tool hook has the
	// message. Then no other copy may be delivered. Otherwise nothing happened
	// and the ordinary delivery is due.
	OfferAtToolBoundary(name, text string, about ToolBoundary) (taken bool, err error)
}

// OfferAtToolBoundary reports whether the session takes text between two tool
// calls, for a caller that asked for it ([WithToolBoundary]) and a runtime that
// can. A failed offer costs the early delivery and not the message: the ordinary
// one follows.
func OfferAtToolBoundary(ctx context.Context, p Provider, name, text string) bool {
	about, asked := ToolBoundaryFrom(ctx)
	tp, ok := p.(ToolBoundaryProvider)
	if !asked || !ok {
		return false
	}
	taken, err := tp.OfferAtToolBoundary(name, text, about)
	if err != nil {
		log.Printf("runtime: %q: delivery between tool calls: %v", name, err)
	}
	return taken
}

type nudgeDeliveryCheckKey struct{}

// WithNudgeDeliveryCheck attaches a final eligibility check for live wait-idle
// delivery. The check runs after waiting, immediately before submission.
func WithNudgeDeliveryCheck(ctx context.Context, check func() error) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, nudgeDeliveryCheckKey{}, check)
}

// CheckNudgeDelivery runs the caller's optional check at the submission boundary.
func CheckNudgeDelivery(ctx context.Context) error {
	if ctx != nil {
		if check, _ := ctx.Value(nudgeDeliveryCheckKey{}).(func() error); check != nil {
			if err := check(); err != nil {
				return err
			}
		}
	}
	return checkNudgeStillDue(ctx)
}

type nudgeStillDueKey struct{}

// ErrNudgeNotDue marks a nudge that was not sent because it was no longer due
// ([WithNudgeStillDue]). The caller's own error is wrapped too.
var ErrNudgeNotDue = errors.New("the nudge is no longer due")

// WithNudgeStillDue attaches to a live wait-idle delivery the question whether it
// is still due; an error says that it is not. It is asked with the check of
// [WithNudgeDeliveryCheck], and again by a runtime that lets one delivery to a
// session wait for another, when that wait is over ([NudgeStillDue]). The session's
// input is held then, so the answer must come quickly.
func WithNudgeStillDue(ctx context.Context, stillDue func() error) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, nudgeStillDueKey{}, stillDue)
}

func checkNudgeStillDue(ctx context.Context) error {
	if ctx != nil {
		if stillDue, _ := ctx.Value(nudgeStillDueKey{}).(func() error); stillDue != nil {
			if err := stillDue(); err != nil {
				return fmt.Errorf("%w: %w", ErrNudgeNotDue, err)
			}
		}
	}
	return nil
}

// WithNudgeIdentity carries a caller's stable retry identity through session
// operations. That caller retains ownership of staged input; an unrelated
// delivery cannot submit it. This metadata is never part of model input.
func WithNudgeIdentity(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, nudgeIdentityKey{}, id)
}

// NudgeContent constructs text with the delivery identity carried by ctx and its
// question whether the delivery is still due. Both survive in-process provider
// routing but are not serialized.
func NudgeContent(ctx context.Context, text string) []ContentBlock {
	content := TextContent(text)
	if ctx != nil {
		content[0].nudgeID, _ = ctx.Value(nudgeIdentityKey{}).(string)
		if ctx.Value(nudgeStillDueKey{}) != nil {
			content[0].nudgeStillDue = func() error { return checkNudgeStillDue(ctx) }
		}
	}
	return content
}

// NudgeIdentity returns the identity attached to a single nudge text block.
func NudgeIdentity(content []ContentBlock) string {
	if len(content) != 1 {
		return ""
	}
	return content[0].nudgeID
}

// NudgeStillDue returns the question attached to a single nudge text block
// ([WithNudgeStillDue]), nil when it has none. A runtime asks it when nothing but
// its own typing is left to wait for, and types nothing when it returns an error.
func NudgeStillDue(content []ContentBlock) func() error {
	if len(content) != 1 {
		return nil
	}
	return content[0].nudgeStillDue
}
