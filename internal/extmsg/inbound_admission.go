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
	"maps"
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
	// Target is the session the conversation is bound to, when there is one.
	// Set it before Route, which lists it first.
	Target string

	// mu guards what the members' deliveries change side by side.
	mu    sync.Mutex
	saved []byte
	// places has the queues this message stands in: its conversation's until
	// Route, then one for each routed session.
	places map[string]inboundPlace
	// waiting has the routed sessions that cannot have any of the message yet:
	// an earlier one is ahead of it, or the last try typed nothing.
	waiting map[string]bool
	// settled has the outcome of each member that is done with the message.
	settled map[string]InboundDeliveryMember
}

// inboundPlace is a message's place in a queue. previous is nil at its head.
type inboundPlace struct{ previous, done chan struct{} }

// An unrouted attempt is positive evidence that no pane was touched. Route
// removes it before fan-out, unless none of its sessions can have the line yet.
// Older receipts lack this proof and stay closed to replay. The marker is
// private to SQLite, never part of the wire type.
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

	turn := &InboundTurn{
		store: s, root: root, city: city, conversation: messageIndexKey(city, conversationLockKey(ref)), status: st,
		attempt: attempt, saved: data, places: make(map[string]inboundPlace), waiting: make(map[string]bool),
		settled: make(map[string]InboundDeliveryMember),
	}
	turn.join(turn.conversation)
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

// join takes the last place of a queue. It needs the store's admissionMu.
func (t *InboundTurn) join(queue string) (free bool) {
	if t.store.tails == nil {
		t.store.tails = make(map[string]chan struct{})
	}
	place := inboundPlace{previous: t.store.tails[queue], done: make(chan struct{})}
	t.places[queue], t.store.tails[queue] = place, place.done
	return place.previous == nil
}

// leave lets the next message of a queue in and removes an idle queue. It needs
// the store's admissionMu.
func (t *InboundTurn) leave(queue string) {
	place, ok := t.places[queue]
	if !ok {
		return
	}
	delete(t.places, queue)
	close(place.done)
	if t.store.tails[queue] == place.done {
		delete(t.store.tails, queue)
	}
}

// memberQueue names the queue of the conversation's messages for one session.
func (t *InboundTurn) memberQueue(sessionID string) string {
	return t.conversation + "\x00" + sessionID
}

// Wait blocks only the background worker until earlier messages are routed.
func (t *InboundTurn) Wait() { t.waitIn(t.conversation) }

func (t *InboundTurn) waitIn(queue string) {
	t.store.admissionMu.Lock()
	previous := t.places[queue].previous
	t.store.admissionMu.Unlock()
	if previous != nil {
		<-previous
	}
}

// Finish releases every queue the message still stands in.
func (t *InboundTurn) Finish() {
	t.store.admissionMu.Lock()
	defer t.store.admissionMu.Unlock()
	liveInboundAttempts.Delete(t.attempt)
	for queue := range t.places {
		t.leave(queue)
	}
}

// Route replaces the admission snapshot with the actual fan-out targets.
// A write failure must abort delivery before any member touches a pane.
//
// The message takes its place in the queue of each session, and the next one of
// the conversation may follow: a session that takes no input holds back its own
// messages, not those of the other members.
func (t *InboundTurn) Route(ids []string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.store.admissionMu.Lock()
	for _, id := range ids {
		if !t.join(t.memberQueue(id)) {
			t.waiting[id] = true
		}
	}
	t.store.admissionMu.Unlock()
	t.status.SessionIDs = slices.Clone(ids)
	// A pending answer names the first one as the message's target.
	if i := slices.Index(ids, t.Target); i > 0 {
		t.status.SessionIDs[0], t.status.SessionIDs[i] = ids[i], ids[0]
	}
	if err := t.save(sql.NullInt64{}); err != nil {
		return err
	}
	t.store.admissionMu.Lock()
	defer t.store.admissionMu.Unlock()
	t.leave(t.conversation)
	return nil
}

// Enter comes before each try for a routed session. It waits until the
// conversation's earlier messages are done with that session. As with Route, a
// write failure must abort the delivery: another process may own the line.
func (t *InboundTurn) Enter(sessionID string) error {
	t.waitIn(t.memberQueue(sessionID))
	t.mu.Lock()
	defer t.mu.Unlock()
	untouched := t.untouched()
	delete(t.waiting, sessionID)
	if !untouched {
		return nil
	}
	return t.save(sql.NullInt64{})
}

// Refused records that the last try for a routed session typed nothing and
// that the line waits for another.
func (t *InboundTurn) Refused(sessionID string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.waiting[sessionID] = true
	return t.saveUntouched()
}

// Settle records the outcome of a member that is done with the message, while
// others may still wait for up to two minutes.
func (t *InboundTurn) Settle(m InboundDeliveryMember) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.settled[m.SessionID] = m
	return t.saveUntouched()
}

// Settled returns the outcomes recorded so far by session. The receipt on disk
// has none of them before Conclude.
func (t *InboundTurn) Settled() map[string]InboundDeliveryMember {
	t.mu.Lock()
	defer t.mu.Unlock()
	return maps.Clone(t.settled)
}

// saveUntouched marks the receipt once no pane can have the message: should
// this process end now, the receipt lets the sender's next post through, as
// before Route. It needs t.mu.
func (t *InboundTurn) saveUntouched() error {
	if !t.untouched() {
		return nil
	}
	return t.save(sql.NullInt64{})
}

// Leave lets the conversation's next message for a routed session in.
func (t *InboundTurn) Leave(sessionID string) {
	t.store.admissionMu.Lock()
	defer t.store.admissionMu.Unlock()
	t.leave(t.memberQueue(sessionID))
}

// untouched reports that no routed session can have any of the message: some
// wait, and each of the others ended with nothing of it.
func (t *InboundTurn) untouched() bool {
	return len(t.waiting) > 0 && !slices.ContainsFunc(t.status.SessionIDs, func(id string) bool {
		m := t.settled[id]
		empty := m.DeliveredBytes == 0 && (m.Status == InboundDeliveryFailed || m.Status == InboundDeliveryHeld)
		return !t.waiting[id] && !empty
	})
}

// Conclude publishes late confirmation under the original id. Runtime
// errors can include arbitrary text, so never write them into a receipt.
func (t *InboundTurn) Conclude(delivery InboundDelivery) error {
	d := cloneInboundDelivery(delivery)
	for i := range d.Members {
		d.Members[i].Error = ""
	}
	now := t.store.now().UTC()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.status.State = InboundReceiptConcluded
	t.status.ConcludedAt = &now
	t.status.Delivery = &d
	return t.save(sql.NullInt64{Int64: now.Add(inboundReceiptRetention).UnixNano(), Valid: true})
}

// save needs t.mu.
func (t *InboundTurn) save(expires sql.NullInt64) error {
	db, err := openInboundReceipts(t.root, false)
	if err != nil {
		return err
	}
	defer closeInboundReceipts(db)
	st := storedInboundReceipt{InboundReceiptStatus: t.status}
	if st.State == InboundReceiptPending {
		if t.untouched() {
			st.Unrouted = t.attempt
		} else {
			st.Routed = t.attempt
		}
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
