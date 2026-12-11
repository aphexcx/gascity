package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// manualTriggerFixture is a city with one rig ("frontend", prefix "fe") and
// one single-session agent in it. Its only session is a manual one (created by
// hand, not by pool demand) whose trigger names a bead in the rig's store. That
// is the shape a build lane takes after the pool resumed it on a rig ticket:
// the pool path stamped gc.trigger_bead_id/gc.trigger_bead_store_ref while the
// lane held the ticket, and once the ticket ends no pool request names the
// session again, so only the open-session backfill in buildDesiredState sees it.
type manualTriggerFixture struct {
	cityPath  string
	cfg       *config.City
	cityStore *beads.MemStore
	rigStore  *beads.MemStore
	sessionID string
}

var errBackendUnavailableForTest = errors.New("backend unavailable")

const (
	manualTriggerSessionName = "s-frontend-worker-manual"
	manualTriggerTemplate    = "frontend/worker"
)

func newManualTriggerFixture(t *testing.T, trigger beads.Bead, sessionMetadata map[string]string) manualTriggerFixture {
	t.Helper()
	cityPath := t.TempDir()
	rigPath := filepath.Join(cityPath, "frontend")
	if err := os.MkdirAll(rigPath, 0o755); err != nil {
		t.Fatalf("mkdir rig: %v", err)
	}
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Rigs:      []config.Rig{{Name: "frontend", Path: rigPath, Prefix: "fe"}},
		Agents: []config.Agent{{
			Name:              "worker",
			Dir:               "frontend",
			StartCommand:      "true",
			MaxActiveSessions: intPtr(1),
			ScaleCheck:        "printf 0",
		}},
	}
	rigStore := beads.NewMemStore()
	rigStore.IDPrefix = "fe"
	if trigger.ID != "" {
		if _, err := rigStore.Create(trigger); err != nil {
			t.Fatalf("create rig trigger bead: %v", err)
		}
		if trigger.Status == "closed" {
			if err := rigStore.Close(trigger.ID); err != nil {
				t.Fatalf("close rig trigger bead: %v", err)
			}
		}
	}
	metadata := map[string]string{
		"template":       manualTriggerTemplate,
		"agent_name":     manualTriggerTemplate,
		"session_name":   manualTriggerSessionName,
		"state":          "asleep",
		"session_origin": "manual",
		"manual_session": "true",
	}
	for k, v := range sessionMetadata {
		metadata[k] = v
	}
	cityStore := beads.NewMemStore()
	sess, err := cityStore.Create(beads.Bead{
		Title:    manualTriggerTemplate,
		Type:     sessionBeadType,
		Labels:   []string{sessionBeadLabel, "agent:" + manualTriggerTemplate, "template:" + manualTriggerTemplate},
		Metadata: metadata,
	})
	if err != nil {
		t.Fatalf("create session bead: %v", err)
	}
	return manualTriggerFixture{cityPath: cityPath, cfg: cfg, cityStore: cityStore, rigStore: rigStore, sessionID: sess.ID}
}

func (f manualTriggerFixture) build(t *testing.T, rigStores map[string]beads.Store) (DesiredStateResult, string) {
	t.Helper()
	snapshot, err := loadSessionBeadSnapshot(f.cityStore)
	if err != nil {
		t.Fatalf("load session snapshot: %v", err)
	}
	var stderr bytes.Buffer
	result := buildDesiredStateWithSessionBeads("test-city", f.cityPath, time.Now().UTC(), f.cfg, runtime.NewFake(), f.cityStore, rigStores, snapshot, nil, &stderr)
	return result, stderr.String()
}

func (f manualTriggerFixture) sessionMetadata(t *testing.T) map[string]string {
	t.Helper()
	b, err := f.cityStore.Get(f.sessionID)
	if err != nil {
		t.Fatalf("get session bead: %v", err)
	}
	return b.Metadata
}

func rigTriggerStamp(triggerID string) map[string]string {
	return map[string]string{
		beadmeta.TriggerBeadIDMetadataKey:       triggerID,
		beadmeta.TriggerBeadStoreRefMetadataKey: "rig:frontend",
		beadmeta.CurrentClaimBeadIDMetadataKey:  triggerID,
	}
}

// TestBuildDesiredState_ManualSessionClearsClosedRigTrigger is the reported
// loop: a lane closed its rig ticket, the stamp survived, and every wake
// re-aimed pre_start (GC_TRIGGER_BEAD_ID) at the closed ticket's branch, where
// the worktree claim guard refused all other routed work. The target is read
// from the rig store its ref names, judged closed, and the whole trigger
// cluster -- plus the claim stamp naming the same bead -- is cleared.
func TestBuildDesiredState_ManualSessionClearsClosedRigTrigger(t *testing.T) {
	f := newManualTriggerFixture(t,
		beads.Bead{ID: "fe-1", Title: "finished ticket", Type: "task", Status: "closed"},
		rigTriggerStamp("fe-1"))

	result, stderr := f.build(t, map[string]beads.Store{"frontend": f.rigStore})

	tp, ok := result.State[manualTriggerSessionName]
	if !ok {
		t.Fatalf("desired state missing manual session %q; keys=%v stderr=%q", manualTriggerSessionName, mapKeys(result.State), stderr)
	}
	if got := tp.Env["GC_TRIGGER_BEAD_ID"]; got != "" {
		t.Errorf("GC_TRIGGER_BEAD_ID = %q, want unset once the rig ticket is closed", got)
	}
	if got := tp.Env["GC_WORKTREE_BEAD_ID"]; got != "" {
		t.Errorf("GC_WORKTREE_BEAD_ID = %q, want unset once the rig ticket is closed", got)
	}
	meta := f.sessionMetadata(t)
	for _, key := range []string{
		beadmeta.TriggerBeadIDMetadataKey,
		beadmeta.TriggerBeadStoreRefMetadataKey,
		beadmeta.CurrentClaimBeadIDMetadataKey,
	} {
		if v := meta[key]; v != "" {
			t.Errorf("durable %s = %q, want cleared", key, v)
		}
	}
}

// TestBuildDesiredState_ManualSessionClearsAbsentRigTrigger: a trigger whose
// bead no longer exists in the rig store is as stale as a closed one.
func TestBuildDesiredState_ManualSessionClearsAbsentRigTrigger(t *testing.T) {
	f := newManualTriggerFixture(t, beads.Bead{}, rigTriggerStamp("fe-404"))

	f.build(t, map[string]beads.Store{"frontend": f.rigStore})

	meta := f.sessionMetadata(t)
	if v := meta[beadmeta.TriggerBeadIDMetadataKey]; v != "" {
		t.Errorf("durable trigger = %q, want cleared for an absent rig bead", v)
	}
	if v := meta[beadmeta.TriggerBeadStoreRefMetadataKey]; v != "" {
		t.Errorf("durable trigger store ref = %q, want cleared", v)
	}
}

// TestBuildDesiredState_ManualSessionClearsRigTriggerClaimedByAnotherSession:
// a ticket another session or a person now holds no longer belongs to this
// lane, so the lane's worktree must not be re-aimed at it. A hand claim
// (bd update --claim) stamps no gc.session_id; its assignee is the claim.
func TestBuildDesiredState_ManualSessionClearsRigTriggerClaimedByAnotherSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger beads.Bead
	}{
		{
			name: "claimed by another session",
			trigger: beads.Bead{
				ID: "fe-1", Title: "handed-over ticket", Type: "task", Status: "in_progress",
				Assignee: "other-session",
				Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "other-session"},
			},
		},
		{
			name: "claimed by hand without a session stamp",
			trigger: beads.Bead{
				ID: "fe-1", Title: "hand-claimed ticket", Type: "task", Status: "in_progress",
				Assignee: "hand-claimer",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newManualTriggerFixture(t, tc.trigger, rigTriggerStamp("fe-1"))

			f.build(t, map[string]beads.Store{"frontend": f.rigStore})

			meta := f.sessionMetadata(t)
			if v := meta[beadmeta.TriggerBeadIDMetadataKey]; v != "" {
				t.Errorf("durable trigger = %q, want cleared for a ticket someone else claimed", v)
			}
			if v := meta[beadmeta.CurrentClaimBeadIDMetadataKey]; v != "" {
				t.Errorf("durable current claim = %q, want cleared with the trigger it matched", v)
			}
		})
	}
}

// TestBuildDesiredState_ManualSessionKeepsOwnOpenRigTrigger is the must-not:
// a lane in the middle of its own rig ticket stays bound to it.
func TestBuildDesiredState_ManualSessionKeepsOwnOpenRigTrigger(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger func(sessionID string) beads.Bead
	}{
		{
			name: "claimed by this session",
			trigger: func(string) beads.Bead {
				return beads.Bead{ID: "fe-1", Title: "own ticket", Type: "task", Status: "in_progress", Assignee: manualTriggerTemplate}
			},
		},
		{
			// A trigger stamped before the claim (a re-aim by sling --reassign,
			// or a pool dispatch) looks like this: routed, open, unassigned.
			name: "routed and not yet claimed",
			trigger: func(string) beads.Bead {
				return beads.Bead{
					ID: "fe-1", Title: "next ticket", Type: "task", Status: "open",
					Metadata: map[string]string{"gc.routed_to": manualTriggerTemplate},
				}
			},
		},
		{
			// A reopened or released ticket keeps the gc.session_id of the
			// session that last claimed it; that past claim is not a live one.
			name: "reopened after another session's claim",
			trigger: func(string) beads.Bead {
				return beads.Bead{
					ID: "fe-1", Title: "reopened ticket", Type: "task", Status: "open",
					Metadata: map[string]string{
						"gc.routed_to":                manualTriggerTemplate,
						beadmeta.SessionIDMetadataKey: "ss-old",
					},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newManualTriggerFixture(t, tc.trigger(""), rigTriggerStamp("fe-1"))
			rigRec := beadstest.NewRecordingStore(f.rigStore)

			result, stderr := f.build(t, map[string]beads.Store{"frontend": rigRec})

			tp, ok := result.State[manualTriggerSessionName]
			if !ok {
				t.Fatalf("desired state missing manual session %q; keys=%v stderr=%q", manualTriggerSessionName, mapKeys(result.State), stderr)
			}
			if got := tp.Env["GC_TRIGGER_BEAD_ID"]; got != "fe-1" {
				t.Errorf("GC_TRIGGER_BEAD_ID = %q, want fe-1 kept", got)
			}
			meta := f.sessionMetadata(t)
			if v := meta[beadmeta.TriggerBeadIDMetadataKey]; v != "fe-1" {
				t.Errorf("durable trigger = %q, want fe-1 kept", v)
			}
			if v := meta[beadmeta.TriggerBeadStoreRefMetadataKey]; v != "rig:frontend" {
				t.Errorf("durable trigger store ref = %q, want rig:frontend kept", v)
			}
			if v := meta[beadmeta.CurrentClaimBeadIDMetadataKey]; v != "fe-1" {
				t.Errorf("durable current claim = %q, want fe-1 kept", v)
			}
		})
	}
}

// TestBuildDesiredState_ManualSessionKeepsRigTriggerWhenRigStoreUnreadable:
// a stamp whose store cannot be read is never cleared on a guess, whether the
// rig store is not open here at all or its read fails.
func TestBuildDesiredState_ManualSessionKeepsRigTriggerWhenRigStoreUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rigStores func(f manualTriggerFixture) map[string]beads.Store
	}{
		{name: "no rig stores", rigStores: func(manualTriggerFixture) map[string]beads.Store { return nil }},
		{name: "different rig only", rigStores: func(f manualTriggerFixture) map[string]beads.Store {
			return map[string]beads.Store{"backend": f.rigStore}
		}},
		{name: "rig read fails", rigStores: func(f manualTriggerFixture) map[string]beads.Store {
			return map[string]beads.Store{"frontend": &failingGetStore{Store: f.rigStore, failID: "fe-1", err: errBackendUnavailableForTest}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newManualTriggerFixture(t,
				beads.Bead{ID: "fe-1", Title: "finished ticket", Type: "task", Status: "closed"},
				rigTriggerStamp("fe-1"))
			cityRec := beadstest.NewRecordingStore(f.cityStore)
			snapshot, err := loadSessionBeadSnapshot(f.cityStore)
			if err != nil {
				t.Fatalf("load session snapshot: %v", err)
			}

			buildDesiredStateWithSessionBeads("test-city", f.cityPath, time.Now().UTC(), f.cfg, runtime.NewFake(), cityRec, tc.rigStores(f), snapshot, nil, &bytes.Buffer{})

			meta := f.sessionMetadata(t)
			if v := meta[beadmeta.TriggerBeadIDMetadataKey]; v != "fe-1" {
				t.Errorf("durable trigger = %q, want fe-1 kept when its store cannot be read", v)
			}
			if v := meta[beadmeta.CurrentClaimBeadIDMetadataKey]; v != "fe-1" {
				t.Errorf("durable current claim = %q, want fe-1 kept", v)
			}
			for _, call := range cityRec.CallsForOp("Update") {
				if call.ID == f.sessionID {
					t.Errorf("session bead updated (%+v), want no write when the trigger's store cannot be read", call)
				}
			}
		})
	}
}

// TestBuildDesiredState_ManualSessionLeavesUnrelatedCurrentClaim: the claim
// stamp is cleared only when it names the same stale bead as the trigger; a
// claim on a different bead is not this check's to judge.
func TestBuildDesiredState_ManualSessionLeavesUnrelatedCurrentClaim(t *testing.T) {
	stamp := rigTriggerStamp("fe-1")
	stamp[beadmeta.CurrentClaimBeadIDMetadataKey] = "fe-2"
	f := newManualTriggerFixture(t,
		beads.Bead{ID: "fe-1", Title: "finished ticket", Type: "task", Status: "closed"},
		stamp)

	f.build(t, map[string]beads.Store{"frontend": f.rigStore})

	meta := f.sessionMetadata(t)
	if v := meta[beadmeta.TriggerBeadIDMetadataKey]; v != "" {
		t.Errorf("durable trigger = %q, want cleared", v)
	}
	if v := meta[beadmeta.CurrentClaimBeadIDMetadataKey]; v != "fe-2" {
		t.Errorf("durable current claim = %q, want fe-2 untouched", v)
	}
}
