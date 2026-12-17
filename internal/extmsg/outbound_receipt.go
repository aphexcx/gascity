package extmsg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"

	"github.com/gastownhall/gascity/internal/beads"
)

// Keep the reservation in the city's messaging store. A client disconnect,
// a new Server, or a lost response must not turn an attempted send into a
// fresh one. Only the digest of the key and request need to be persisted.
type outboundReceipts struct {
	store beads.Store

	mu        sync.Mutex
	active    int
	onDrained func()
}

// RetireOutbound stops new keyed sends on this generation of services and
// calls onDrained once all outstanding sends have settled. The store owner
// calls this once when replacing the handle. Reload never waits for network I/O.
func (s *Services) RetireOutbound(onDrained func()) {
	if s == nil || s.outbound == nil {
		onDrained()
		return
	}
	r := s.outbound
	r.mu.Lock()
	r.onDrained = onDrained
	idle := r.active == 0
	r.mu.Unlock()
	if idle {
		onDrained()
	}
}

func (s *outboundReceipts) acquire() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onDrained != nil {
		return false
	}
	s.active++
	return true
}

func (s *outboundReceipts) release() {
	s.mu.Lock()
	s.active--
	idle, onDrained := s.active == 0, s.onDrained
	s.mu.Unlock()
	if idle && onDrained != nil {
		onDrained()
	}
}

// Reload can open another handle on the same store. Serialize by the stable
// receipt label across handles, even if two cities happen to use the same
// session and key. Entries disappear when the last waiter leaves.
var outboundReservationLocks = newBindingLockPool()

func unknownPublish(ref ConversationRef, key string) *PublishReceipt {
	return &PublishReceipt{Conversation: ref, FailureKind: PublishFailureUnknown, IdempotencyKey: key}
}

func outboundLabel(sessionID, key string) string {
	return "extmsg:outbound:v1:" + hashJoin(sessionID, key)
}

// OutboundReceipt looks up one session's send without resolving a binding,
// invoking an adapter or reading the transcript. Absence is not a refusal.
func (s Services) OutboundReceipt(sessionID, key string) (*PublishReceipt, error) {
	if s.outbound == nil {
		return nil, ErrOutboundStore
	}
	_, receipt, err := s.outbound.lookup(outboundLabel(sessionID, key), key)
	return receipt, err
}

func (s *outboundReceipts) lookup(label, key string) (beads.Bead, *PublishReceipt, error) {
	rows, err := s.store.List(beads.ListQuery{Label: label, Live: true, IncludeClosed: true, SkipDependencies: true})
	if err != nil {
		return beads.Bead{}, nil, fmt.Errorf("looking up outbound receipt: %w", err)
	}
	if len(rows) == 0 {
		return beads.Bead{}, unknownPublish(ConversationRef{}, key), nil
	}
	if len(rows) != 1 || !hasLabel(rows[0], "gc:extmsg-outbound") {
		return beads.Bead{}, nil, fmt.Errorf("%w: ambiguous outbound receipt", ErrInvariantViolation)
	}
	row := rows[0]
	receipt := unknownPublish(ConversationRef{}, key)
	if raw := row.Metadata["receipt"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), receipt); err != nil {
			return beads.Bead{}, nil, fmt.Errorf("decoding outbound receipt %s: %w", row.ID, err)
		}
	}
	return row, receipt, nil
}

// reserve serializes the decision, never the network call. A missing receipt
// on an existing reservation covers both in-flight sends and crashes after
// dispatch. Only a definitive refusal permits another attempt.
func (s *outboundReceipts) reserve(ctx context.Context, req PublishRequest) (id string, replay *PublishReceipt, err error) {
	if s == nil {
		return "", nil, ErrOutboundStore
	}
	label := outboundLabel(req.SessionID, req.IdempotencyKey)
	body, err := json.Marshal(req)
	if err != nil {
		return "", nil, fmt.Errorf("encoding outbound request: %w", err)
	}
	digest := hashJoin(string(body))
	err = withLockKey(ctx, outboundReservationLocks, label, func() error {
		row, prior, err := s.lookup(label, req.IdempotencyKey)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrOutboundStore, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if row.ID != "" {
			if row.Metadata["request_hash"] != digest {
				return errors.New("outbound idempotency key reused with different request")
			}
			if prior.Delivered == nil || prior.Accepted() {
				replay = prior
				return nil
			}
			id = row.ID
			if err := s.store.SetMetadata(id, "receipt", ""); err != nil {
				return fmt.Errorf("%w: claiming outbound retry: %w", ErrOutboundStore, err)
			}
			return nil
		}
		// Like transcript entries, receipts are durable history and must
		// stay out of the work queue.
		row, err = s.store.Create(beads.Bead{
			Type:     "event",
			Title:    "Outbound message receipt",
			Labels:   []string{"gc:extmsg-outbound", label},
			Metadata: map[string]string{"request_hash": digest},
		})
		if err != nil {
			return fmt.Errorf("%w: creating outbound reservation: %w", ErrOutboundStore, err)
		}
		if row.ID == "" {
			return fmt.Errorf("%w: outbound reservation has no ID", ErrOutboundStore)
		}
		id = row.ID
		return nil
	})
	return id, replay, err
}

// A failed write leaves the reservation unknown. Preserve the adapter's
// answer for the original caller even if settlement storage is unavailable.
func (s *outboundReceipts) finish(id string, receipt PublishReceipt) {
	receipt.IdempotencyKey = ""
	raw, err := json.Marshal(receipt)
	if err == nil {
		err = s.store.SetMetadata(id, "receipt", string(raw))
	}
	if err != nil {
		log.Printf("extmsg: recording outbound receipt %s: %v", id, err)
	}
}
