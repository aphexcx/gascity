package session_test

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

// assertTypedThenEmptySessionQueries checks that every metadata lookup in calls
// came in typed-first + separate empty-type+label pairs on TierBoth, never as
// an unfiltered scan over all open beads.
func assertTypedThenEmptySessionQueries(t *testing.T, calls []beads.ListQuery, wantKey, wantValue string) {
	t.Helper()
	if len(calls) < 2 || len(calls)%2 != 0 {
		t.Fatalf("List calls = %d (%+v), want non-empty even count of (typed, empty-type+label) pairs", len(calls), calls)
	}
	foundPair := false
	for i := 0; i < len(calls); i += 2 {
		typed := calls[i]
		empty := calls[i+1]
		if typed.Type != session.BeadType || typed.EmptyType || typed.Label != "" {
			t.Errorf("pair %d leg 1 (typed): Type=%q EmptyType=%v Label=%q, want Type=%q EmptyType=false Label=%q (query=%+v)",
				i/2, typed.Type, typed.EmptyType, typed.Label, session.BeadType, "", typed)
		}
		if empty.Type != "" || !empty.EmptyType || empty.Label != session.LabelSession {
			t.Errorf("pair %d leg 2 (empty-type): Type=%q EmptyType=%v Label=%q, want Type=%q EmptyType=true Label=%q (query=%+v)",
				i/2, empty.Type, empty.EmptyType, empty.Label, "", session.LabelSession, empty)
		}
		if typed.Status == "open" && !typed.ExactStatus {
			t.Errorf("pair %d leg 1 open query missing ExactStatus=true: %+v", i/2, typed)
		}
		if empty.Status == "open" && !empty.ExactStatus {
			t.Errorf("pair %d leg 2 open query missing ExactStatus=true: %+v", i/2, empty)
		}
		if typed.TierMode != beads.TierBoth || empty.TierMode != beads.TierBoth {
			t.Errorf("pair %d TierMode = (%v, %v), want (%v, %v)",
				i/2, typed.TierMode, empty.TierMode, beads.TierBoth, beads.TierBoth)
		}
		if !reflect.DeepEqual(typed.Metadata, empty.Metadata) || len(typed.Metadata) == 0 {
			t.Errorf("pair %d Metadata mismatch: leg1=%v leg2=%v", i/2, typed.Metadata, empty.Metadata)
		}
		if wantKey != "" && typed.Metadata[wantKey] == wantValue {
			foundPair = true
		}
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
		// Exact ID miss -> session_name (2 legs) -> alias (2 legs).
		if len(store.listCalls) != 4 {
			t.Fatalf("List calls = %d, want 4 (typed + empty-type for session_name, then alias): %+v", len(store.listCalls), store.listCalls)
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
