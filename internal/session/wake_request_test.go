package session

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

type writeCountingStore struct {
	beads.Store
	metaBatchWrites int
	metaWrites      int
	updateWrites    int
	closeWrites     int
}

func (s *writeCountingStore) SetMetadata(id, key, value string) error {
	s.metaWrites++
	return s.Store.SetMetadata(id, key, value)
}

func (s *writeCountingStore) SetMetadataBatch(id string, kvs map[string]string) error {
	s.metaBatchWrites++
	return s.Store.SetMetadataBatch(id, kvs)
}

func (s *writeCountingStore) Update(id string, opts beads.UpdateOpts) error {
	s.updateWrites++
	return s.Store.Update(id, opts)
}

func (s *writeCountingStore) Close(id string) error {
	s.closeWrites++
	return s.Store.Close(id)
}

func (s *writeCountingStore) totalWrites() int {
	return s.metaBatchWrites + s.metaWrites + s.updateWrites + s.closeWrites
}

func wakeTestSessionBead(id string, status string, meta map[string]string) beads.Bead {
	base := map[string]string{
		"template":     "rig/worker",
		"alias":        "rig/worker",
		"session_name": id,
		"state":        "asleep",
	}
	for k, v := range meta {
		base[k] = v
	}
	return beads.Bead{
		ID:       id,
		Title:    "session " + id,
		Type:     "session",
		Status:   status,
		Labels:   []string{"gc:session"},
		Metadata: base,
	}
}

func TestRequestWakeOnlyRecordsOnceWhenRunTwice(t *testing.T) {
	t1 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(45 * time.Second)

	initial := wakeTestSessionBead("sess-asleep", "open", map[string]string{
		"state":         "asleep",
		"sleep_reason":  "drained",
		"slept_at":      "2026-12-09T09:00:00Z",
		"wake_attempts": "2",
		"churn_count":   "1",
		"sleep_intent":  "idle",
	})
	beforeMeta := maps.Clone(initial.Metadata)

	mem := beads.NewMemStoreFrom(0, []beads.Bead{initial}, nil)
	counting := &writeCountingStore{Store: mem}
	store := NewStore(beads.SessionStore{Store: counting})

	res1, err := store.RequestWakeOnly("sess-asleep", t1)
	if err != nil {
		t.Fatalf("first RequestWakeOnly: %v", err)
	}
	if !res1.Recorded || res1.AlreadyRequested || res1.SkippedReason != "" {
		t.Fatalf("first result = %+v, want Recorded=true, AlreadyRequested=false, SkippedReason empty", res1)
	}
	if got := counting.totalWrites(); got != 1 {
		t.Fatalf("write count after first call = %d, want 1", got)
	}

	after1, err := mem.Get("sess-asleep")
	if err != nil {
		t.Fatalf("Get after first call: %v", err)
	}
	if after1.Metadata["wake_request"] != string(WakeCauseExplicit) {
		t.Fatalf("wake_request = %q, want %q", after1.Metadata["wake_request"], WakeCauseExplicit)
	}
	if after1.Metadata["wake_requested_at"] != t1.Format(time.RFC3339) {
		t.Fatalf("wake_requested_at = %q, want %q", after1.Metadata["wake_requested_at"], t1.Format(time.RFC3339))
	}
	// Every preexisting metadata field must be untouched; only wake_request and wake_requested_at added.
	if len(after1.Metadata) != len(beforeMeta)+2 {
		t.Fatalf("metadata key count = %d, want %d (%v vs %v)", len(after1.Metadata), len(beforeMeta)+2, after1.Metadata, beforeMeta)
	}
	for k, want := range beforeMeta {
		if got := after1.Metadata[k]; got != want {
			t.Errorf("metadata[%q] changed from %q to %q", k, want, got)
		}
	}

	// Second call must be a strict no-op: zero store writes and original timestamp preserved.
	res2, err := store.RequestWakeOnly("sess-asleep", t2)
	if err != nil {
		t.Fatalf("second RequestWakeOnly: %v", err)
	}
	if res2.Recorded || !res2.AlreadyRequested || res2.SkippedReason != "" {
		t.Fatalf("second result = %+v, want Recorded=false, AlreadyRequested=true, SkippedReason empty", res2)
	}
	if got := counting.totalWrites(); got != 1 {
		t.Fatalf("write count after second call = %d, want 1 (no duplicate write)", got)
	}
	after2, err := mem.Get("sess-asleep")
	if err != nil {
		t.Fatalf("Get after second call: %v", err)
	}
	if after2.Metadata["wake_requested_at"] != t1.Format(time.RFC3339) {
		t.Fatalf("wake_requested_at overwritten on second call: got %q, want %q", after2.Metadata["wake_requested_at"], t1.Format(time.RFC3339))
	}
}

func TestRequestWakeOnlyPreservesHoldsQuarantineWaitsAndSuspended(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	future := now.Add(30 * time.Minute).Format(time.RFC3339)

	cases := []struct {
		name   string
		status string
		meta   map[string]string
	}{
		{
			name:   "held_until",
			status: "open",
			meta: map[string]string{
				"state":        "asleep",
				"held_until":   future,
				"sleep_reason": "user-hold",
			},
		},
		{
			name:   "quarantined_until",
			status: "open",
			meta: map[string]string{
				"state":             "asleep",
				"quarantined_until": future,
				"sleep_reason":      "quarantine",
			},
		},
		{
			name:   "quarantined_state",
			status: "open",
			meta: map[string]string{
				"state":        "quarantined",
				"sleep_reason": "quarantine",
			},
		},
		{
			name:   "wait_hold",
			status: "open",
			meta: map[string]string{
				"state":        "asleep",
				"wait_hold":    "true",
				"sleep_reason": "wait-hold",
			},
		},
		{
			name:   "suspended",
			status: "open",
			meta: map[string]string{
				"state":        "suspended",
				"suspended_at": "2026-12-09T09:00:00Z",
				"sleep_reason": "user-hold",
			},
		},
		{
			name:   "closed",
			status: "closed",
			meta: map[string]string{
				"state": "closed",
			},
		},
		{
			name:   "archived",
			status: "open",
			meta: map[string]string{
				"state":               "archived",
				"archived_at":         "2026-12-09T09:00:00Z",
				"continuity_eligible": "true",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := wakeTestSessionBead("sess-"+tc.name, tc.status, tc.meta)
			waitBead := beads.Bead{
				ID:     "wait-" + tc.name,
				Title:  "pending human wait",
				Type:   "wait",
				Status: "open",
				Labels: []string{"session:" + sess.ID},
				Metadata: map[string]string{
					"state":      "pending",
					"session_id": sess.ID,
				},
			}
			beforeMeta := maps.Clone(sess.Metadata)

			mem := beads.NewMemStoreFrom(0, []beads.Bead{sess, waitBead}, nil)
			counting := &writeCountingStore{Store: mem}
			store := NewStore(beads.SessionStore{Store: counting})

			res, err := store.RequestWakeOnly(sess.ID, now)
			if err != nil {
				t.Fatalf("RequestWakeOnly(%s): %v", tc.name, err)
			}
			if res.Recorded || res.AlreadyRequested || res.SkippedReason == "" {
				t.Fatalf("result = %+v, want Recorded=false, AlreadyRequested=false, non-empty SkippedReason", res)
			}
			if got := counting.totalWrites(); got != 0 {
				t.Fatalf("write count = %d, want 0 (sling wake must never clear blockers or cancel waits)", got)
			}

			after, err := mem.Get(sess.ID)
			if err != nil {
				t.Fatalf("Get session: %v", err)
			}
			if !maps.Equal(after.Metadata, beforeMeta) {
				t.Fatalf("session metadata mutated:\nbefore=%v\nafter =%v", beforeMeta, after.Metadata)
			}
			afterWait, err := mem.Get(waitBead.ID)
			if err != nil {
				t.Fatalf("Get wait: %v", err)
			}
			if afterWait.Status != "open" || afterWait.Metadata["state"] != "pending" {
				t.Fatalf("wait bead was modified: %+v", afterWait)
			}
		})
	}
}

func TestRequestWakeOnlyHonorsDrainedAndRejectsNonSession(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	drained := wakeTestSessionBead("sess-drained", "open", map[string]string{
		"state":        "drained",
		"sleep_reason": "drained",
	})
	work := beads.Bead{
		ID:     "t-work",
		Title:  "ordinary task",
		Type:   "task",
		Status: "open",
	}
	mem := beads.NewMemStoreFrom(0, []beads.Bead{drained, work}, nil)
	counting := &writeCountingStore{Store: mem}
	store := NewStore(beads.SessionStore{Store: counting})

	res, err := store.RequestWakeOnly("sess-drained", now)
	if err != nil {
		t.Fatalf("RequestWakeOnly(drained): %v", err)
	}
	if !res.Recorded {
		t.Fatalf("drained session result = %+v, want Recorded=true", res)
	}
	gotDrained, err := mem.Get("sess-drained")
	if err != nil {
		t.Fatal(err)
	}
	if gotDrained.Metadata["wake_request"] != string(WakeCauseExplicit) {
		t.Fatalf("wake_request = %q, want explicit", gotDrained.Metadata["wake_request"])
	}
	if gotDrained.Metadata["state"] != "drained" || gotDrained.Metadata["sleep_reason"] != "drained" {
		t.Fatalf("drained state mutated: state=%q sleep_reason=%q", gotDrained.Metadata["state"], gotDrained.Metadata["sleep_reason"])
	}

	if _, err := store.RequestWakeOnly("t-work", now); !errors.Is(err, ErrNotSessionBead) {
		t.Fatalf("RequestWakeOnly(work) err = %v, want ErrNotSessionBead", err)
	}
	if _, err := store.RequestWakeOnly("does-not-exist", now); !errors.Is(err, beads.ErrNotFound) {
		t.Fatalf("RequestWakeOnly(missing) err = %v, want ErrNotFound", err)
	}
}

type wakeRaceCASStore struct {
	*beads.MemStore
	onBeforeUpdate func()
	fired          bool
}

func (s *wakeRaceCASStore) UpdateIfMatch(id string, expectedRevision int64, opts beads.UpdateOpts) error {
	if !s.fired && s.onBeforeUpdate != nil {
		s.fired = true
		s.onBeforeUpdate()
	}
	return s.MemStore.UpdateIfMatch(id, expectedRevision, opts)
}

func TestT2Codex11RequestWakeOnlyRequiresAsleepOrDrainedAndUsesCAS(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	t.Run("active_session_rejected_without_write", func(t *testing.T) {
		active := wakeTestSessionBead("sess-active", "open", map[string]string{
			"state": "active",
		})
		mem := beads.NewMemStoreFrom(0, []beads.Bead{active}, nil)
		counting := &writeCountingStore{Store: mem}
		store := NewStore(beads.SessionStore{Store: counting})

		res, err := store.RequestWakeOnly("sess-active", now)
		if err != nil {
			t.Fatalf("RequestWakeOnly(active) error = %v", err)
		}
		if res.Recorded || res.AlreadyRequested || res.SkippedReason == "" {
			t.Fatalf("RequestWakeOnly(active) = %+v, want SkippedReason set and Recorded=false", res)
		}
		if counting.totalWrites() != 0 {
			t.Fatalf("RequestWakeOnly(active) issued %d writes, want 0", counting.totalWrites())
		}
	})

	t.Run("concurrent_wait_hold_installed_before_write_not_clobbered", func(t *testing.T) {
		asleep := wakeTestSessionBead("sess-race", "open", map[string]string{
			"state": "asleep",
		})
		mem := beads.NewMemStoreFrom(0, []beads.Bead{asleep}, nil)
		racy := &wakeRaceCASStore{
			MemStore: mem,
			onBeforeUpdate: func() {
				_ = mem.SetMetadata("sess-race", "wait_hold", "true")
			},
		}
		store := NewStore(beads.SessionStore{Store: racy})

		res, err := store.RequestWakeOnly("sess-race", now)
		if err != nil {
			t.Fatalf("RequestWakeOnly(race) error = %v", err)
		}
		if !racy.fired {
			t.Fatalf("RequestWakeOnly did not use ConditionalWriter.UpdateIfMatch (unconditional write bypassed CAS)")
		}
		if res.Recorded || res.SkippedReason == "" {
			t.Fatalf("RequestWakeOnly(race after concurrent wait_hold) = %+v, want skipped without recording wake", res)
		}
		got, _ := mem.Get("sess-race")
		if got.Metadata["wake_request"] != "" {
			t.Fatalf("wake_request = %q after concurrent wait_hold, want empty", got.Metadata["wake_request"])
		}
	})
}
