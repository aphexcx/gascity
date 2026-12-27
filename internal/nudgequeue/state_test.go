package nudgequeue

import (
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/clock"
)

func TestReservationCleanupSurvivesSharedWithdrawal(t *testing.T) {
	t.Run("whole batch revokes recovery", func(t *testing.T) {
		for _, ids := range [][]string{{"a"}, {"a", "b"}} {
			dir := t.TempDir()
			if err := WithState(dir, func(state *State) error {
				for _, id := range ids {
					state.Pending = append(state.Pending, Item{ID: id, SessionName: "session", ReservationID: "batch", LastAttemptAt: time.Unix(1, 0)})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := WithdrawWaitNudges(nil, dir, ids); err != nil {
				t.Fatal(err)
			}
			if invalid, err := ReservationInvalidated(dir, "session", "batch"); err != nil || !invalid {
				t.Fatalf("whole batch remained recoverable: ids=%v invalid=%v err=%v", ids, invalid, err)
			}
			state, err := LoadState(dir)
			if err != nil || len(state.ReservationReleases) != 1 || !state.ReservationReleases[0].RetireReceipt {
				t.Fatalf("ended owner retained its receipt: state=%+v err=%v", state, err)
			}
		}
	})
	dir := t.TempDir()
	if err := WithState(dir, func(state *State) error {
		for _, id := range []string{"a", "b"} {
			state.Pending = append(state.Pending, Item{ID: id, SessionName: "session", ReservationID: "batch", LastAttemptAt: time.Unix(1, 0)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := WithdrawWaitNudges(nil, dir, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(dir)
	if err != nil || len(state.ReservationReleases) != 1 || !state.ReservationReleases[0].Invalidate {
		t.Fatalf("partial withdrawal lost cleanup intent: state=%+v err=%v", state, err)
	}
	first := state.ReservationReleases[0]
	if first.RetireReceipt {
		t.Fatal("partial withdrawal would erase the survivors' receipt")
	}
	if invalid, err := ReservationInvalidated(dir, "session", "batch"); err != nil || !invalid {
		t.Fatalf("recovery allowed before cleanup: invalid=%v err=%v", invalid, err)
	}
	if err := WithdrawWaitNudges(nil, dir, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	if err := AcknowledgeReservationReleases(dir, []ReservationRelease{first}); err != nil {
		t.Fatal(err)
	}
	state, err = LoadState(dir)
	if err != nil || len(state.ReservationReleases) != 1 || !state.ReservationReleases[0].Invalidate || state.ReservationReleases[0].Generation == first.Generation {
		t.Fatalf("stale acknowledgement erased newer invalidation: state=%+v err=%v", state, err)
	}
	if err := AcknowledgeReservationReleases(dir, state.ReservationReleases); err != nil {
		t.Fatal(err)
	}
	if invalid, err := ReservationInvalidated(dir, "session", "batch"); err != nil || invalid {
		t.Fatalf("successful cleanup not acknowledged: invalid=%v err=%v", invalid, err)
	}
}

func TestClaimDueBatchKeepsRetryPayloadStable(t *testing.T) {
	t.Run("partial retry retains attempted identity", func(t *testing.T) {
		original := DeliveryIdentity([]Item{{ID: "a"}, {ID: "b"}})
		state := State{Pending: []Item{{ID: "b", ReservationID: original, LastAttemptAt: time.Unix(1, 0)}}}
		claimed := ClaimDueBatch(&state, time.Unix(100, 0), time.Minute, func(Item) bool { return true })
		if len(claimed) != 1 || claimed[0].ReservationID != original || DeliveryIdentity(claimed) != original {
			t.Fatalf("partial batch lost attempted identity: %+v", claimed)
		}
	})
	t.Run("delivery identity", func(t *testing.T) {
		a := []Item{{ID: "a", Message: "same"}, {ID: "b", Message: "same"}}
		b := []Item{a[1], a[0]}
		if DeliveryIdentity(a) != DeliveryIdentity(b) || DeliveryIdentity(a) == DeliveryIdentity(a[:1]) {
			t.Fatal("batch identity must be stable across order and distinct from a single item")
		}
		if DeliveryIdentity(a[:1]) != "a" || DeliveryIdentity(nil) != "" {
			t.Fatal("single-item delivery must retain its original identity")
		}
	})
	now := time.Unix(100, 0)
	old := now.Add(-time.Second)
	future := now.Add(time.Minute)
	match := func(item Item) bool { return item.Agent == "target" }
	for _, tt := range []struct {
		name  string
		state State
		want  []string
	}{
		{"retry excludes arrivals", State{Pending: []Item{
			{ID: "new", Agent: "target"},
			{ID: "b", Agent: "target", LastAttemptAt: old},
			{ID: "a", Agent: "target", LastAttemptAt: old},
		}}, []string{"a", "b"}},
		{"retry backoff blocks arrivals", State{Pending: []Item{
			{ID: "new", Agent: "target"},
			{ID: "a", Agent: "target", LastAttemptAt: old, DeliverAfter: future},
		}}, nil},
		{"inflight blocks arrivals", State{Pending: []Item{{ID: "new", Agent: "target"}}, InFlight: []Item{{ID: "a", Agent: "target"}}}, nil},
		{"other target does not block", State{Pending: []Item{{ID: "new", Agent: "target"}}, InFlight: []Item{{ID: "other", Agent: "other"}}}, []string{"new"}},
		{"fresh order ignores due time", State{Pending: []Item{
			{ID: "later", Agent: "target", CreatedAt: now},
			{ID: "earlier", Agent: "target", CreatedAt: old, DeliverAfter: now},
			{ID: "future", Agent: "target", DeliverAfter: future},
		}}, []string{"earlier", "later"}},
		{"oldest retry first", State{Pending: []Item{
			{ID: "later", Agent: "target", LastAttemptAt: now},
			{ID: "earlier", Agent: "target", LastAttemptAt: old},
		}}, []string{"earlier"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := len(tt.state.Pending) + len(tt.state.InFlight)
			claimed := ClaimDueBatch(&tt.state, now, time.Minute, match)
			var ids []string
			for _, item := range claimed {
				ids = append(ids, item.ID)
				if !item.ClaimedAt.Equal(now) || !item.LeaseUntil.Equal(future) {
					t.Fatalf("claim did not acquire lease: %+v", item)
				}
			}
			if !slices.Equal(ids, tt.want) || len(tt.state.Pending)+len(tt.state.InFlight) != before {
				t.Fatalf("claimed=%v want=%v; state=%+v", ids, tt.want, tt.state)
			}
		})
	}
}

// TestClaimFreshBatchLeavesAttemptedItemsAlone pins the claim of a consumer
// that hands text over without reading the pane (the text drains). An item
// that carries a delivery attempt may have its text in the pane already, so
// such a consumer claims nothing while one is pending for its target: neither
// that item, due or in backoff, nor a fresh item waiting behind it. Other
// targets' attempted items do not hold it, and with none pending it claims
// what ClaimDueBatch claims.
func TestClaimFreshBatchLeavesAttemptedItemsAlone(t *testing.T) {
	now := time.Unix(100, 0)
	old := now.Add(-time.Second)
	future := now.Add(time.Minute)
	match := func(item Item) bool { return item.Agent == "target" }
	for _, tt := range []struct {
		name  string
		state State
		want  []string
	}{
		{"attempted item that is due", State{Pending: []Item{
			{ID: "attempted", Agent: "target", LastAttemptAt: old},
		}}, nil},
		{"attempted item in backoff", State{Pending: []Item{
			{ID: "attempted", Agent: "target", LastAttemptAt: old, DeliverAfter: future},
		}}, nil},
		{"fresh item behind an attempted one", State{Pending: []Item{
			{ID: "attempted", Agent: "target", LastAttemptAt: old, CreatedAt: now},
			{ID: "fresh", Agent: "target", CreatedAt: old},
		}}, nil},
		{"another target's attempted item", State{Pending: []Item{
			{ID: "theirs", Agent: "other", LastAttemptAt: old},
			{ID: "fresh", Agent: "target"},
		}}, []string{"fresh"}},
		{"fresh items only", State{Pending: []Item{
			{ID: "later", Agent: "target", CreatedAt: now},
			{ID: "earlier", Agent: "target", CreatedAt: old},
			{ID: "future", Agent: "target", DeliverAfter: future},
		}}, []string{"earlier", "later"}},
		{"item in flight", State{
			Pending:  []Item{{ID: "fresh", Agent: "target"}},
			InFlight: []Item{{ID: "claimed", Agent: "target", LastAttemptAt: old}},
		}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := append([]Item(nil), tt.state.Pending...)
			inFlight := len(tt.state.InFlight)
			claimed := ClaimFreshBatch(&tt.state, now, time.Minute, match)
			var ids []string
			for _, item := range claimed {
				ids = append(ids, item.ID)
			}
			if !slices.Equal(ids, tt.want) {
				t.Fatalf("claimed=%v want=%v; state=%+v", ids, tt.want, tt.state)
			}
			if tt.want == nil && (!slices.Equal(tt.state.Pending, before) || len(tt.state.InFlight) != inFlight) {
				t.Fatalf("a claim of nothing changed the queue: pending=%+v (was %+v) inFlight=%+v", tt.state.Pending, before, tt.state.InFlight)
			}
		})
	}
}

// TestClaimFreshBatchLeavesNoAttemptStamp pins that the text drains' claim
// stamps no delivery attempt: the consumer pastes nothing, so a claim it never
// acknowledged (a hook stopped at its timeout) must not make the item look
// like one a tmux delivery was attempted for. Once the lease is back, the
// next such claim takes the item again. A first attempt recorded earlier by a
// deferral that typed nothing is kept.
func TestClaimFreshBatchLeavesNoAttemptStamp(t *testing.T) {
	now := time.Unix(100, 0)
	deferred := now.Add(-time.Hour)
	match := func(item Item) bool { return item.Agent == "target" }
	state := State{Pending: []Item{
		{ID: "fresh", Agent: "target", CreatedAt: now},
		{ID: "deferred-once", Agent: "target", CreatedAt: now.Add(time.Second), FirstAttemptAt: deferred},
	}}

	claimed := ClaimFreshBatch(&state, now, time.Minute, match)
	if len(claimed) != 2 || len(state.InFlight) != 2 || len(state.Pending) != 0 {
		t.Fatalf("claimed=%+v inFlight=%+v pending=%+v, want both items claimed", claimed, state.InFlight, state.Pending)
	}
	for _, items := range [][]Item{claimed, state.InFlight} {
		for _, item := range items {
			want := time.Time{}
			if item.ID == "deferred-once" {
				want = deferred
			}
			if !item.LastAttemptAt.IsZero() || !item.FirstAttemptAt.Equal(want) {
				t.Fatalf("item %s: first attempt %v, last attempt %v, want first %v and no last attempt", item.ID, item.FirstAttemptAt, item.LastAttemptAt, want)
			}
			if item.ClaimedAt.IsZero() || item.LeaseUntil.IsZero() || item.ReservationID == "" {
				t.Fatalf("item %s is not leased: %+v", item.ID, item)
			}
		}
	}

	// The claim is never acknowledged and its lease runs out: the items go
	// back to pending as they are, and the next claim takes them again.
	for _, item := range state.InFlight {
		item.ClaimedAt, item.LeaseUntil = time.Time{}, time.Time{}
		state.Pending = append(state.Pending, item)
	}
	state.InFlight = nil
	if again := ClaimFreshBatch(&state, now.Add(time.Hour), time.Minute, match); len(again) != 2 {
		t.Fatalf("second claim = %+v, want the two items handed out again", again)
	}

	// The poller's claim does stamp, and that stamp holds the text drains off.
	state = State{Pending: []Item{{ID: "fresh", Agent: "target"}}}
	if got := ClaimDueBatch(&state, now, time.Minute, match); len(got) != 1 || got[0].LastAttemptAt.IsZero() {
		t.Fatalf("ClaimDueBatch = %+v, want one stamped item", got)
	}
	state.Pending, state.InFlight = state.InFlight, nil
	if got := ClaimFreshBatch(&state, now.Add(time.Hour), time.Minute, match); got != nil {
		t.Fatalf("ClaimFreshBatch after a poller's claim = %+v, want nothing", got)
	}
}

// TestWithState_TimesOutInsteadOfBlockingForever guards ga-2kzci3 FR1/FR2:
// WithState itself -- not just the withStateBounded helper it wraps -- must
// give a caller that cannot acquire the queue lock within its default budget
// a clear, actionable error, never an unbounded hang. The bound was
// specified to live inside WithState, since every production caller goes
// through it directly, not sit beside it as dead code only a test exercises.
func TestWithState_TimesOutInsteadOfBlockingForever(t *testing.T) {
	cityPath := t.TempDir()

	if err := WithState(cityPath, func(state *State) error {
		state.Pending = append(state.Pending, Item{ID: "seed"})
		return nil
	}); err != nil {
		t.Fatalf("seed queue state: %v", err)
	}

	lockFile, err := os.OpenFile(LockPath(cityPath), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer lockFile.Close() //nolint:errcheck
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatalf("hold queue lock: %v", err)
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) //nolint:errcheck

	done := make(chan error, 1)
	go func() {
		done <- WithState(cityPath, func(_ *State) error {
			t.Error("WithState invoked fn after failing to acquire the lock")
			return nil
		})
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("WithState returned nil error while queue lock was held; want a timeout error")
		}
		lower := strings.ToLower(err.Error())
		mentionsLock := strings.Contains(lower, "lock")
		mentionsTimeout := strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out")
		if !mentionsLock || !mentionsTimeout {
			t.Fatalf("WithState error = %q, want a descriptive lock-timeout error (mentioning lock + timeout)", err)
		}
	case <-time.After(DefaultLockWait + 2*time.Second):
		t.Fatal("WithState blocked far past its default wait timeout while the queue lock was held (unbounded wait regression)")
	}
}

// TestWithStateBounded_TimesOutInsteadOfBlockingForever guards ga-2kzci3 FR1/FR2:
// a caller that cannot acquire the queue lock within its budget must get a
// clear, actionable error, never an unbounded hang.
func TestWithStateBounded_TimesOutInsteadOfBlockingForever(t *testing.T) {
	cityPath := t.TempDir()

	if err := WithState(cityPath, func(state *State) error {
		state.Pending = append(state.Pending, Item{ID: "seed"})
		return nil
	}); err != nil {
		t.Fatalf("seed queue state: %v", err)
	}

	lockFile, err := os.OpenFile(LockPath(cityPath), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer lockFile.Close() //nolint:errcheck
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatalf("hold queue lock: %v", err)
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) //nolint:errcheck

	const waitTimeout = 150 * time.Millisecond
	done := make(chan error, 1)
	var called bool
	var mu sync.Mutex
	go func() {
		done <- withStateBounded(cityPath, waitTimeout, clock.Real{}, func(_ *State) error {
			mu.Lock()
			called = true
			mu.Unlock()
			return nil
		})
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("withStateBounded returned nil error while queue lock was held; want a timeout error")
		}
		lower := strings.ToLower(err.Error())
		mentionsLock := strings.Contains(lower, "lock")
		mentionsTimeout := strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out")
		if !mentionsLock || !mentionsTimeout {
			t.Fatalf("withStateBounded error = %q, want a descriptive lock-timeout error (mentioning lock + timeout)", err)
		}
		mu.Lock()
		gotCalled := called
		mu.Unlock()
		if gotCalled {
			t.Fatal("withStateBounded invoked fn after failing to acquire the lock")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("withStateBounded blocked far past its wait timeout while the queue lock was held (unbounded wait regression)")
	}
}

func TestLoadQueueOnlySkipsHoldsFile(t *testing.T) {
	cityPath := t.TempDir()
	now := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	if err := WithState(cityPath, func(state *State) error {
		state.Pending = append(state.Pending, Item{
			ID:           "n-1",
			Agent:        "worker",
			Source:       "session",
			Message:      "hello",
			CreatedAt:    now,
			DeliverAfter: now,
			ExpiresAt:    now.Add(time.Hour),
		})
		return nil
	}); err != nil {
		t.Fatalf("WithState: %v", err)
	}
	if err := os.WriteFile(holdPath(cityPath), []byte("{corrupt holds"), 0o600); err != nil {
		t.Fatalf("WriteFile(holds): %v", err)
	}

	if _, err := LoadState(cityPath); err == nil {
		t.Fatal("LoadState succeeded on corrupt holds.json, want error")
	}
	state, err := LoadQueueOnly(cityPath)
	if err != nil {
		t.Fatalf("LoadQueueOnly failed despite valid state.json: %v", err)
	}
	if len(state.Pending) != 1 || state.Pending[0].ID != "n-1" {
		t.Fatalf("LoadQueueOnly pending = %+v, want [n-1]", state.Pending)
	}
}

// TestWithStateWaitNamesALockTimeout pins what a caller needs to try a lost
// change again: the wait it asked for, a lock timeout it can tell from every
// other failure, and that nothing ran.
func TestWithStateWaitNamesALockTimeout(t *testing.T) {
	cityPath := t.TempDir()
	if err := WithState(cityPath, func(*State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	holder, err := os.OpenFile(LockPath(cityPath), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close() //nolint:errcheck
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ran := false
	change := func(*State) error { ran = true; return nil }

	err = WithStateWait(cityPath, 20*time.Millisecond, change)
	if !errors.Is(err, ErrLockTimeout) || err.Error() != "locking nudge queue: timed out waiting 20ms for lock" || ran {
		t.Fatalf("held lock: err=%v ran=%t, want a named timeout after 20ms and no change", err, ran)
	}
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := WithStateWait(cityPath, 20*time.Millisecond, change); err != nil || !ran {
		t.Fatalf("free lock: err=%v ran=%t", err, ran)
	}
	if err := WithStateWait(cityPath, 20*time.Millisecond, func(*State) error { return errors.New("refused") }); errors.Is(err, ErrLockTimeout) {
		t.Fatalf("a change that fails under the lock reads as a lock timeout: %v", err)
	}
}
