// Package mail defines the pluggable mail provider interface for Gas City.
// The primary extension point is the exec script protocol (see
// internal/mail/exec); the Go interface exists for code organization and
// testability.
package mail //nolint:revive // internal package, always imported qualified

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrAlreadyArchived is returned by [Provider.Archive] when the message has
// already been archived or deleted. CLI code uses this to print a distinct
// message.
var ErrAlreadyArchived = errors.New("already archived")

// ErrNotFound is returned when a message ID does not exist.
var ErrNotFound = errors.New("message not found")

// ErrFilingMismatch indicates reuse of a filing key with a different request.
var ErrFilingMismatch = errors.New("mail filing key reused with different request body")

// StoreSizeDetail identifies a filing that exceeds the receiving store's
// command argument limit. A receiver can retain this mail for a later retry.
const StoreSizeDetail = "mail exceeds the store's argument size limit"

// TextViolation identifies unfileable mail without including its contents.
type TextViolation struct {
	Code, Detail string
}

// CheckText validates subject and body before transport or filing. The
// command-backed store takes the title and description as arguments.
func CheckText(subject, body string) *TextViolation {
	if v := checkSubject(subject); v != nil {
		return v
	}
	if v := CheckStoreArgs(subject, body); v != nil {
		return v
	}
	return checkEncoding(subject, body)
}

// CheckEnvelopeText checks the subject and encoding independently of the
// receiving store's argument restrictions.
func CheckEnvelopeText(subject, body string) *TextViolation {
	if v := checkSubject(subject); v != nil {
		return v
	}
	return checkEncoding(subject, body)
}

func checkSubject(subject string) *TextViolation {
	switch {
	case strings.TrimSpace(subject) == "":
		return &TextViolation{"subject-blank", "the subject is blank"}
	case strings.HasPrefix(subject, "-"):
		return &TextViolation{"subject-starts-with-dash", "the subject starts with a dash"}
	case len(subject) > 500:
		return &TextViolation{"subject-over-500-bytes", "the subject is over 500 bytes"}
	}
	return nil
}

// CheckStoreArgs rejects embedded NULs in command arguments.
func CheckStoreArgs(subject, body string) *TextViolation {
	switch {
	case strings.IndexByte(subject, 0) >= 0:
		return &TextViolation{"subject-nul", "the subject contains NUL"}
	case strings.IndexByte(body, 0) >= 0:
		return &TextViolation{"body-nul", "the body contains NUL"}
	}
	return nil
}

func checkEncoding(subject, body string) *TextViolation {
	switch {
	case !utf8.ValidString(subject):
		return &TextViolation{"subject-not-utf8", "the subject is not valid UTF-8"}
	case !utf8.ValidString(body):
		return &TextViolation{"body-not-utf8", "the body is not valid UTF-8"}
	}
	return nil
}

const (
	// AutoHandoffLabel marks mail created by gc handoff --auto for provider
	// context-cycle delivery.
	AutoHandoffLabel = "gc:auto-handoff"
	// ArchiveAfterInjectLabel marks system mail that should be archived after
	// successful hook injection.
	ArchiveAfterInjectLabel = "gc:archive-after-inject"
	// FromSessionIDMetadataKey stores the stable session bead ID used for
	// reply routing when a message's display sender may later be renamed.
	FromSessionIDMetadataKey = "mail.from_session_id"
	// FromDisplayMetadataKey stores the human-readable sender captured when
	// the message was created.
	FromDisplayMetadataKey = "mail.from_display"
	// ToSessionIDMetadataKey stores the stable recipient session bead ID used
	// for routing replies while keeping the public To field human-readable.
	ToSessionIDMetadataKey = "mail.to_session_id"
	// ToDisplayMetadataKey stores the human-readable recipient captured when
	// the message was created.
	ToDisplayMetadataKey = "mail.to_display"
	// ReadMetadataKey mirrors the "read" label as a queryable metadata flag
	// ("true"/"false"), set alongside the label by MarkRead/MarkUnread. Retention
	// sweeps query it directly (the label-based query is recipient-scoped).
	ReadMetadataKey = "mail.read"
	// DedupKeyMetadataKey stores the caller-supplied dedup key on messages
	// sent through [DedupSender.SendDeduped]. Repeating notifiers (patrol
	// orders, maintenance loops) use it to suppress duplicate alerts.
	DedupKeyMetadataKey = "mail.dedup_key"
)

// Message represents a mail message between agents or humans.
type Message struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Subject   string    `json:"subject"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
	Read      bool      `json:"read"`
	ThreadID  string    `json:"thread_id,omitempty"`
	ReplyTo   string    `json:"reply_to,omitempty"`
	Priority  int       `json:"priority,omitempty"`
	CC        []string  `json:"cc,omitempty"`
	Rig       string    `json:"rig,omitempty"`
	// FromSessionID is the local route captured by the storing provider.
	// Session IDs are meaningful only within that store.
	FromSessionID string `json:"-"`
	// DeliveredKeyID is the id of the registered city's key that delivered
	// the message, as the listener verified it (DeliveredKeyIDMetadataKey).
	// Empty when no such key delivered it or the provider does not store it.
	DeliveredKeyID string `json:"-"`
	// ToSessionID is the stable local recipient route when the provider
	// stores one separately from the display address.
	ToSessionID string `json:"-"`
	// Closed reports that the message is in no mailbox any more although Get
	// still returns it: the retention sweep closes read mail and keeps it
	// addressable. An archived message is not found at all.
	Closed bool `json:"-"`
}

// ReplySubject derives a non-empty reply subject from the original or the body.
func ReplySubject(subject, originalTitle, body string) string {
	if subject != "" {
		return subject
	}
	if originalTitle != "" {
		if strings.HasPrefix(strings.ToLower(strings.TrimLeft(originalTitle, " \t")), "re:") {
			return originalTitle
		}
		return "Re: " + originalTitle
	}
	snippet, _, _ := strings.Cut(body, "\n")
	if len(snippet) > 80 {
		return snippet[:77] + "..."
	}
	if snippet != "" {
		return snippet
	}
	return "(reply)"
}

// HandoffIntent is the domain-shaped request for handoff mail. It lets the
// gc handoff command express a message in mail terms — sender, recipient,
// subject, body — plus the two handoff-specific routing details that ordinary
// [Provider.Send] does not surface: an explicit thread ID (so a handoff thread
// is stable and addressable) and extra labels (the auto-handoff / archive-after-
// inject markers). The bead translation of these fields is confined to the
// backend implementation; callers never construct a message bead themselves.
type HandoffIntent struct {
	From        string
	To          string
	Subject     string
	Body        string
	ThreadID    string
	ExtraLabels []string
}

// ArchiveResult is one message's outcome in a batch [Provider.ArchiveMany] or
// [Provider.DeleteMany] call. Err is nil for a newly-archived/deleted message,
// [ErrAlreadyArchived] for an idempotent repeat, or a provider error.
type ArchiveResult struct {
	ID  string
	Err error
}

// DedupSender is an optional [Provider] capability: send-time suppression of
// duplicate notifications. Repeating notifiers (cooldown orders, maintenance
// loops) re-detect the same condition every interval; a provider implementing
// DedupSender lets them emit at most one live copy per notification stream
// instead of one message per interval. Suppression is best-effort, not a
// hard guarantee: the check-then-create is not atomic, so two concurrent
// senders of the same stream can race past each other and both create a
// message. The repeating notifiers this serves are single-goroutine loops,
// where the race does not arise. Repeating notifications can re-alert after
// archive. Retries of a single delivery can also match archived messages.
// Providers that cannot query their own message history simply don't implement
// the interface and callers fall back to Send.
type DedupSender interface {
	// SendDeduped creates a message unless a live (un-archived) message
	// with the same dedup key addressed to the same recipient already
	// exists. Key identifies the notification stream (callers embed
	// whatever distinguishes streams — order name, database, bead ID) and
	// is matched together with the recipient, so senders must pass the
	// same canonical recipient address on every send of a stream. When
	// suppressed it returns the pre-existing message and suppressed=true;
	// otherwise the newly created message, stamped with key under
	// [DedupKeyMetadataKey].
	SendDeduped(from, to, subject, body, key string) (msg Message, suppressed bool, err error)

	// SendDedupedIncludingArchived also suppresses a retry if the recipient
	// has already archived the message. Use a distinct key per delivery.
	SendDedupedIncludingArchived(from, to, subject, body, key string) (msg Message, suppressed bool, err error)
}

// FilingProvider persists a city API filing's key and request hash on the
// message itself. Lookup includes archived messages. The caller serializes
// lookup and creation across API processes serving the city.
type FilingProvider interface {
	LookupFiling(key, bodyHash string) (Message, bool, error)
	SendFiling(from, to, subject, body, key, bodyHash string) (Message, error)
}

// RedirectedReplier is an optional [Provider] capability: a reply that goes to
// someone other than the original's sender, for a sender that has ended and
// whose work another recipient has taken over. Callers fall back to Send, which
// starts a thread of its own.
type RedirectedReplier interface {
	// ReplyTo is [Provider.Reply] addressed to to: the reply inherits the
	// original's ThreadID and has ReplyTo set to its ID.
	ReplyTo(id, from, to, subject, body string) (Message, error)
}

// Provider is the internal interface for mail backends and the canonical
// domain seam for mail: every mail caller speaks mail.Message (and
// [HandoffIntent]) here, never a raw message bead. The translation between mail
// and storage rows is confined to each backend — for the built-in default that
// edge is beadmail.Provider, where a message becomes a Type="message" bead.
// Implementations include beadmail (built-in default backed by beads.Store) and
// exec (user-supplied script via fork/exec).
type Provider interface {
	// Send creates a message. Subject is the summary line, body is the
	// full content. Returns the created message with assigned ID.
	Send(from, to, subject, body string) (Message, error)

	// Inbox returns unread messages for the recipient.
	Inbox(recipient string) ([]Message, error)

	// Get retrieves a message by ID without marking it read.
	Get(id string) (Message, error)

	// Read retrieves a message by ID and marks it as read.
	// The message remains in the store (not closed).
	Read(id string) (Message, error)

	// MarkRead marks a message as read (adds "read" label).
	MarkRead(id string) error

	// MarkUnread marks a message as unread (removes "read" label).
	MarkUnread(id string) error

	// Archive removes a message from all views. Bead-backed implementations
	// close the message bead, which keeps the row for history while taking it
	// out of every mail view.
	Archive(id string) error

	// ArchiveMany archives a batch of messages in one round-trip where the
	// backend supports it, returning per-id results in input order.
	// Implementations MUST preserve per-id error reporting.
	ArchiveMany(ids []string) ([]ArchiveResult, error)

	// Delete is an alias for Archive.
	Delete(id string) error

	// DeleteMany deletes a batch of messages in one round-trip where the
	// backend supports it, returning per-id results in input order.
	// Implementations MUST preserve delete semantics and per-id error
	// reporting.
	DeleteMany(ids []string) ([]ArchiveResult, error)

	// Check returns unread messages without marking them read.
	Check(recipient string) ([]Message, error)

	// Reply creates a reply to an existing message. Inherits ThreadID
	// from the original, sets ReplyTo to the original's ID.
	Reply(id, from, subject, body string) (Message, error)

	// Thread returns all messages sharing a thread ID, ordered by time.
	// The id may be either the thread ID or any message ID in that thread.
	Thread(id string) ([]Message, error)

	// All returns all open messages (read and unread) for the recipient.
	All(recipient string) ([]Message, error)

	// Count returns (total, unread) message counts for a recipient.
	Count(recipient string) (total int, unread int, err error)
}

// MultiRecipientInboxer is an optional extension for providers that can return
// unread inbox messages for multiple recipients in one backend pass.
type MultiRecipientInboxer interface {
	InboxRecipients(recipients []string) ([]Message, error)
}
