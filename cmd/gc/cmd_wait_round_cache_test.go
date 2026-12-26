package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

type countingWaitListStore struct {
	beads.Store
	listCalls int
	queries   []beads.ListQuery
}

func (s *countingWaitListStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.listCalls++
	s.queries = append(s.queries, q)
	return s.Store.List(q)
}

func TestWaitWakeAndNudgeLoadUsesSingleStoreList(t *testing.T) {
	base := beads.NewMemStore()
	infos := make([]sessionpkg.Info, 0, 40)
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("worker-%02d", i)
		b, err := base.Create(beads.Bead{
			Type:   sessionBeadType,
			Labels: []string{sessionBeadLabel},
			Metadata: map[string]string{
				"session_name":       name,
				"agent_name":         name,
				"continuation_epoch": "1",
				"state":              string(sessionpkg.StateActive),
			},
		})
		if err != nil {
			t.Fatalf("create session %d: %v", i, err)
		}
		infos = append(infos, sessionInfoFromBead(b))
	}
	snap := newSessionBeadSnapshotFromInfos(infos)

	counter := &countingWaitListStore{Store: base}
	sessFront := sessionFrontDoor(counter)
	now := time.Now().UTC()
	dir := t.TempDir()

	// Exercise both phases of a controller round on the pre-loaded session snapshot:
	// prepare_wait_wake_state followed by dispatch_wait_nudges sharing roundWaits.
	readyWaitSet, roundWaits, err := prepareWaitWakeStateWithWaits(dir, sessFront, counter, beads.NudgesStore{Store: counter}, now, snap)
	if err != nil {
		t.Fatalf("prepareWaitWakeStateWithWaits: %v", err)
	}
	if len(readyWaitSet) != 0 {
		t.Fatalf("readyWaitSet = %v, want empty", readyWaitSet)
	}
	if err := dispatchReadyWaitNudgesWithWaits(dir, nil, sessFront, beads.NudgesStore{Store: counter}, now, snap, roundWaits); err != nil {
		t.Fatalf("dispatchReadyWaitNudgesWithWaits: %v", err)
	}
	if counter.listCalls > 1 {
		t.Fatalf("40 open sessions with 0 waits made %d store.List calls across prepare+dispatch, want at most 1 (queries=%d)", counter.listCalls, len(counter.queries))
	}
	if counter.listCalls != 1 {
		t.Fatalf("store.List calls = %d, want 1 global gc:wait list", counter.listCalls)
	}
	if counter.queries[0].Label != waitBeadLabel {
		t.Fatalf("query label = %q, want %q", counter.queries[0].Label, waitBeadLabel)
	}

	// Standalone snapshot helpers each issue a single global gc:wait list rather
	// than scanning all 40 open sessions.
	counter.listCalls = 0
	counter.queries = nil
	if _, err := prepareWaitWakeStateWithSnapshot(dir, sessFront, counter, beads.NudgesStore{Store: counter}, now, snap); err != nil {
		t.Fatalf("prepareWaitWakeStateWithSnapshot: %v", err)
	}
	if counter.listCalls != 1 {
		t.Fatalf("standalone prepareWaitWakeStateWithSnapshot made %d lists, want 1", counter.listCalls)
	}
	counter.listCalls = 0
	counter.queries = nil
	if err := dispatchReadyWaitNudgesWithSnapshot(dir, nil, sessFront, beads.NudgesStore{Store: counter}, now, snap); err != nil {
		t.Fatalf("dispatchReadyWaitNudgesWithSnapshot: %v", err)
	}
	if counter.listCalls != 1 {
		t.Fatalf("standalone dispatchReadyWaitNudgesWithSnapshot made %d lists, want 1", counter.listCalls)
	}
}

func TestWaitWakeAndNudgeRoundCachePropagatesReadyAndCanceledTransitions(t *testing.T) {
	setWaitTestFileBeads(t)
	dir := t.TempDir()
	base := beads.NewMemStore()
	now := time.Now().UTC()

	infos := make([]sessionpkg.Info, 0, 40)
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("worker-%02d", i)
		b, err := base.Create(beads.Bead{
			Type:   sessionBeadType,
			Labels: []string{sessionBeadLabel},
			Metadata: map[string]string{
				"session_name":       name,
				"agent_name":         name,
				"continuation_epoch": "1",
				"state":              string(sessionpkg.StateActive),
				"provider":           "codex",
			},
		})
		if err != nil {
			t.Fatalf("create session %d: %v", i, err)
		}
		infos = append(infos, sessionInfoFromBead(b))
	}
	targetSession := infos[7]
	staleSession := infos[19]
	snap := newSessionBeadSnapshotFromInfos(infos)

	// Closed dependency so targetSession's pending wait becomes ready in step 1.
	dep, err := base.Create(beads.Bead{Title: "done-dep"})
	if err != nil {
		t.Fatalf("create dep: %v", err)
	}
	if err := base.Close(dep.ID); err != nil {
		t.Fatalf("close dep: %v", err)
	}
	pendingWait, err := base.Create(beads.Bead{
		Type:   waitBeadType,
		Labels: []string{waitBeadLabel, "session:" + targetSession.ID},
		Metadata: map[string]string{
			"session_id":       targetSession.ID,
			"session_name":     targetSession.SessionNameMetadata,
			"kind":             "deps",
			"state":            waitStatePending,
			"dep_ids":          dep.ID,
			"dep_mode":         "all",
			"registered_epoch": "1",
			"delivery_attempt": "1",
		},
	})
	if err != nil {
		t.Fatalf("create pending wait: %v", err)
	}
	// Stale wait on staleSession (epoch mismatch) must be canceled in step 1
	// and removed from roundWaits so step 2 never tries to dispatch it.
	staleWait, err := base.Create(beads.Bead{
		Type:   waitBeadType,
		Labels: []string{waitBeadLabel, "session:" + staleSession.ID},
		Metadata: map[string]string{
			"session_id":       staleSession.ID,
			"session_name":     staleSession.SessionNameMetadata,
			"kind":             "deps",
			"state":            waitStateReady,
			"registered_epoch": "99",
			"delivery_attempt": "1",
		},
	})
	if err != nil {
		t.Fatalf("create stale wait: %v", err)
	}

	counter := &countingWaitListStore{Store: base}
	sessFront := sessionFrontDoor(counter)

	readyWaitSet, roundWaits, err := prepareWaitWakeStateWithWaits(dir, sessFront, counter, beads.NudgesStore{Store: counter}, now, snap)
	if err != nil {
		t.Fatalf("prepareWaitWakeStateWithWaits: %v", err)
	}
	if !readyWaitSet[targetSession.ID] {
		t.Fatalf("readyWaitSet missing %s: %v", targetSession.ID, readyWaitSet)
	}
	if readyWaitSet[staleSession.ID] {
		t.Fatalf("readyWaitSet unexpectedly contains stale session %s", staleSession.ID)
	}
	// Step 1 mutated pendingWait -> ready and canceled staleWait.
	gotForOpen := roundWaits.forOpenSessions(snap)
	if len(gotForOpen) != 1 || gotForOpen[0].ID != pendingWait.ID || gotForOpen[0].State != waitStateReady {
		t.Fatalf("roundWaits.forOpenSessions = %+v, want single ready wait %s", gotForOpen, pendingWait.ID)
	}
	// Step 1 did one global gc:wait list plus one per-session check inside
	// clearSessionWaitHoldIfIdle for the canceled stale wait. Reset list count
	// before checking that step 2 does ZERO additional gc:wait or session:*
	// wait lists when reusing roundWaits.
	waitListsStep1 := 0
	for _, q := range counter.queries {
		if q.Label == waitBeadLabel {
			waitListsStep1++
		}
	}
	if waitListsStep1 != 1 {
		t.Fatalf("step 1 gc:wait lists = %d, want 1", waitListsStep1)
	}
	beforeStep2 := counter.listCalls

	// Confirm the canceled wait is closed in the backing store.
	closedStale, err := base.Get(staleWait.ID)
	if err != nil {
		t.Fatalf("Get(staleWait): %v", err)
	}
	if closedStale.Status != "closed" {
		t.Fatalf("staleWait status = %q, want closed", closedStale.Status)
	}
	if err := dispatchReadyWaitNudgesWithWaits(dir, nil, sessFront, beads.NudgesStore{Store: counter}, now, snap, roundWaits); err != nil {
		t.Fatalf("dispatchReadyWaitNudgesWithWaits: %v", err)
	}
	// Check step 2 performed zero gc:wait or session:* wait lists.
	for _, q := range counter.queries[beforeStep2:] {
		if q.Label == waitBeadLabel || (len(q.Label) > 8 && q.Label[:8] == "session:") {
			t.Fatalf("step 2 issued unexpected wait list query %+v despite preloaded roundWaits", q)
		}
	}
}
