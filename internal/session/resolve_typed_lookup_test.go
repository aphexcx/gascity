package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// assertTypedThenEmptySessionQueries checks that every metadata lookup in calls
// came in empty-type+label then typed-session pairs on TierBoth (optionally
// followed by one live ID-bounded ownership List when candidates matched),
// never as an unfiltered scan over all open beads.
func assertTypedThenEmptySessionQueries(t *testing.T, calls []beads.ListQuery, wantKey, wantValue string) {
	t.Helper()
	if len(calls) < 2 {
		t.Fatalf("List calls = %d (%+v), want at least one (empty-type+label, typed) pair", len(calls), calls)
	}
	foundPair := false
	pairIdx := 0
	for i := 0; i < len(calls); {
		if i+1 >= len(calls) {
			t.Fatalf("dangling List call at index %d: %+v", i, calls[i])
		}
		empty := calls[i]
		typed := calls[i+1]
		if empty.Type != "" || !empty.EmptyType || empty.Label != session.LabelSession {
			t.Errorf("pair %d leg 1 (empty-type): Type=%q EmptyType=%v Label=%q, want Type=%q EmptyType=true Label=%q (query=%+v)",
				pairIdx, empty.Type, empty.EmptyType, empty.Label, "", session.LabelSession, empty)
		}
		if typed.Type != session.BeadType || typed.EmptyType || typed.Label != "" {
			t.Errorf("pair %d leg 2 (typed): Type=%q EmptyType=%v Label=%q, want Type=%q EmptyType=false Label=%q (query=%+v)",
				pairIdx, typed.Type, typed.EmptyType, typed.Label, session.BeadType, "", typed)
		}
		if empty.Status == "open" && !empty.ExactStatus {
			t.Errorf("pair %d leg 1 open query missing ExactStatus=true: %+v", pairIdx, empty)
		}
		if typed.Status == "open" && !typed.ExactStatus {
			t.Errorf("pair %d leg 2 open query missing ExactStatus=true: %+v", pairIdx, typed)
		}
		if empty.TierMode != beads.TierBoth || typed.TierMode != beads.TierBoth {
			t.Errorf("pair %d TierMode = (%v, %v), want (%v, %v)",
				pairIdx, empty.TierMode, typed.TierMode, beads.TierBoth, beads.TierBoth)
		}
		if !reflect.DeepEqual(empty.Metadata, typed.Metadata) || len(typed.Metadata) == 0 {
			t.Errorf("pair %d Metadata mismatch: leg1=%v leg2=%v", pairIdx, empty.Metadata, typed.Metadata)
		}
		if wantKey != "" && typed.Metadata[wantKey] == wantValue {
			foundPair = true
		}
		i += 2
		// When either narrowed leg returned candidates, allow the single live
		// ID-bounded ownership List that settles canonical rows across tiers.
		if i < len(calls) && len(calls[i].IDs) >= 1 && calls[i].Type == "" && !calls[i].EmptyType && calls[i].Label == "" && len(calls[i].Metadata) == 0 {
			owner := calls[i]
			if !owner.IncludeClosed || !owner.Live || owner.TierMode != beads.TierBoth {
				t.Errorf("pair %d owner List = %+v, want IncludeClosed=true Live=true TierMode=TierBoth", pairIdx, owner)
			}
			i++
		}
		pairIdx++
	}
	if wantKey != "" && !foundPair {
		t.Errorf("no narrowed query pair found for %s=%q in %+v", wantKey, wantValue, calls)
	}
}

// TestResolveSession_FullRecordTypedFirstAndSeparateEmptyType verifies that
// looking up a session by name returns the complete record (not a count) and
// queries typed session beads first, then separately empty-type beads carrying
// the gc:session label, across both tiers.
func TestResolveSession_FullRecordTypedFirstAndSeparateEmptyType(t *testing.T) {
	inner := beads.NewMemStore()
	// Seed unrelated non-session open beads that carry the same metadata value.
	for i := 0; i < 5; i++ {
		if _, err := inner.Create(beads.Bead{
			Type:   "message",
			Title:  fmt.Sprintf("unrelated-%d", i),
			Labels: []string{"other"},
			Metadata: map[string]string{
				"session_name": "overseer",
				"alias":        "chief",
			},
		}); err != nil {
			t.Fatalf("Create(unrelated): %v", err)
		}
	}
	want, err := inner.Create(beads.Bead{
		Type:     session.BeadType,
		Title:    "Overseer Session",
		Labels:   []string{session.LabelSession, "pool:core"},
		Assignee: "overseer",
		Metadata: map[string]string{
			"session_name": "overseer",
			"alias":        "chief",
			"template":     "core/overseer",
			"state":        "active",
			"work_dir":     "/workspace/core",
		},
	})
	if err != nil {
		t.Fatalf("Create(session): %v", err)
	}

	t.Run("by_session_name", func(t *testing.T) {
		store := &listCountingStore{Store: inner}
		id, err := session.ResolveSessionID(store, "overseer")
		if err != nil {
			t.Fatalf("ResolveSessionID(overseer): %v", err)
		}
		if id != want.ID {
			t.Fatalf("ResolveSessionID(overseer) = %q, want %q", id, want.ID)
		}
		got, err := store.Get(id)
		if err != nil {
			t.Fatalf("Get(%q): %v", id, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("resolved bead mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
		assertTypedThenEmptySessionQueries(t, store.listCalls, "session_name", "overseer")
	})

	t.Run("by_alias_and_full_info", func(t *testing.T) {
		store := &listCountingStore{Store: inner}
		front := session.NewStore(beads.SessionStore{Store: store})
		info, err := front.ResolveAddress("chief", false)
		if err != nil {
			t.Fatalf("ResolveAddress(chief): %v", err)
		}
		if info.ID != want.ID || info.Title != want.Title || info.SessionName != "overseer" ||
			info.Alias != "chief" || info.Template != "core/overseer" || info.WorkDir != "/workspace/core" {
			t.Fatalf("ResolveAddress(chief) returned unexpected Info: %+v", info)
		}
		// Exact ID miss -> session_name (2 legs) -> alias (2 legs + 1 ID-bounded owner List).
		if len(store.listCalls) != 5 {
			t.Fatalf("List calls = %d, want 5 (empty+typed for session_name, then alias + ID-bounded owner List): %+v", len(store.listCalls), store.listCalls)
		}
		assertTypedThenEmptySessionQueries(t, store.listCalls[:2], "session_name", "chief")
		assertTypedThenEmptySessionQueries(t, store.listCalls[2:], "alias", "chief")
	})
}

// TestResolveSession_DuplicateNamesAmbiguityErrorAndWording verifies that
// duplicate names across typed sessions, empty-type sessions, and mixed pairs
// produce the exact ErrAmbiguous error and wording, and dual alias/session_name
// demotion still sees both legs before choosing.
func TestResolveSession_DuplicateNamesAmbiguityErrorAndWording(t *testing.T) {
	t.Run("duplicate_typed_session_name", func(t *testing.T) {
		inner := beads.NewMemStore()
		first, err := inner.Create(beads.Bead{
			Type:     session.BeadType,
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"session_name": "worker"},
		})
		if err != nil {
			t.Fatal(err)
		}
		second, err := inner.Create(beads.Bead{
			Type:     session.BeadType,
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"session_name": "worker"},
		})
		if err != nil {
			t.Fatal(err)
		}

		store := &listCountingStore{Store: inner}
		_, err = session.ResolveSessionID(store, "worker")
		if !errors.Is(err, session.ErrAmbiguous) {
			t.Fatalf("ResolveSessionID(worker) err = %v, want ErrAmbiguous", err)
		}
		wantMsg := fmt.Sprintf("ambiguous session identifier: %q matches 2 sessions: %s (worker), %s (worker)", "worker", first.ID, second.ID)
		if err.Error() != wantMsg {
			t.Fatalf("error wording = %q, want %q", err.Error(), wantMsg)
		}
		assertTypedThenEmptySessionQueries(t, store.listCalls, "session_name", "worker")
	})

	t.Run("mixed_typed_and_empty_type_duplicate", func(t *testing.T) {
		inner := beads.NewMemStore()
		typed, err := inner.Create(beads.Bead{
			Type:     session.BeadType,
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"session_name": "worker"},
		})
		if err != nil {
			t.Fatal(err)
		}
		repairable := newEmptyTypeSessionBead(t, inner, map[string]string{"session_name": "worker"})

		store := &listCountingStore{Store: inner}
		_, err = session.ResolveSessionID(store, "worker")
		if !errors.Is(err, session.ErrAmbiguous) {
			t.Fatalf("ResolveSessionID(worker) err = %v, want ErrAmbiguous across typed + empty-type", err)
		}
		wantMsg := fmt.Sprintf("ambiguous session identifier: %q matches 2 sessions: %s (worker), %s (worker)", "worker", typed.ID, repairable.ID)
		if err.Error() != wantMsg {
			t.Fatalf("error wording = %q, want %q", err.Error(), wantMsg)
		}
		assertTypedThenEmptySessionQueries(t, store.listCalls, "session_name", "worker")
	})

	t.Run("mixed_typed_and_empty_type_duplicate_alias", func(t *testing.T) {
		inner := beads.NewMemStore()
		typed, err := inner.Create(beads.Bead{
			Type:     session.BeadType,
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"alias": "builder"},
		})
		if err != nil {
			t.Fatal(err)
		}
		repairable := newEmptyTypeSessionBead(t, inner, map[string]string{"alias": "builder"})

		store := &listCountingStore{Store: inner}
		_, err = session.ResolveSessionID(store, "builder")
		if !errors.Is(err, session.ErrAmbiguous) {
			t.Fatalf("ResolveSessionID(builder) err = %v, want ErrAmbiguous across typed + empty-type alias", err)
		}
		wantMsg := fmt.Sprintf("ambiguous session identifier: %q matches 2 sessions: %s (builder), %s (builder)", "builder", typed.ID, repairable.ID)
		if err.Error() != wantMsg {
			t.Fatalf("error wording = %q, want %q", err.Error(), wantMsg)
		}
		assertTypedThenEmptySessionQueries(t, store.listCalls, "alias", "builder")
	})

	t.Run("dual_typed_demoted_for_empty_type_session_name_only", func(t *testing.T) {
		inner := beads.NewMemStore()
		if _, err := inner.Create(beads.Bead{
			Type:     session.BeadType,
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"alias": "worker", "session_name": "worker"},
		}); err != nil {
			t.Fatal(err)
		}
		repairable := newEmptyTypeSessionBead(t, inner, map[string]string{"session_name": "worker"})

		store := &listCountingStore{Store: inner}
		id, err := session.ResolveSessionID(store, "worker")
		if err != nil {
			t.Fatalf("ResolveSessionID(worker): %v", err)
		}
		if id != repairable.ID {
			t.Fatalf("ResolveSessionID(worker) = %q, want session_name-only repairable bead %q", id, repairable.ID)
		}
		assertTypedThenEmptySessionQueries(t, store.listCalls, "session_name", "worker")
	})
}

// TestResolveSession_BothTiersWispAndIssue verifies that
// session lookup resolves identically whether the session bead lives on the
// wisp tier (ephemeral or no-history) or on the permanent issue tier, and
// detects duplicates across tiers.
func TestResolveSession_BothTiersWispAndIssue(t *testing.T) {
	inner := beads.NewMemStore()
	wispSession, err := inner.Create(beads.Bead{
		Type:      session.BeadType,
		Labels:    []string{session.LabelSession},
		Ephemeral: true,
		Metadata: map[string]string{
			"session_name": "wisp-worker",
			"alias":        "wisp-alias",
		},
	})
	if err != nil {
		t.Fatalf("Create(wisp session): %v", err)
	}
	noHistoryWisp, err := inner.Create(beads.Bead{
		Type:      session.BeadType,
		Labels:    []string{session.LabelSession},
		NoHistory: true,
		Metadata: map[string]string{
			"session_name": "nohistory-worker",
		},
	})
	if err != nil {
		t.Fatalf("Create(no-history wisp session): %v", err)
	}
	issueSession, err := inner.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "issue-worker",
			"alias":        "issue-alias",
		},
	})
	if err != nil {
		t.Fatalf("Create(issue session): %v", err)
	}
	// Duplicate name spanning both tiers (one wisp, one issue).
	dupWisp, err := inner.Create(beads.Bead{
		Type:      session.BeadType,
		Labels:    []string{session.LabelSession},
		Ephemeral: true,
		Metadata:  map[string]string{"session_name": "cross-tier"},
	})
	if err != nil {
		t.Fatalf("Create(dup wisp): %v", err)
	}
	dupIssue, err := inner.Create(beads.Bead{
		Type:     session.BeadType,
		Labels:   []string{session.LabelSession},
		Metadata: map[string]string{"session_name": "cross-tier"},
	})
	if err != nil {
		t.Fatalf("Create(dup issue): %v", err)
	}

	cases := []struct {
		name       string
		identifier string
		wantID     string
		wantKey    string
	}{
		{name: "ephemeral_wisp_by_session_name", identifier: "wisp-worker", wantID: wispSession.ID, wantKey: "session_name"},
		{name: "ephemeral_wisp_by_alias", identifier: "wisp-alias", wantID: wispSession.ID, wantKey: "alias"},
		{name: "no_history_wisp_by_session_name", identifier: "nohistory-worker", wantID: noHistoryWisp.ID, wantKey: "session_name"},
		{name: "durable_issue_by_session_name", identifier: "issue-worker", wantID: issueSession.ID, wantKey: "session_name"},
		{name: "durable_issue_by_alias", identifier: "issue-alias", wantID: issueSession.ID, wantKey: "alias"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &listCountingStore{Store: inner}
			id, err := session.ResolveSessionID(store, tc.identifier)
			if err != nil {
				t.Fatalf("ResolveSessionID(%q): %v", tc.identifier, err)
			}
			if id != tc.wantID {
				t.Fatalf("ResolveSessionID(%q) = %q, want %q", tc.identifier, id, tc.wantID)
			}
			assertTypedThenEmptySessionQueries(t, store.listCalls, tc.wantKey, tc.identifier)
		})
	}

	t.Run("cross_tier_duplicate_is_ambiguous", func(t *testing.T) {
		store := &listCountingStore{Store: inner}
		_, err := session.ResolveSessionID(store, "cross-tier")
		if !errors.Is(err, session.ErrAmbiguous) {
			t.Fatalf("ResolveSessionID(cross-tier) err = %v, want ErrAmbiguous", err)
		}
		wantMsg := fmt.Sprintf("ambiguous session identifier: %q matches 2 sessions: %s (cross-tier), %s (cross-tier)", "cross-tier", dupWisp.ID, dupIssue.ID)
		if err.Error() != wantMsg {
			t.Fatalf("error wording = %q, want %q", err.Error(), wantMsg)
		}
		assertTypedThenEmptySessionQueries(t, store.listCalls, "session_name", "cross-tier")
	})
}

// TestResolveSession_EmptyTypeRepairBehavior verifies that
// empty-type beads carrying gc:session keep identical read-only normalization
// on ResolveSessionID / ResolveAddress and identical persisted RepairEmptyType
// on mutating session lookup paths, while rejecting non-session beads.
func TestResolveSession_EmptyTypeRepairBehavior(t *testing.T) {
	t.Run("readonly_resolve_normalizes_without_writing_and_rejects_unlabeled", func(t *testing.T) {
		inner := beads.NewMemStore()
		repairable := newEmptyTypeSessionBead(t, inner, map[string]string{
			"session_name": "damaged-session",
			"alias":        "damaged-alias",
		})
		// Empty-type bead WITHOUT gc:session must never match.
		unlabeled, err := inner.Create(beads.Bead{
			Type:     "task",
			Labels:   []string{"other"},
			Metadata: map[string]string{"session_name": "unlabeled-empty"},
		})
		if err != nil {
			t.Fatal(err)
		}
		empty := ""
		if err := inner.Update(unlabeled.ID, beads.UpdateOpts{Type: &empty}); err != nil {
			t.Fatal(err)
		}
		// Non-session typed bead WITH gc:session must never match.
		if _, err := inner.Create(beads.Bead{
			Type:     "task",
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"session_name": "wrong-type"},
		}); err != nil {
			t.Fatal(err)
		}

		rec := &mutationRecordingStore{Store: inner}
		store := &listCountingStore{Store: rec}
		id, err := session.ResolveSessionID(store, "damaged-session")
		if err != nil {
			t.Fatalf("ResolveSessionID(damaged-session): %v", err)
		}
		if id != repairable.ID {
			t.Fatalf("ResolveSessionID(damaged-session) = %q, want %q", id, repairable.ID)
		}
		if len(rec.writes) != 0 {
			t.Fatalf("read-only ResolveSessionID wrote to store: %v", rec.writes)
		}
		stored, err := inner.Get(repairable.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.Type != "" {
			t.Fatalf("stored type = %q, want empty after read-only ResolveSessionID", stored.Type)
		}
		assertTypedThenEmptySessionQueries(t, store.listCalls, "session_name", "damaged-session")

		if _, err := session.ResolveSessionID(inner, "unlabeled-empty"); !errors.Is(err, session.ErrSessionNotFound) {
			t.Fatalf("ResolveSessionID(unlabeled-empty) = %v, want ErrSessionNotFound", err)
		}
		if _, err := session.ResolveSessionID(inner, "wrong-type"); !errors.Is(err, session.ErrSessionNotFound) {
			t.Fatalf("ResolveSessionID(wrong-type) = %v, want ErrSessionNotFound", err)
		}
	})

	t.Run("configured_named_lookup_repairs_empty_type_via_narrowed_queries", func(t *testing.T) {
		inner := beads.NewMemStore()
		repairable := newEmptyTypeSessionBead(t, inner, map[string]string{
			"session_name":                       "core-overseer",
			"alias":                              "overseer",
			session.NamedSessionMetadataKey:      "true",
			session.NamedSessionIdentityMetadata: "overseer",
		})
		store := &listCountingStore{Store: inner}
		lookup, err := session.LookupConfiguredNamedSession(store, session.NamedSessionSpec{
			Identity:    "overseer",
			SessionName: "core-overseer",
		})
		if err != nil {
			t.Fatalf("LookupConfiguredNamedSession: %v", err)
		}
		if !lookup.HasCanonical || lookup.Canonical.ID != repairable.ID {
			t.Fatalf("lookup = %+v, want canonical %q", lookup, repairable.ID)
		}
		if lookup.Canonical.Type != session.BeadType {
			t.Fatalf("Canonical.Type = %q, want %q", lookup.Canonical.Type, session.BeadType)
		}
		repaired, err := inner.Get(repairable.ID)
		if err != nil {
			t.Fatal(err)
		}
		if repaired.Type != session.BeadType {
			t.Fatalf("persisted Type = %q, want %q after LookupConfiguredNamedSession repair", repaired.Type, session.BeadType)
		}
		assertTypedThenEmptySessionQueries(t, store.listCalls, session.NamedSessionIdentityMetadata, "overseer")
	})

	t.Run("exact_metadata_candidates_repairs_empty_type_via_narrowed_queries", func(t *testing.T) {
		inner := beads.NewMemStore()
		repairable := newEmptyTypeSessionBead(t, inner, map[string]string{"session_name": "repair-candidate"})
		store := &listCountingStore{Store: inner}
		got, err := session.ExactMetadataSessionCandidates(store, false, map[string]string{"session_name": "repair-candidate"})
		if err != nil {
			t.Fatalf("ExactMetadataSessionCandidates: %v", err)
		}
		if len(got) != 1 || got[0].ID != repairable.ID || got[0].Type != session.BeadType {
			t.Fatalf("candidates = %+v, want repaired %q", got, repairable.ID)
		}
		repaired, err := inner.Get(repairable.ID)
		if err != nil {
			t.Fatal(err)
		}
		if repaired.Type != session.BeadType {
			t.Fatalf("persisted Type = %q, want %q after ExactMetadataSessionCandidates repair", repaired.Type, session.BeadType)
		}
		assertTypedThenEmptySessionQueries(t, store.listCalls, "session_name", "repair-candidate")
	})

	t.Run("mailbox_address_lookup_repairs_empty_type_via_narrowed_queries", func(t *testing.T) {
		inner := beads.NewMemStore()
		repairable := newEmptyTypeSessionBead(t, inner, map[string]string{"alias": "repair-mailbox"})
		store := &listCountingStore{Store: inner}
		info, err := session.NewStore(beads.SessionStore{Store: store}).ResolveMailboxAddress("repair-mailbox", false)
		if err != nil {
			t.Fatalf("ResolveMailboxAddress: %v", err)
		}
		if info.ID != repairable.ID || info.Type != session.BeadType {
			t.Fatalf("info = %+v, want repaired %q", info, repairable.ID)
		}
		repaired, err := inner.Get(repairable.ID)
		if err != nil {
			t.Fatal(err)
		}
		if repaired.Type != session.BeadType {
			t.Fatalf("persisted Type = %q, want %q after ResolveMailboxAddress repair", repaired.Type, session.BeadType)
		}
		assertTypedThenEmptySessionQueries(t, store.listCalls, "alias", "repair-mailbox")
	})
}

// crossTierCollisionStore models a two-table store (wisps + issues) whose
// filtered List evaluates predicates on each physical table before merging by
// ID with wisp precedence, while Get and Update resolve the canonical owner by
// ID across both tables with wisp precedence (matching native Dolt semantics).
type crossTierCollisionStore struct {
	beads.Store
	wisps  *beads.MemStore
	issues *beads.MemStore
}

func newCrossTierCollisionStore(wispRows, issueRows []beads.Bead) *crossTierCollisionStore {
	wisps := beads.NewMemStoreFrom(0, wispRows, nil)
	issues := beads.NewMemStoreFrom(0, issueRows, nil)
	return &crossTierCollisionStore{
		Store:  issues,
		wisps:  wisps,
		issues: issues,
	}
}

func (s *crossTierCollisionStore) Get(id string) (beads.Bead, error) {
	if b, err := s.wisps.Get(id); err == nil {
		return b, nil
	} else if !errors.Is(err, beads.ErrNotFound) {
		return beads.Bead{}, err
	}
	return s.issues.Get(id)
}

func (s *crossTierCollisionStore) Update(id string, opts beads.UpdateOpts) error {
	if _, err := s.wisps.Get(id); err == nil {
		return s.wisps.Update(id, opts)
	} else if !errors.Is(err, beads.ErrNotFound) {
		return err
	}
	return s.issues.Update(id, opts)
}

func (s *crossTierCollisionStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	tableQuery := q
	tableQuery.TierMode = beads.TierBoth
	var wispRows, issueRows []beads.Bead
	var err error
	if q.TierMode == beads.TierBoth || q.TierMode == beads.TierWisps {
		wispRows, err = s.wisps.List(tableQuery)
		if err != nil {
			return nil, err
		}
	}
	if q.TierMode == beads.TierBoth || q.TierMode == beads.TierIssues {
		issueRows, err = s.issues.List(tableQuery)
		if err != nil {
			return nil, err
		}
	}
	seen := make(map[string]struct{}, len(wispRows)+len(issueRows))
	out := make([]beads.Bead, 0, len(wispRows)+len(issueRows))
	for _, b := range wispRows {
		seen[b.ID] = struct{}{}
		out = append(out, b)
	}
	for _, b := range issueRows {
		if _, shadowed := seen[b.ID]; shadowed {
			continue
		}
		out = append(out, b)
	}
	return out, nil
}

// TestResolveSession_CrossTierIDCollisionResolvesCanonicalOwnerBeforeRepair
// verifies that narrowing session lookups by type/label never resurrects a
// durable row shadowed by a wisp with the same ID, and never lets RepairEmptyType
// overwrite the canonical wisp's type.
func TestResolveSession_CrossTierIDCollisionResolvesCanonicalOwnerBeforeRepair(t *testing.T) {
	t.Run("mailbox_lookup_rejects_shadowed_empty_type_without_overwriting_wisp_task", func(t *testing.T) {
		store := newCrossTierCollisionStore(
			[]beads.Bead{{
				ID:        "bd-collision-1",
				Title:     "unrelated work task",
				Status:    "open",
				Type:      "task",
				Ephemeral: true,
				Metadata:  map[string]string{"alias": "sky"},
			}},
			[]beads.Bead{{
				ID:       "bd-collision-1",
				Title:    "shadowed empty-type issue",
				Status:   "open",
				Type:     "",
				Labels:   []string{session.LabelSession},
				Metadata: map[string]string{"alias": "sky"},
			}},
		)

		_, err := session.NewStore(beads.SessionStore{Store: store}).ResolveMailboxAddress("sky", false)
		if !errors.Is(err, session.ErrSessionNotFound) {
			t.Fatalf("ResolveMailboxAddress(sky) err = %v, want ErrSessionNotFound", err)
		}
		wisp, err := store.wisps.Get("bd-collision-1")
		if err != nil {
			t.Fatalf("wisps.Get: %v", err)
		}
		if wisp.Type != "task" {
			t.Fatalf("canonical wisp Type = %q, want unchanged \"task\"", wisp.Type)
		}
	})

	t.Run("readonly_resolve_rejects_shadowed_empty_type_and_typed_issue", func(t *testing.T) {
		store := newCrossTierCollisionStore(
			[]beads.Bead{
				{
					ID:        "bd-collision-empty",
					Status:    "open",
					Type:      "task",
					Ephemeral: true,
					Metadata:  map[string]string{"session_name": "shadowed-empty", "alias": "shadowed-empty"},
				},
				{
					ID:        "bd-collision-typed",
					Status:    "open",
					Type:      "task",
					Ephemeral: true,
					Metadata:  map[string]string{"session_name": "shadowed-typed"},
				},
				{
					ID:        "bd-collision-closed",
					Status:    "closed",
					Type:      session.BeadType,
					Ephemeral: true,
					Labels:    []string{session.LabelSession},
					Metadata:  map[string]string{"session_name": "shadowed-closed"},
				},
			},
			[]beads.Bead{
				{
					ID:       "bd-collision-empty",
					Status:   "open",
					Type:     "",
					Labels:   []string{session.LabelSession},
					Metadata: map[string]string{"session_name": "shadowed-empty", "alias": "shadowed-empty"},
				},
				{
					ID:       "bd-collision-typed",
					Status:   "open",
					Type:     session.BeadType,
					Labels:   []string{session.LabelSession},
					Metadata: map[string]string{"session_name": "shadowed-typed"},
				},
				{
					ID:       "bd-collision-closed",
					Status:   "open",
					Type:     session.BeadType,
					Labels:   []string{session.LabelSession},
					Metadata: map[string]string{"session_name": "shadowed-closed"},
				},
			},
		)

		for _, name := range []string{"shadowed-empty", "shadowed-typed", "shadowed-closed"} {
			if id, err := session.ResolveSessionID(store, name); !errors.Is(err, session.ErrSessionNotFound) {
				t.Fatalf("ResolveSessionID(%q) = (%q, %v), want ErrSessionNotFound", name, id, err)
			}
		}
	})

	t.Run("metadata_candidates_and_named_lookup_reject_shadowed_issue_without_repairing_wisp", func(t *testing.T) {
		store := newCrossTierCollisionStore(
			[]beads.Bead{{
				ID:        "bd-collision-named",
				Status:    "open",
				Type:      "task",
				Ephemeral: true,
				Metadata: map[string]string{
					"alias":                              "overseer",
					"session_name":                       "core-overseer",
					session.NamedSessionIdentityMetadata: "overseer",
				},
			}},
			[]beads.Bead{{
				ID:     "bd-collision-named",
				Status: "open",
				Type:   "",
				Labels: []string{session.LabelSession},
				Metadata: map[string]string{
					"alias":                              "overseer",
					"session_name":                       "core-overseer",
					session.NamedSessionMetadataKey:      "true",
					session.NamedSessionIdentityMetadata: "overseer",
				},
			}},
		)

		candidates, err := session.ExactMetadataSessionCandidates(store, false, map[string]string{"alias": "overseer"})
		if err != nil {
			t.Fatalf("ExactMetadataSessionCandidates: %v", err)
		}
		if len(candidates) != 0 {
			t.Fatalf("ExactMetadataSessionCandidates = %+v, want empty", candidates)
		}
		lookup, err := session.LookupConfiguredNamedSession(store, session.NamedSessionSpec{
			Identity:    "overseer",
			SessionName: "core-overseer",
		})
		if err != nil {
			t.Fatalf("LookupConfiguredNamedSession: %v", err)
		}
		if lookup.HasCanonical || lookup.HasConflict {
			t.Fatalf("LookupConfiguredNamedSession = %+v, want empty lookup", lookup)
		}
		wisp, err := store.wisps.Get("bd-collision-named")
		if err != nil {
			t.Fatalf("wisps.Get: %v", err)
		}
		if wisp.Type != "task" {
			t.Fatalf("canonical wisp Type = %q, want unchanged \"task\"", wisp.Type)
		}
	})
}

// TestSessionOwnershipAndReservationPreserveInProgressNonClosedPredicate verifies
// that alias checks, mailbox routing, metadata candidate queries, and configured
// named-session conflict detection keep the non-closed predicate (excluding only
// closed rows) rather than dropping in_progress session beads.
func TestSessionOwnershipAndReservationPreserveInProgressNonClosedPredicate(t *testing.T) {
	t.Run("update_presentation_rejects_alias_held_by_in_progress_session", func(t *testing.T) {
		store := beads.NewMemStore()
		sp := runtime.NewFake()
		mgr := session.NewManagerWithOptions(store, sp)

		first, err := mgr.CreateSession(context.Background(), session.CreateOptions{
			Alias:     "sky",
			Template:  "helper",
			Title:     "first",
			Command:   "echo test",
			WorkDir:   t.TempDir(),
			Provider:  "test",
			ExtraMeta: map[string]string{"session_origin": "manual"},
		})
		if err != nil {
			t.Fatalf("CreateSession(first): %v", err)
		}
		inProgress := "in_progress"
		if err := store.Update(first.ID, beads.UpdateOpts{Status: &inProgress}); err != nil {
			t.Fatalf("Update(in_progress): %v", err)
		}

		second, err := mgr.CreateSession(context.Background(), session.CreateOptions{
			Template:  "helper",
			Title:     "second",
			Command:   "echo test",
			WorkDir:   t.TempDir(),
			Provider:  "test",
			ExtraMeta: map[string]string{"session_origin": "manual"},
		})
		if err != nil {
			t.Fatalf("CreateSession(second): %v", err)
		}

		dupAlias := "sky"
		err = mgr.UpdatePresentation(second.ID, nil, &dupAlias)
		if !errors.Is(err, session.ErrSessionAliasExists) {
			t.Fatalf("UpdatePresentation(dup alias held by in_progress session) err = %v, want ErrSessionAliasExists", err)
		}
	})

	t.Run("mailbox_address_resolves_in_progress_session_by_alias_and_name", func(t *testing.T) {
		store := beads.NewMemStore()
		created, err := store.Create(beads.Bead{
			Type:   session.BeadType,
			Labels: []string{session.LabelSession},
			Metadata: map[string]string{
				"alias":        "sky",
				"session_name": "runtime-sky",
			},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		inProgress := "in_progress"
		if err := store.Update(created.ID, beads.UpdateOpts{Status: &inProgress}); err != nil {
			t.Fatalf("Update(in_progress): %v", err)
		}

		dir := session.NewStore(beads.SessionStore{Store: store})
		for _, selector := range []string{created.ID, "sky", "runtime-sky"} {
			got, err := dir.ResolveMailboxAddress(selector, false)
			if err != nil {
				t.Fatalf("ResolveMailboxAddress(%q, false) err = %v, want %q", selector, err, created.ID)
			}
			if got.ID != created.ID {
				t.Fatalf("ResolveMailboxAddress(%q, false) = %q, want %q", selector, got.ID, created.ID)
			}
		}
	})

	t.Run("configured_named_session_detects_in_progress_conflict", func(t *testing.T) {
		store := beads.NewMemStore()
		conflict, err := store.Create(beads.Bead{
			Type:   session.BeadType,
			Labels: []string{session.LabelSession},
			Metadata: map[string]string{
				"alias":        "overseer",
				"session_name": "ordinary-holder",
				"template":     "other",
			},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		inProgress := "in_progress"
		if err := store.Update(conflict.ID, beads.UpdateOpts{Status: &inProgress}); err != nil {
			t.Fatalf("Update(in_progress): %v", err)
		}

		lookup, err := session.LookupConfiguredNamedSession(store, session.NamedSessionSpec{
			Identity:    "overseer",
			SessionName: "core-overseer",
		})
		if err != nil {
			t.Fatalf("LookupConfiguredNamedSession: %v", err)
		}
		if !lookup.HasConflict || lookup.Conflict.ID != conflict.ID {
			t.Fatalf("LookupConfiguredNamedSession = %+v, want conflict %q", lookup, conflict.ID)
		}
	})
}

// TestResolveSession_PreservesBackendMixedOrderWhenRepairablePrecedesTyped
// verifies that when a repairable empty-type session precedes a typed session
// in backend order, mixed lookups keep backend ordering before and after repair
// rather than sorting typed records ahead of repairable ones.
func TestResolveSession_PreservesBackendMixedOrderWhenRepairablePrecedesTyped(t *testing.T) {
	t.Run("exact_metadata_candidates_keeps_repairable_first_before_and_after_repair", func(t *testing.T) {
		store := beads.NewMemStore()
		first := newEmptyTypeSessionBead(t, store, map[string]string{
			"template":     "frontend/worker",
			"session_name": "custom-a",
			"state":        "active",
		})
		second, err := store.Create(beads.Bead{
			Type:   session.BeadType,
			Labels: []string{session.LabelSession},
			Metadata: map[string]string{
				"template":     "frontend/worker",
				"session_name": "custom-b",
				"state":        "asleep",
			},
		})
		if err != nil {
			t.Fatalf("Create(second): %v", err)
		}

		firstCall, err := session.ExactMetadataSessionCandidates(store, false, map[string]string{"template": "frontend/worker"})
		if err != nil {
			t.Fatalf("first ExactMetadataSessionCandidates: %v", err)
		}
		if len(firstCall) != 2 || firstCall[0].ID != first.ID || firstCall[1].ID != second.ID {
			t.Fatalf("first call order = %+v, want [%s, %s]", firstCall, first.ID, second.ID)
		}
		if firstCall[0].Type != session.BeadType {
			t.Fatalf("firstCall[0].Type = %q, want repaired %q", firstCall[0].Type, session.BeadType)
		}

		secondCall, err := session.ExactMetadataSessionCandidates(store, false, map[string]string{"template": "frontend/worker"})
		if err != nil {
			t.Fatalf("second ExactMetadataSessionCandidates: %v", err)
		}
		if len(secondCall) != 2 || secondCall[0].ID != first.ID || secondCall[1].ID != second.ID {
			t.Fatalf("second call order = %+v, want [%s, %s]", secondCall, first.ID, second.ID)
		}
	})

	t.Run("ambiguity_error_preserves_repairable_first_backend_order", func(t *testing.T) {
		store := beads.NewMemStore()
		repairable := newEmptyTypeSessionBead(t, store, map[string]string{"session_name": "worker"})
		typed, err := store.Create(beads.Bead{
			Type:     session.BeadType,
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"session_name": "worker"},
		})
		if err != nil {
			t.Fatalf("Create(typed): %v", err)
		}

		_, err = session.ResolveSessionID(store, "worker")
		if !errors.Is(err, session.ErrAmbiguous) {
			t.Fatalf("ResolveSessionID(worker) err = %v, want ErrAmbiguous", err)
		}
		wantMsg := fmt.Sprintf("ambiguous session identifier: %q matches 2 sessions: %s (worker), %s (worker)", "worker", repairable.ID, typed.ID)
		if err.Error() != wantMsg {
			t.Fatalf("error wording = %q, want %q", err.Error(), wantMsg)
		}
	})

	t.Run("name_availability_keeps_open_repairable_holder_ahead_of_closed_typed", func(t *testing.T) {
		rows := []beads.Bead{
			{ID: "legacy-first", Labels: []string{session.LabelSession}, Status: "open", Metadata: map[string]string{"session_name": "held"}},
			{ID: "canonical-second", Type: session.BeadType, Status: "closed", Metadata: map[string]string{"session_name": "held"}},
		}
		store := beads.NewMemStoreFrom(0, rows, nil)
		err := session.EnsureSessionNameAvailableWithConfigForOwner(store, nil, "held", "", "")
		var ownerErr *session.NameOwnerError
		if !errors.As(err, &ownerErr) {
			t.Fatalf("EnsureSessionNameAvailableWithConfigForOwner err = %v, want *NameOwnerError", err)
		}
		if ownerErr.BeadID != "legacy-first" || ownerErr.Closed {
			t.Fatalf("NameOwnerError = %+v, want open holder legacy-first (Closed=false)", ownerErr)
		}
	})
}

// TestResolveSession_CachingStorePreservesBackingFreshness verifies that
// canonical ownership resolution stays as fresh as the candidate query itself
// on a primed CachingStore when another store handle mutates a backing row.
func TestResolveSession_CachingStorePreservesBackingFreshness(t *testing.T) {
	t.Run("prime_ensure_session_name_available_refuses_updated_backing_alias", func(t *testing.T) {
		backing := beads.NewMemStore()
		created, err := backing.Create(beads.Bead{
			Type:   session.BeadType,
			Labels: []string{session.LabelSession},
			Metadata: map[string]string{
				"session_name": "run-a",
				"alias":        "old",
			},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		cache := beads.NewCachingStoreForTest(backing, nil)
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime: %v", err)
		}
		if err := backing.SetMetadata(created.ID, "alias", "held"); err != nil {
			t.Fatalf("backing.SetMetadata: %v", err)
		}

		err = session.EnsureSessionNameAvailableWithConfig(cache, nil, "held", "")
		if !errors.Is(err, session.ErrSessionNameExists) {
			t.Fatalf("EnsureSessionNameAvailableWithConfig(held) err = %v, want ErrSessionNameExists", err)
		}
	})

	t.Run("prime_active_ensure_alias_available_refuses_updated_backing_alias", func(t *testing.T) {
		backing := beads.NewMemStore()
		created, err := backing.Create(beads.Bead{
			Type:   session.BeadType,
			Labels: []string{session.LabelSession},
			Metadata: map[string]string{
				"session_name": "run-a",
				"alias":        "old",
			},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		cache := beads.NewCachingStoreForTest(backing, nil)
		if err := cache.PrimeActive(); err != nil {
			t.Fatalf("PrimeActive: %v", err)
		}
		if err := backing.SetMetadata(created.ID, "alias", "held"); err != nil {
			t.Fatalf("backing.SetMetadata: %v", err)
		}

		err = session.EnsureAliasAvailable(cache, "held", "")
		if !errors.Is(err, session.ErrSessionAliasExists) {
			t.Fatalf("EnsureAliasAvailable(held) err = %v, want ErrSessionAliasExists", err)
		}
	})

	t.Run("cache_created_then_external_backing_alias_update_still_refuses", func(t *testing.T) {
		backing := beads.NewMemStore()
		cache := beads.NewCachingStoreForTest(backing, nil)
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime: %v", err)
		}
		created, err := cache.Create(beads.Bead{
			Type:   session.BeadType,
			Labels: []string{session.LabelSession},
			Metadata: map[string]string{
				"session_name": "run-a",
				"alias":        "old",
			},
		})
		if err != nil {
			t.Fatalf("cache.Create: %v", err)
		}
		if err := backing.SetMetadata(created.ID, "alias", "held"); err != nil {
			t.Fatalf("backing.SetMetadata: %v", err)
		}

		err = session.EnsureSessionNameAvailableWithConfig(cache, nil, "held", "")
		if !errors.Is(err, session.ErrSessionNameExists) {
			t.Fatalf("EnsureSessionNameAvailableWithConfig(held) err = %v, want ErrSessionNameExists", err)
		}
	})

	t.Run("prime_resolve_session_id_allow_closed_sees_updated_backing_alias", func(t *testing.T) {
		backing := beads.NewMemStore()
		created, err := backing.Create(beads.Bead{
			Type:   session.BeadType,
			Labels: []string{session.LabelSession},
			Metadata: map[string]string{
				"session_name": "run-a",
				"alias":        "old",
			},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		cache := beads.NewCachingStoreForTest(backing, nil)
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime: %v", err)
		}
		if err := backing.SetMetadata(created.ID, "alias", "held"); err != nil {
			t.Fatalf("backing.SetMetadata: %v", err)
		}

		gotID, err := session.ResolveSessionIDAllowClosed(cache, "held")
		if err != nil {
			t.Fatalf("ResolveSessionIDAllowClosed(held) err = %v, want %q", err, created.ID)
		}
		if gotID != created.ID {
			t.Fatalf("ResolveSessionIDAllowClosed(held) = %q, want %q", gotID, created.ID)
		}
	})
}

type fakeBdCLIState struct {
	durable   []beads.Bead
	ephemeral []beads.Bead
	calls     [][]string
	updates   [][]string
}

func (f *fakeBdCLIState) run(_, _ string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	if len(args) == 0 {
		return nil, errors.New("empty bd args")
	}
	switch args[0] {
	case "show":
		// Get's road (one id). The metadata lookups' ownership re-read must
		// never come here: bd show records the shown id in
		// .beads/last-touched.
		var out []beads.Bead
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "-") {
				continue
			}
			for _, b := range f.durable {
				if b.ID == a {
					out = append(out, b)
				}
			}
		}
		if len(out) == 0 {
			return nil, errors.New("no issues found matching the provided IDs")
		}
		return json.Marshal(out)
	case "list":
		var typeFilter, labelFilter, statusFilter string
		includeAll := false
		metaFilter := map[string]string{}
		var idFilter map[string]bool
		for i := 1; i < len(args); i++ {
			a := args[i]
			switch {
			case a == "--id" && i+1 < len(args):
				i++
				idFilter = map[string]bool{}
				for _, id := range strings.Split(args[i], ",") {
					idFilter[id] = true
				}
			case a == "--all":
				includeAll = true
			case strings.HasPrefix(a, "--type="):
				typeFilter = strings.TrimPrefix(a, "--type=")
			case strings.HasPrefix(a, "--label="):
				labelFilter = strings.TrimPrefix(a, "--label=")
			case strings.HasPrefix(a, "--status="):
				statusFilter = strings.TrimPrefix(a, "--status=")
			case a == "--metadata-field" && i+1 < len(args):
				i++
				if k, v, ok := strings.Cut(args[i], "="); ok {
					metaFilter[k] = v
				}
			}
		}
		out := make([]beads.Bead, 0)
		// bd list --include-infra applies the ID predicate to both planes
		// and prefers a wisp when the same ID is present in both.
		if idFilter != nil {
			for _, b := range f.ephemeral {
				if idFilter[b.ID] {
					out = append(out, b)
					delete(idFilter, b.ID)
				}
			}
		}
		for _, b := range f.durable {
			if idFilter != nil && !idFilter[b.ID] {
				continue
			}
			if !includeAll && statusFilter == "" && b.Status == "closed" {
				continue
			}
			if statusFilter != "" && b.Status != statusFilter {
				continue
			}
			if typeFilter != "" && b.Type != typeFilter {
				continue
			}
			if labelFilter != "" && !beadSliceHasLabel(b.Labels, labelFilter) {
				continue
			}
			if !beadMatchesMeta(b.Metadata, metaFilter) {
				continue
			}
			out = append(out, b)
		}
		sortFakeBdListDefaultOrder(out)
		return json.Marshal(out)
	case "query":
		var expr string
		includeAll := false
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--json":
			case "--all":
				includeAll = true
			case "--limit":
				i++
			default:
				if expr == "" {
					expr = args[i]
				}
			}
		}
		out := make([]beads.Bead, 0)
		for _, b := range f.ephemeral {
			if !includeAll && b.Status == "closed" && !strings.Contains(expr, "status=closed") {
				continue
			}
			if !matchesFakeBdQueryExpr(b, expr) {
				continue
			}
			out = append(out, b)
		}
		return json.Marshal(out)
	case "update":
		f.updates = append(f.updates, append([]string(nil), args...))
		return []byte(`{}`), nil
	default:
		return nil, fmt.Errorf("unexpected bd command: %v", args)
	}
}

// sortFakeBdListDefaultOrder puts rows into bd list's default order:
// priority (unset as 2), then newest first, then id.
func sortFakeBdListDefaultOrder(rows []beads.Bead) {
	priority := func(b beads.Bead) int {
		if b.Priority == nil {
			return 2
		}
		return *b.Priority
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if pa, pb := priority(a), priority(b); pa != pb {
			return pa < pb
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.After(b.CreatedAt)
		}
		return a.ID < b.ID
	})
}

func beadSliceHasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

func beadMatchesMeta(meta, want map[string]string) bool {
	for k, v := range want {
		if meta[k] != v {
			return false
		}
	}
	return true
}

func matchesFakeBdQueryExpr(b beads.Bead, expr string) bool {
	for _, rawClause := range strings.Split(expr, " AND ") {
		clause := strings.TrimSpace(rawClause)
		if clause == "" {
			continue
		}
		if strings.HasPrefix(clause, "(") && strings.HasSuffix(clause, ")") {
			inner := strings.TrimSpace(clause[1 : len(clause)-1])
			matchedAny := false
			for _, branch := range strings.Split(inner, " OR ") {
				if matchesFakeBdQueryAtom(b, strings.TrimSpace(branch)) {
					matchedAny = true
					break
				}
			}
			if !matchedAny {
				return false
			}
			continue
		}
		if !matchesFakeBdQueryAtom(b, clause) {
			return false
		}
	}
	return true
}

func matchesFakeBdQueryAtom(b beads.Bead, clause string) bool {
	k, v, ok := strings.Cut(clause, "=")
	if !ok {
		return true
	}
	switch k {
	case "ephemeral":
		return v == "true"
	case "id":
		return b.ID == v
	case "type":
		return b.Type == v
	case "status":
		return b.Status == v
	case "label":
		return beadSliceHasLabel(b.Labels, v)
	default:
		return true
	}
}

// TestResolveSession_BdStoreCrossTierCollisionBothDirections tests both cross-tier
// ID collision directions through the real BdStore adapter, where List prefers
// ephemeral wisps while Get (bd show) is durable-first.
func TestResolveSession_BdStoreCrossTierCollisionBothDirections(t *testing.T) {
	t.Run("durable_empty_type_session_shadowed_by_ephemeral_task", func(t *testing.T) {
		cli := &fakeBdCLIState{
			durable: []beads.Bead{{
				ID:       "bd-col-1",
				Title:    "shadowed durable empty-type session",
				Status:   "open",
				Type:     "",
				Labels:   []string{session.LabelSession},
				Metadata: map[string]string{"alias": "rig/sky", "session_name": "runtime-sky"},
			}},
			ephemeral: []beads.Bead{{
				ID:        "bd-col-1",
				Title:     "canonical ephemeral task",
				Status:    "open",
				Type:      "task",
				Ephemeral: true,
				Metadata:  map[string]string{},
			}},
		}
		store := beads.NewBdStore(t.TempDir(), cli.run)

		_, err := session.NewStore(beads.SessionStore{Store: store}).ResolveMailboxAddress("rig/sky", false)
		if !errors.Is(err, session.ErrSessionNotFound) {
			t.Fatalf("ResolveMailboxAddress(rig/sky) err = %v, want ErrSessionNotFound (ephemeral task shadows durable session)", err)
		}
		if len(cli.updates) != 0 {
			t.Fatalf("unexpected bd update calls on shadowed durable row: %v", cli.updates)
		}
		if id, err := session.ResolveSessionID(store, "rig/sky"); !errors.Is(err, session.ErrSessionNotFound) {
			t.Fatalf("ResolveSessionID(rig/sky) = (%q, %v), want ErrSessionNotFound", id, err)
		}
	})

	t.Run("durable_task_shadowed_by_ephemeral_session", func(t *testing.T) {
		cli := &fakeBdCLIState{
			durable: []beads.Bead{{
				ID:       "bd-col-2",
				Title:    "shadowed durable task",
				Status:   "open",
				Type:     "task",
				Metadata: map[string]string{},
			}},
			ephemeral: []beads.Bead{{
				ID:        "bd-col-2",
				Title:     "canonical ephemeral session",
				Status:    "open",
				Type:      session.BeadType,
				Ephemeral: true,
				Labels:    []string{session.LabelSession},
				Metadata:  map[string]string{"alias": "rig/sky", "session_name": "runtime-sky"},
			}},
		}
		store := beads.NewBdStore(t.TempDir(), cli.run)

		info, err := session.NewStore(beads.SessionStore{Store: store}).ResolveMailboxAddress("rig/sky", false)
		if err != nil {
			t.Fatalf("ResolveMailboxAddress(rig/sky) err = %v, want canonical ephemeral session bd-col-2", err)
		}
		if info.ID != "bd-col-2" {
			t.Fatalf("ResolveMailboxAddress(rig/sky) ID = %q, want bd-col-2", info.ID)
		}
		id, err := session.ResolveSessionID(store, "rig/sky")
		if err != nil || id != "bd-col-2" {
			t.Fatalf("ResolveSessionID(rig/sky) = (%q, %v), want (bd-col-2, nil)", id, err)
		}
	})
}

type repairBetweenLegsStore struct {
	beads.Store
	targetID string
	matchKey string
	repaired bool
}

func (s *repairBetweenLegsStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	rows, err := s.Store.List(q)
	if err == nil && !s.repaired && q.Metadata[s.matchKey] != "" {
		s.repaired = true
		typ := session.BeadType
		_ = s.Update(s.targetID, beads.UpdateOpts{Type: &typ})
	}
	return rows, err
}

// TestResolveSession_ConcurrentEmptyTypeRepairBetweenLegsNotMissed verifies that
// repairing an empty-type session bead between the two narrowed reads does not
// cause both queries to miss its alias or session_name.
func TestResolveSession_ConcurrentEmptyTypeRepairBetweenLegsNotMissed(t *testing.T) {
	t.Run("alias_availability_still_refuses", func(t *testing.T) {
		inner := beads.NewMemStore()
		target := newEmptyTypeSessionBead(t, inner, map[string]string{
			"alias": "raced-alias",
		})
		hooked := &repairBetweenLegsStore{Store: inner, targetID: target.ID, matchKey: "alias"}

		err := session.EnsureAliasAvailable(hooked, "raced-alias", "")
		if !errors.Is(err, session.ErrSessionAliasExists) {
			t.Fatalf("EnsureAliasAvailable(raced-alias) err = %v, want ErrSessionAliasExists", err)
		}
	})

	t.Run("resolve_session_id_still_finds_repaired_holder", func(t *testing.T) {
		inner := beads.NewMemStore()
		target := newEmptyTypeSessionBead(t, inner, map[string]string{
			"session_name": "raced-name",
		})
		hooked := &repairBetweenLegsStore{Store: inner, targetID: target.ID, matchKey: "session_name"}

		id, err := session.ResolveSessionID(hooked, "raced-name")
		if err != nil {
			t.Fatalf("ResolveSessionID(raced-name) err = %v, want %q", err, target.ID)
		}
		if id != target.ID {
			t.Fatalf("ResolveSessionID(raced-name) = %q, want %q", id, target.ID)
		}
	})
}

type historicalSessionStore struct {
	beads.Store
	candidates []beads.Bead
	reads      int
	failAfter  int
}

func (s *historicalSessionStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if len(q.IDs) == 0 {
		if q.Type == session.BeadType {
			return s.candidates, nil
		}
		return nil, nil
	}
	s.reads++
	if len(q.IDs) >= 32766 || !q.Live || !q.IncludeClosed || q.TierMode != beads.TierBoth {
		return nil, fmt.Errorf("invalid ownership read of %d IDs (live=%v, closed=%v, tier=%v)", len(q.IDs), q.Live, q.IncludeClosed, q.TierMode)
	}
	if s.failAfter > 0 && s.reads > s.failAfter {
		return nil, errors.New("later batch failed")
	}
	owners := make([]beads.Bead, len(q.IDs))
	for i, id := range q.IDs {
		// The two remaining holders straddle the batch boundary.
		owners[i].ID = id
		if id == s.candidates[0].ID {
			owners[i] = s.candidates[0]
		}
		if last := s.candidates[len(s.candidates)-1]; id == last.ID {
			owners[i] = last
		}
	}
	return owners, nil
}

func TestSessionOwnershipBatchesAboveSQLiteVariableLimit(t *testing.T) {
	filter := map[string]string{"template": "historical"}
	store := &historicalSessionStore{Store: beads.NewMemStore(), candidates: make([]beads.Bead, 32767)}
	for i := range store.candidates {
		store.candidates[i] = beads.Bead{ID: fmt.Sprintf("bd-%d", i), Type: session.BeadType, Status: "closed", Metadata: filter}
	}
	store.candidates[len(store.candidates)-1].CreatedAt = time.Unix(100, 0)
	got, err := session.ExactMetadataSessionCandidates(store, true, filter)
	if err != nil || len(got) != 2 || got[0].ID != "bd-32766" || got[1].ID != "bd-0" || store.reads < 2 {
		t.Fatalf("ownership reads=%d, matches=%d, err=%v, want both holders newest first", store.reads, len(got), err)
	}
	store.reads, store.failAfter = 0, 1
	if got, err := session.ExactMetadataSessionCandidates(store, true, filter); err == nil || !strings.Contains(err.Error(), "later batch failed") || len(got) != 0 {
		t.Fatalf("matches=%d, err=%v, want later batch failure and no partial answer", len(got), err)
	}

	// This store returns owners in request order, regardless of priority.
	// Only the merged result uses bd's default ordering.
	for _, tc := range []struct {
		count int
		first string
	}{
		{30000, "bd-0"},
		{30001, "bd-30000"},
	} {
		boundary := &historicalSessionStore{Store: store.Store, candidates: store.candidates[:tc.count]}
		boundary.candidates[tc.count-1].Priority = new(1)
		got, err := session.ExactMetadataSessionCandidates(boundary, true, filter)
		if err != nil || len(got) != 2 || got[0].ID != tc.first {
			t.Errorf("%d candidates: got %d matches, err=%v, want %s first", tc.count, len(got), err, tc.first)
		}
	}
}

type listAndGetCountingStore struct {
	beads.Store
	listCalls []beads.ListQuery
	getCalls  []string
}

func (s *listAndGetCountingStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.listCalls = append(s.listCalls, q)
	return s.Store.List(q)
}

func (s *listAndGetCountingStore) Get(id string) (beads.Bead, error) {
	s.getCalls = append(s.getCalls, id)
	return s.Store.Get(id)
}

// TestEnsureSessionNameAvailable_BatchesHistoricalHolderOwnershipReads verifies
// that checking a name with many historical holders resolves canonical ownership
// in a batched ID-scoped List rather than serial per-holder Get calls.
func TestEnsureSessionNameAvailable_BatchesHistoricalHolderOwnershipReads(t *testing.T) {
	inner := beads.NewMemStore()
	const holders = 200
	for i := 0; i < holders; i++ {
		b, err := inner.Create(beads.Bead{
			Type:     session.BeadType,
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"session_name": "historical-held"},
		})
		if err != nil {
			t.Fatalf("Create holder %d: %v", i, err)
		}
		if err := inner.Close(b.ID); err != nil {
			t.Fatalf("Close holder %d: %v", i, err)
		}
	}

	spy := &listAndGetCountingStore{Store: inner}
	err := session.EnsureSessionNameAvailableWithConfig(spy, nil, "historical-held", "")
	if !errors.Is(err, session.ErrSessionNameExists) {
		t.Fatalf("EnsureSessionNameAvailableWithConfig err = %v, want ErrSessionNameExists", err)
	}
	if len(spy.getCalls) != 0 {
		t.Fatalf("Get calls = %d, want 0 (ownership reads must be batched, not serial Get per historical holder)", len(spy.getCalls))
	}
	if len(spy.listCalls) > 15 {
		t.Fatalf("List calls = %d, want small bounded constant (<= 15)", len(spy.listCalls))
	}
}

// TestResolveSession_BdStoreKeepsBdListOrderAcrossTypedAndEmptyTypeLegs is the
// gate r1 MAJOR 3 sequence: two open, equal-priority sessions for one template
// with different runtime names and no agent_name or pool metadata, the newer
// typed and the older empty-type with gc:session. One metadata bd list answers
// newest first, so the base picked the newer record; the two-leg lookup must
// answer in that same order on every call, before and after the older record's
// type is repaired.
func TestResolveSession_BdStoreKeepsBdListOrderAcrossTypedAndEmptyTypeLegs(t *testing.T) {
	older := beads.Bead{
		ID:        "bd-older",
		Title:     "older empty-type session",
		Status:    "open",
		CreatedAt: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC),
		Labels:    []string{session.LabelSession},
		Metadata:  map[string]string{"template": "frontend/worker", "session_name": "frontend-worker-old"},
	}
	newer := beads.Bead{
		ID:        "bd-newer",
		Title:     "newer typed session",
		Status:    "open",
		Type:      session.BeadType,
		CreatedAt: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC),
		Labels:    []string{session.LabelSession},
		Metadata:  map[string]string{"template": "frontend/worker", "session_name": "frontend-worker-new"},
	}
	cli := &fakeBdCLIState{durable: []beads.Bead{older, newer}}
	store := beads.NewBdStore(t.TempDir(), cli.run)

	for call := 1; call <= 2; call++ {
		got, err := session.ExactMetadataSessionCandidates(store, false, map[string]string{"template": "frontend/worker"})
		if err != nil {
			t.Fatalf("call %d: ExactMetadataSessionCandidates: %v", call, err)
		}
		if len(got) != 2 || got[0].ID != newer.ID || got[1].ID != older.ID {
			ids := make([]string, len(got))
			for i, b := range got {
				ids[i] = b.ID
			}
			t.Fatalf("call %d: candidate order = %v, want [%s %s] (bd list's newest-first order)", call, ids, newer.ID, older.ID)
		}
		if call == 1 {
			// Apply the repair the first call issued, as bd would.
			for i := range cli.durable {
				if cli.durable[i].ID == older.ID {
					cli.durable[i].Type = session.BeadType
				}
			}
		}
	}
	for _, c := range cli.calls {
		if c[0] == "show" {
			t.Fatalf("lookup ran bd show (moves .beads/last-touched): %v", c)
		}
	}
}

// omitOnIDReadStore drops omitID from every exact-ID List, as an incomplete
// ownership read would, while the metadata candidate reads still see it.
type omitOnIDReadStore struct {
	beads.Store
	omitID string
}

func (s *omitOnIDReadStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	rows, err := s.Store.List(q)
	if err != nil || len(q.IDs) == 0 {
		return rows, err
	}
	kept := rows[:0]
	for _, b := range rows {
		if b.ID != s.omitID {
			kept = append(kept, b)
		}
	}
	return kept, nil
}

// TestSessionOwnershipFailsClosedWhenReReadOmitsCandidate is gate r1 MAJOR 1:
// a candidate the metadata reads found and the ownership re-read did not return
// is never taken as absent. The lookup fails instead, so a live holder's name
// is never released by an incomplete read.
func TestSessionOwnershipFailsClosedWhenReReadOmitsCandidate(t *testing.T) {
	t.Run("sole_live_holder_omitted", func(t *testing.T) {
		inner := beads.NewMemStore()
		live, err := inner.Create(beads.Bead{
			Type:     session.BeadType,
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"session_name": "worker"},
		})
		if err != nil {
			t.Fatalf("Create(live): %v", err)
		}
		store := &omitOnIDReadStore{Store: inner, omitID: live.ID}

		if err := session.EnsureSessionNameAvailableWithConfigForOwner(store, nil, "worker", "", ""); !errors.Is(err, session.ErrSessionLookupIncomplete) {
			t.Fatalf("EnsureSessionNameAvailable(worker) err = %v, want ErrSessionLookupIncomplete while the live holder's read is missing", err)
		}
		if id, err := session.ResolveSessionID(store, "worker"); !errors.Is(err, session.ErrSessionLookupIncomplete) {
			t.Fatalf("ResolveSessionID(worker) = (%q, %v), want ErrSessionLookupIncomplete, not a result or not-found", id, err)
		}
	})

	t.Run("live_holder_omitted_closed_holder_returned", func(t *testing.T) {
		inner := beads.NewMemStore()
		closed, err := inner.Create(beads.Bead{
			Type:     session.BeadType,
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"session_name": "worker", "manual_session": "true"},
		})
		if err != nil {
			t.Fatalf("Create(closed): %v", err)
		}
		if err := inner.Close(closed.ID); err != nil {
			t.Fatalf("Close(closed): %v", err)
		}
		live, err := inner.Create(beads.Bead{
			Type:     session.BeadType,
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"session_name": "worker"},
		})
		if err != nil {
			t.Fatalf("Create(live): %v", err)
		}
		store := &omitOnIDReadStore{Store: inner, omitID: live.ID}

		err = session.EnsureSessionNameAvailableWithConfigForOwner(store, nil, "worker", "", "")
		if !errors.Is(err, session.ErrSessionLookupIncomplete) {
			t.Fatalf("EnsureSessionNameAvailable(worker) err = %v, want ErrSessionLookupIncomplete", err)
		}
		if !strings.Contains(err.Error(), live.ID) {
			t.Fatalf("EnsureSessionNameAvailable(worker) err = %v, want it to name the unread holder %s", err, live.ID)
		}
	})
}
