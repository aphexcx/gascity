package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

const (
	endedSessionID     = "s-ended"
	endedSessionName   = "worker-s-ended"
	nextSessionID      = "s-next"
	nextSessionName    = "worker-s-next"
	endedSessionIDKey  = "gc.ended_session_id"
	endedSessionWhyKey = "gc.ended_session_reason"
)

var endedSessionNow = time.Date(2026, 4, 18, 12, 0, 0, 0, time.UTC)

// seedHeldTicket creates a session and a routed ticket that session holds in
// status, stamped the way `gc hook --claim` stamps a claim.
func seedHeldTicket(t *testing.T, store beads.Store, status string) (sessionBead, ticket beads.Bead) {
	t.Helper()
	sessionBead, err := store.Create(beads.Bead{
		ID:     endedSessionID,
		Title:  "worker",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name": endedSessionName,
			"template":     "worker",
		},
	})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	ticket, err = store.Create(beads.Bead{
		Title:    "ticket",
		Assignee: endedSessionName,
		Metadata: map[string]string{
			"gc.routed_to":  "worker",
			"gc.session_id": sessionBead.ID,
		},
	})
	if err != nil {
		t.Fatalf("creating the ticket: %v", err)
	}
	if err := store.Update(ticket.ID, beads.UpdateOpts{Status: strPtr(status)}); err != nil {
		t.Fatalf("setting the ticket %s: %v", status, err)
	}
	return sessionBead, mustGetTicket(t, store, ticket.ID)
}

func mustGetTicket(t *testing.T, store beads.Store, id string) beads.Bead {
	t.Helper()
	b, err := store.Get(id)
	if err != nil {
		t.Fatalf("reading %s: %v", id, err)
	}
	return b
}

// claimAsNextSession runs `gc hook --claim --json` for a new session against
// store and returns the line it printed. stampErr fails the claim's own metadata
// write.
func claimAsNextSession(t *testing.T, store beads.Store, ticketID string, stampErr error) map[string]any {
	t.Helper()
	ops := hookClaimOps{
		Runner: func(string, string) (string, error) {
			b := mustGetTicket(t, store, ticketID)
			row, err := json.Marshal([]map[string]any{{
				"id": b.ID, "status": b.Status, "assignee": b.Assignee, "metadata": b.Metadata,
			}})
			return string(row), err
		},
		Claim: func(_ context.Context, _ string, _ []string, id, assignee string) (beads.Bead, bool, error) {
			if err := store.Update(id, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: &assignee}); err != nil {
				return beads.Bead{}, false, err
			}
			b, err := store.Get(id)
			return b, true, err
		},
		ResolveWorkBranch: func(hookClaimWorkTree) string { return "" },
		ResolveSession:    func(string) session.Info { return session.Info{} },
		StampWorkMeta: func(_ context.Context, _ string, _ []string, id, _ string, patch map[string]string) error {
			if stampErr != nil {
				return stampErr
			}
			return store.Update(id, beads.UpdateOpts{Metadata: patch})
		},
		ReadWorkMeta: func(_ context.Context, _ string, _ []string, id, _ string) (beads.Bead, error) {
			return store.Get(id)
		},
		PublishRunMap:     noopPublishRunMap,
		StampSessionClaim: noopStampSessionClaim,
	}
	opts := hookClaimOptions{
		Assignee:           nextSessionName,
		IdentityCandidates: []string{nextSessionName},
		RouteTargets:       []string{"worker"},
		Env:                []string{"GC_SESSION_ID=" + nextSessionID, "GC_SESSION_NAME=" + nextSessionName},
		JSON:               true,
	}
	var stdout, stderr bytes.Buffer
	if code := doHookClaim("bd ready --json", "/tmp/work", opts, ops, &stdout, &stderr); code != 0 {
		t.Fatalf("doHookClaim = %d, want 0; stderr=%s", code, stderr.String())
	}
	var line map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &line); err != nil {
		t.Fatalf("the claim line is not JSON: %v\n%s", err, stdout.String())
	}
	raw, err := os.ReadFile(hookClaimResultSchemaPath)
	if err != nil {
		t.Fatalf("reading %s: %v", hookClaimResultSchemaPath, err)
	}
	if err := compileJSONSchema(t, "gc://schemas/hook/result.schema.json", raw).Validate(line); err != nil {
		t.Fatalf("the claim line does not match the published schema: %v\n%s", err, stdout.String())
	}
	return line
}

func wantPreviousSession(t *testing.T, line map[string]any, id, why string) {
	t.Helper()
	if line["previous_session_id"] != id || line["previous_session_end"] != why {
		t.Fatalf("previous_session_id = %v, previous_session_end = %v; want %q and %q\nline: %v",
			line["previous_session_id"], line["previous_session_end"], id, why, line)
	}
}

func wantNoPreviousSession(t *testing.T, line map[string]any) {
	t.Helper()
	for _, key := range []string{"previous_session_id", "previous_session_end"} {
		if value, ok := line[key]; ok {
			t.Fatalf("%s = %v, want the key absent\nline: %v", key, value, line)
		}
	}
}

// Every path on which gc takes an in_progress ticket from a session that ended
// tells the next claimant which session it was and why it ended, once.
func TestHookClaimNamesTheSessionThatEndedHoldingTheTicket(t *testing.T) {
	poolConfig := &config.City{Agents: []config.Agent{{Name: "worker", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(2)}}}
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, store beads.Store, sessionBead, ticket beads.Bead)
		why  string
	}{
		{
			name: "the reconciler closes the session",
			end: func(t *testing.T, store beads.Store, sessionBead, _ beads.Bead) {
				if !closeBead(store, workLegs{}, sessionBead.ID, "stale-session", endedSessionNow, ioDiscard{}) {
					t.Fatal("closeBead = false, want true")
				}
			},
			why: "session stale: no liveness signal beyond threshold",
		},
		{
			name: "a named seat is removed from the config",
			end: func(t *testing.T, store beads.Store, sessionBead, _ beads.Bead) {
				if !retireRemovedConfiguredNamedSessionBead("", nil, store, nil, runtime.NewFake(), sessionBead, endedSessionNow, ioDiscard{}) {
					t.Fatal("retireRemovedConfiguredNamedSessionBead = false, want true")
				}
			},
			why: "removed-configured-named-session",
		},
		{
			name: "a stranded worker is repaired",
			end: func(_ *testing.T, store beads.Store, sessionBead, _ beads.Bead) {
				unclaimWorkAssignedToRetiredSessionInfo("", nil, store, nil, sessionInfoFromBead(sessionBead), "", ioDiscard{})
			},
			why: "session terminated: stranded-repair",
		},
		{
			name: "the session acknowledges its drain with the claim still held",
			end: func(_ *testing.T, store beads.Store, sessionBead, _ beads.Bead) {
				releaseUnexecutedClaimsOnDrainAck("", nil, store, nil, sessionBead, time.Minute, ioDiscard{})
			},
			why: "session acknowledged its drain while it held this work",
		},
		{
			name: "the sweep finds no open session behind the claim",
			end: func(t *testing.T, store beads.Store, _, ticket beads.Bead) {
				if err := store.Close(endedSessionID); err != nil {
					t.Fatalf("closing the session: %v", err)
				}
				if released := releaseOrphanedPoolAssignmentsFromBeads(store, poolConfig, "", nil, []beads.Bead{ticket}, nil, nil, nil); len(released) != 1 {
					t.Fatalf("released = %v, want the ticket", released)
				}
			},
			why: "no open session holds this work any more",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := beads.NewMemStore()
			store.HonorExplicitIDs = true
			sessionBead, ticket := seedHeldTicket(t, store, "in_progress")

			tc.end(t, store, sessionBead, ticket)

			if got := mustGetTicket(t, store, ticket.ID); got.Status != "open" || got.Assignee != "" {
				t.Fatalf("ticket is %s, assigned to %q; want open and unassigned", got.Status, got.Assignee)
			}
			line := claimAsNextSession(t, store, ticket.ID, nil)
			if line["reason"] != "claimed" {
				t.Fatalf("reason = %v, want claimed", line["reason"])
			}
			wantPreviousSession(t, line, endedSessionID, tc.why)

			// The claim took the record off the ticket: the holder's next tick, and
			// whoever claims after its work was closed and reopened, read nothing.
			wantNoPreviousSession(t, claimAsNextSession(t, store, ticket.ID, nil))
			for _, status := range []string{"closed", "open"} {
				if err := store.Update(ticket.ID, beads.UpdateOpts{Status: strPtr(status), Assignee: strPtr("")}); err != nil {
					t.Fatalf("setting the ticket %s: %v", status, err)
				}
			}
			wantNoPreviousSession(t, claimAsNextSession(t, store, ticket.ID, nil))
		})
	}
}

// A session that ended after its ticket was closed, or before it began one that
// was only set aside for it, left nothing behind for the next claimant.
func TestHookClaimNamesNoSessionWhenNoneEndedHoldingTheTicket(t *testing.T) {
	for _, status := range []string{"closed", "open"} {
		t.Run(status, func(t *testing.T) {
			store := beads.NewMemStore()
			store.HonorExplicitIDs = true
			sessionBead, ticket := seedHeldTicket(t, store, status)

			if !closeBead(store, workLegs{}, sessionBead.ID, "drained", endedSessionNow, ioDiscard{}) {
				t.Fatal("closeBead = false, want true")
			}

			got := mustGetTicket(t, store, ticket.ID)
			for _, key := range []string{endedSessionIDKey, endedSessionWhyKey} {
				if value, ok := got.Metadata[key]; ok {
					t.Errorf("%s = %q on a ticket that was %s when the session ended, want no key", key, value, status)
				}
			}
			if err := store.Update(ticket.ID, beads.UpdateOpts{Status: strPtr("open"), Assignee: strPtr("")}); err != nil {
				t.Fatalf("reopening the ticket: %v", err)
			}
			wantNoPreviousSession(t, claimAsNextSession(t, store, ticket.ID, nil))
		})
	}
}

// A ticket that keeps its assignee when its session ends (a configured named
// seat, or work re-homed onto a successor) is adopted, never released. The claim
// then names the session that last claimed it.
func TestHookClaimAdoptionNamesTheEarlierSession(t *testing.T) {
	store := beads.NewMemStore()
	store.HonorExplicitIDs = true
	_, ticket := seedHeldTicket(t, store, "in_progress")
	if err := store.Update(ticket.ID, beads.UpdateOpts{Assignee: strPtr(nextSessionName)}); err != nil {
		t.Fatalf("re-homing the ticket: %v", err)
	}

	line := claimAsNextSession(t, store, ticket.ID, nil)
	if line["reason"] != "existing_assignment" || line["previous_session_id"] != endedSessionID {
		t.Fatalf("reason = %v, previous_session_id = %v; want existing_assignment and %q\nline: %v",
			line["reason"], line["previous_session_id"], endedSessionID, line)
	}
	wantNoPreviousSession(t, claimAsNextSession(t, store, ticket.ID, nil))
}

// endedSessionRecordRefusingStore fails every write that carries the record.
type endedSessionRecordRefusingStore struct {
	*beads.MemStore
	refused int
}

func (s *endedSessionRecordRefusingStore) Update(id string, opts beads.UpdateOpts) error {
	if opts.Metadata[endedSessionIDKey] != "" {
		s.refused++
		return errors.New("the record cannot be written")
	}
	return s.MemStore.Update(id, opts)
}

// The record is a courtesy: a ticket that cannot take it still comes back open,
// its session still ends, and a claim that cannot clear it still lands.
func TestEndedSessionRecordFailureStopsNeitherTheEndNorTheClaim(t *testing.T) {
	t.Run("end", func(t *testing.T) {
		store := &endedSessionRecordRefusingStore{MemStore: beads.NewMemStore()}
		store.HonorExplicitIDs = true
		sessionBead, ticket := seedHeldTicket(t, store, "in_progress")

		if !closeBead(store, workLegs{}, sessionBead.ID, "stale-session", endedSessionNow, ioDiscard{}) {
			t.Fatal("closeBead = false, want true")
		}
		if store.refused == 0 {
			t.Fatal("no write carried the record, so this test proved nothing")
		}
		if got := mustGetTicket(t, store, sessionBead.ID); got.Status != "closed" {
			t.Errorf("session is %s, want closed", got.Status)
		}
		if got := mustGetTicket(t, store, ticket.ID); got.Status != "open" || got.Assignee != "" {
			t.Errorf("ticket is %s, assigned to %q; want open and unassigned", got.Status, got.Assignee)
		}
	})
	t.Run("claim", func(t *testing.T) {
		store := beads.NewMemStore()
		store.HonorExplicitIDs = true
		sessionBead, ticket := seedHeldTicket(t, store, "in_progress")
		if !closeBead(store, workLegs{}, sessionBead.ID, "stale-session", endedSessionNow, ioDiscard{}) {
			t.Fatal("closeBead = false, want true")
		}
		line := claimAsNextSession(t, store, ticket.ID, errors.New("stamp refused"))
		wantPreviousSession(t, line, endedSessionID, "session stale: no liveness signal beyond threshold")
	})
}
