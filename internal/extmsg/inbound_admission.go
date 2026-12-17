package extmsg

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
	_ "modernc.org/sqlite" // The same pure-Go SQLite driver used by the local bead store.
)

// InboundTurn owns the one fan-out admitted for a provider message. Only the
// receipt goes to disk. Message bodies remain in the existing transcript.
type InboundTurn struct {
	store                    *InboundReceiptStore
	root, city, conversation string
	status                   InboundReceiptStatus
	attempt                  string
	saved                    []byte
	previous, done           chan struct{}
}

// An unrouted attempt is positive evidence that no pane was touched. Route
// removes it before fan-out. Older receipts lack this proof and stay closed
// to replay. The marker is private to SQLite, never part of the wire type.
type storedInboundReceipt struct {
	InboundReceiptStatus
	Unrouted string `json:"unrouted,omitempty"`
	// After Route the token still identifies a live owner, but can no
	// longer authorize replay: a pane may already have received the paste.
	Routed string `json:"routed,omitempty"`
}

// A duplicate in this process must keep its original place in the queue,
// even across Server replacements. Overlapping processes arbitrate in save.
var liveInboundAttempts sync.Map // attempt token -> struct{}

// Admit commits the claim before starting any store or pane work. The unique
// key also arbitrates overlapping processes. Pending sends have no timeout.
func (s *InboundReceiptStore) Admit(root, city string, msg ExternalInboundMessage, sessions []string) (InboundReceiptStatus, *InboundTurn, error) {
	ref, err := validateConversationRef(msg.Conversation)
	if err != nil {
		return InboundReceiptStatus{}, nil, err
	}
	key := InboundMessageKey(ref, msg.ProviderMessageID)
	if key == "" {
		return InboundReceiptStatus{}, nil, fmt.Errorf("%w: provider_message_id required", ErrInvalidInput)
	}
	// Serialize registration, not the fan-out. Record FIFO position in the
	// same critical section as the claim so goroutine scheduling cannot invert it.
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	db, err := openInboundReceipts(root, false)
	if err != nil {
		return InboundReceiptStatus{}, nil, err
	}
	defer closeInboundReceipts(db)
	tx, err := db.Begin()
	if err != nil {
		return InboundReceiptStatus{}, nil, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit
	now := s.now().UTC()
	if _, err := tx.Exec("DELETE FROM receipt WHERE expires < ?", now.UnixNano()); err != nil {
		return InboundReceiptStatus{}, nil, err
	}
	hash := sha256.Sum256([]byte(key))
	prior, err := scanReceipt(tx.QueryRow("SELECT status FROM receipt WHERE city=? AND message=?", city, hash[:]), "")
	if err != nil {
		return InboundReceiptStatus{}, nil, err
	}
	if prior.State != InboundReceiptUnknown && !prior.retryable() {
		return prior.InboundReceiptStatus, nil, nil
	}
	st := InboundReceiptStatus{ReceiptID: prior.ReceiptID, State: InboundReceiptPending, BegunAt: now, SessionIDs: slices.Clone(sessions)}
	if st.ReceiptID == "" {
		st.ReceiptID = "ir-" + rand.Text()
	}
	attempt := rand.Text()
	data, err := json.Marshal(storedInboundReceipt{InboundReceiptStatus: st, Unrouted: attempt})
	if err != nil {
		return InboundReceiptStatus{}, nil, err
	}
	if _, err := tx.Exec(`INSERT INTO receipt(city,message,id,status) VALUES(?,?,?,?)
 ON CONFLICT(city,message) DO UPDATE SET status=excluded.status,expires=NULL`, city, hash[:], st.ReceiptID, data); err != nil {
		return InboundReceiptStatus{}, nil, err
	}
	liveInboundAttempts.Store(attempt, struct{}{})
	if err := tx.Commit(); err != nil {
		liveInboundAttempts.Delete(attempt)
		return InboundReceiptStatus{}, nil, err
	}

	conv := messageIndexKey(city, conversationLockKey(ref))
	if s.tails == nil {
		s.tails = make(map[string]chan struct{})
	}
	turn := &InboundTurn{
		store: s, root: root, city: city, conversation: conv, status: st,
		attempt: attempt, saved: data, previous: s.tails[conv], done: make(chan struct{}),
	}
	s.tails[conv] = turn.done
	return st, turn, nil
}

func (st storedInboundReceipt) live() bool {
	_, live := liveInboundAttempts.Load(cmp.Or(st.Unrouted, st.Routed))
	return live
}

func (st storedInboundReceipt) retryable() bool {
	if st.State == InboundReceiptPending {
		return st.Unrouted != "" && !st.live()
	}
	d := st.Delivery
	if d == nil {
		return false
	}
	// SummarizeInboundDelivery only reports partial when no member has a
	// whole or uncertain copy. Re-posting repairs the truncated reminder.
	return d.Status == InboundDeliveryPartial || (d.DeliveredBytes == 0 &&
		(d.Status == InboundDeliveryFailed || d.Status == InboundDeliveryHeld || d.Status == InboundDeliveryNoRoute))
}

// QueuedAt is the admission time, including time behind earlier turns.
func (t *InboundTurn) QueuedAt() time.Time { return t.status.BegunAt }

// Wait blocks only the background worker until earlier messages finish.
func (t *InboundTurn) Wait() {
	if t.previous != nil {
		<-t.previous
	}
}

// Finish releases the following turn and removes an idle conversation.
func (t *InboundTurn) Finish() {
	t.store.admissionMu.Lock()
	defer t.store.admissionMu.Unlock()
	liveInboundAttempts.Delete(t.attempt)
	close(t.done)
	if t.store.tails[t.conversation] == t.done {
		delete(t.store.tails, t.conversation)
	}
}

// Route replaces the admission snapshot with the actual fan-out targets.
// A write failure must abort delivery before any member touches a pane.
func (t *InboundTurn) Route(ids []string) error {
	t.status.SessionIDs = slices.Clone(ids)
	return t.save(sql.NullInt64{})
}

// Conclude publishes late confirmation under the original id. Runtime
// errors can include arbitrary text, so never write them into a receipt.
func (t *InboundTurn) Conclude(delivery InboundDelivery) error {
	d := cloneInboundDelivery(delivery)
	for i := range d.Members {
		d.Members[i].Error = ""
	}
	now := t.store.now().UTC()
	t.status.State = InboundReceiptConcluded
	t.status.ConcludedAt = &now
	t.status.Delivery = &d
	return t.save(sql.NullInt64{Int64: now.Add(inboundReceiptRetention).UnixNano(), Valid: true})
}

func (t *InboundTurn) save(expires sql.NullInt64) error {
	db, err := openInboundReceipts(t.root, false)
	if err != nil {
		return err
	}
	defer closeInboundReceipts(db)
	st := storedInboundReceipt{InboundReceiptStatus: t.status}
	if st.State == InboundReceiptPending {
		st.Routed = t.attempt
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	// A restart can reclaim an unrouted attempt while the old process is
	// still alive. Compare the exact prior bytes (including its unique token)
	// so only the winner can cross Route or publish a conclusion.
	result, err := db.Exec("UPDATE receipt SET status=?,expires=? WHERE city=? AND id=? AND expires IS NULL AND status=?", data, expires, t.city, t.status.ReceiptID, t.saved)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("inbound receipt %q is no longer pending for this attempt", t.status.ReceiptID)
	}
	t.saved = data
	return nil
}

// ReadReceipt looks up a retained receipt by message key or receipt id.
// Neither lookup resolves membership or probes a runtime.
func (s *InboundReceiptStore) ReadReceipt(root, city, key, id string) (InboundReceiptStatus, error) {
	db, err := openInboundReceipts(root, true)
	if errors.Is(err, os.ErrNotExist) {
		return InboundReceiptStatus{ReceiptID: id, State: InboundReceiptUnknown}, nil
	}
	if err != nil {
		return InboundReceiptStatus{}, err
	}
	defer closeInboundReceipts(db)
	// Hold the SQLite read lock through the liveness check. Otherwise
	// Conclude and Finish could retire a token just after we read pending.
	tx, err := db.Begin()
	if err != nil {
		return InboundReceiptStatus{}, err
	}
	defer tx.Rollback() //nolint:errcheck // read-only transaction
	now := s.now().UnixNano()
	var row *sql.Row
	if key != "" {
		hash := sha256.Sum256([]byte(key))
		row = tx.QueryRow("SELECT status FROM receipt WHERE city=? AND message=? AND (expires IS NULL OR expires>=?)", city, hash[:], now)
		id = ""
	} else {
		row = tx.QueryRow("SELECT status FROM receipt WHERE city=? AND id=? AND (expires IS NULL OR expires>=?)", city, id, now)
	}
	st, err := scanReceipt(row, id)
	if err == nil && st.State == InboundReceiptPending && !st.live() {
		return InboundReceiptStatus{ReceiptID: st.ReceiptID, State: InboundReceiptUnknown}, nil
	}
	return st.InboundReceiptStatus, err
}

func scanReceipt(row *sql.Row, id string) (storedInboundReceipt, error) {
	var st storedInboundReceipt
	var data []byte
	if err := row.Scan(&data); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			st.ReceiptID, st.State = id, InboundReceiptUnknown
			return st, nil
		}
		return st, err
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return st, fmt.Errorf("decode inbound receipt: %w", err)
	}
	return st, nil
}

func closeInboundReceipts(db *sql.DB) {
	// A completed transaction remains authoritative even if closing the
	// connection fails. Reporting it as unclaimed would invite a retry.
	if err := db.Close(); err != nil {
		log.Printf("extmsg: closing inbound receipts: %v", err)
	}
}

func openInboundReceipts(root string, readOnly bool) (*sql.DB, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("missing city path for inbound receipts")
	}
	dir := citylayout.RuntimePath(root, "extmsg")
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, "inbound.sqlite"), RawQuery: "_pragma=busy_timeout(2000)"}
	if readOnly {
		if _, err := os.Stat(u.Path); err != nil {
			return nil, err
		}
		u.RawQuery += "&mode=ro"
		return sql.Open("sqlite", u.String())
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create inbound receipt directory: %w", err)
	}
	u.RawQuery += "&_txlock=immediate&_pragma=synchronous(FULL)"
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS receipt (
 city TEXT NOT NULL, message BLOB NOT NULL, id TEXT NOT NULL, status BLOB NOT NULL,
 expires INTEGER, PRIMARY KEY(city,message), UNIQUE(city,id));
 CREATE INDEX IF NOT EXISTS receipt_expiry ON receipt(expires)`); err != nil {
		closeInboundReceipts(db)
		return nil, fmt.Errorf("open inbound receipts: %w", err)
	}
	return db, nil
}
