package session

import (
	"errors"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

type liveRecordGetCountingStore struct {
	*beads.MemStore
	gets   int
	getErr error
}

func (s *liveRecordGetCountingStore) Get(id string) (beads.Bead, error) {
	s.gets++
	if s.getErr != nil {
		return beads.Bead{}, s.getErr
	}
	return s.MemStore.Get(id)
}

func canonicalNamedSessionBead(identity, sessionName string) beads.Bead {
	return beads.Bead{
		Title:  identity,
		Type:   BeadType,
		Labels: []string{LabelSession},
		Metadata: map[string]string{
			NamedSessionMetadataKey:      "true",
			NamedSessionIdentityMetadata: identity,
			"session_name":               sessionName,
			"template":                   identity,
			"continuation_epoch":         "3",
		},
	}
}

func TestCanonicalConfiguredNamedSessionRecordAcceptsTheCanonicalHolder(t *testing.T) {
	store := &liveRecordGetCountingStore{MemStore: beads.NewMemStore()}
	created, err := store.Create(canonicalNamedSessionBead("mayor", "mayor"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	spec := NamedSessionSpec{Identity: "mayor", SessionName: "mayor"}

	info, ok, err := CanonicalConfiguredNamedSessionRecord(store, spec, " "+created.ID+" ")
	if err != nil || !ok {
		t.Fatalf("CanonicalConfiguredNamedSessionRecord = ok %v, err %v; want the canonical holder", ok, err)
	}
	if info.ID != created.ID || info.SessionName != "mayor" || info.ContinuationEpoch != "3" || !info.ConfiguredNamedSession {
		t.Fatalf("info = %+v, want the bead's record", info)
	}
	if store.gets != 1 {
		t.Fatalf("store Gets = %d, want exactly 1", store.gets)
	}
}

func TestCanonicalConfiguredNamedSessionRecordRejectsNonCanonicalBeads(t *testing.T) {
	spec := NamedSessionSpec{Identity: "mayor", SessionName: "mayor"}
	cases := []struct {
		name   string
		mutate func(b *beads.Bead)
		close  bool
	}{
		{name: "another identity", mutate: func(b *beads.Bead) { b.Metadata[NamedSessionIdentityMetadata] = "deputy" }},
		{name: "not flagged as configured", mutate: func(b *beads.Bead) { delete(b.Metadata, NamedSessionMetadataKey) }},
		{name: "another runtime name", mutate: func(b *beads.Bead) { b.Metadata["session_name"] = "mayor-2" }},
		{name: "not continuity eligible", mutate: func(b *beads.Bead) { b.Metadata["continuity_eligible"] = "false" }},
		{name: "closing", mutate: func(b *beads.Bead) { b.Metadata["state"] = "closing" }},
		{name: "not a session bead", mutate: func(b *beads.Bead) { b.Type = "task"; b.Labels = nil }},
		{name: "closed", close: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &liveRecordGetCountingStore{MemStore: beads.NewMemStore()}
			b := canonicalNamedSessionBead("mayor", "mayor")
			if tc.mutate != nil {
				tc.mutate(&b)
			}
			created, err := store.Create(b)
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if tc.close {
				if err := store.Close(created.ID); err != nil {
					t.Fatalf("Close: %v", err)
				}
			}
			info, ok, err := CanonicalConfiguredNamedSessionRecord(store, spec, created.ID)
			if err != nil {
				t.Fatalf("CanonicalConfiguredNamedSessionRecord: %v", err)
			}
			if ok {
				t.Fatalf("accepted %+v as the canonical holder", info)
			}
		})
	}
}

func TestCanonicalConfiguredNamedSessionRecordAbsentAndEmpty(t *testing.T) {
	spec := NamedSessionSpec{Identity: "mayor", SessionName: "mayor"}
	store := &liveRecordGetCountingStore{MemStore: beads.NewMemStore()}
	if _, ok, err := CanonicalConfiguredNamedSessionRecord(store, spec, "gc-404"); err != nil || ok {
		t.Fatalf("absent bead = ok %v, err %v; want not ok and no error", ok, err)
	}
	if _, ok, err := CanonicalConfiguredNamedSessionRecord(store, spec, "  "); err != nil || ok {
		t.Fatalf("empty id = ok %v, err %v; want not ok and no error", ok, err)
	}
	if _, ok, err := CanonicalConfiguredNamedSessionRecord(store, NamedSessionSpec{Identity: "mayor"}, "gc-1"); err != nil || ok {
		t.Fatalf("spec without a runtime name = ok %v, err %v; want not ok and no error", ok, err)
	}
	if store.gets != 1 {
		t.Fatalf("store Gets = %d, want 1 (only the absent bead is read)", store.gets)
	}
}

func TestCanonicalConfiguredNamedSessionRecordReturnsStoreErrors(t *testing.T) {
	spec := NamedSessionSpec{Identity: "mayor", SessionName: "mayor"}
	boom := errors.New("dolt unreachable")
	store := &liveRecordGetCountingStore{MemStore: beads.NewMemStore(), getErr: boom}
	_, ok, err := CanonicalConfiguredNamedSessionRecord(store, spec, "gc-1")
	if ok || !errors.Is(err, boom) {
		t.Fatalf("CanonicalConfiguredNamedSessionRecord = ok %v, err %v; want the store error", ok, err)
	}
}
