package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// slingClaimabilityStore seeds the measured shapes: a ticket held through its
// parent by an open gate, a ticket blocked by an open ticket, a ticket left
// open with a shipped outcome, and a claimable ticket.
func slingClaimabilityStore(cfg *config.City) beads.Store {
	shipped := map[string]string{
		beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped,
		beadmeta.WorkCommitMetadataKey:  "6cfd30be8e4c15aec29b917056f9e42cfd645c8b",
	}
	store := beads.NewMemStoreFrom(100, []beads.Bead{
		{ID: "wk-child", Title: "child work", Type: "task", Status: "open"},
		{ID: "wk-parent", Title: "parent", Type: "epic", Status: "open"},
		{ID: "wk-gate", Title: "gate", Type: "gate", Status: "open"},
		{ID: "wk-held", Title: "blocked work", Type: "task", Status: "open"},
		{ID: "wk-holder", Title: "blocker work", Type: "task", Status: "open"},
		{ID: "wk-again", Title: "fix round", Type: "task", Status: "open", Metadata: shipped},
		{ID: "wk-free", Title: "ready work", Type: "task", Status: "open"},
	}, []beads.Dep{
		{IssueID: "wk-child", DependsOnID: "wk-parent", Type: "parent-child"},
		{IssueID: "wk-parent", DependsOnID: "wk-gate", Type: "blocks"},
		{IssueID: "wk-held", DependsOnID: "wk-holder", Type: "blocks"},
	})
	return wrapStoreWithBeadPolicies(store, cfg)
}

func slingClaimabilityTargets() map[string]config.Agent {
	return map[string]config.Agent{
		"named lane": {Name: "mayor", MaxActiveSessions: intPtr(1)},
		"pool":       {Name: "polecat", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(3)},
	}
}

func TestSlingNotClaimableNamesCauseAndExits4(t *testing.T) {
	cases := []struct {
		bead     string
		wantLine string
	}{
		{
			bead:     "wk-child",
			wantLine: "NOT CLAIMABLE: wk-child is blocked by wk-parent (open gate wk-gate)",
		},
		{
			bead:     "wk-held",
			wantLine: "NOT CLAIMABLE: wk-held is blocked by wk-holder (open task wk-holder)",
		},
	}
	for targetName, target := range slingClaimabilityTargets() {
		for _, reassign := range []bool{false, true} {
			for _, tc := range cases {
				name := targetName + "/" + tc.bead
				if reassign {
					name += "/reassign"
				}
				t.Run(name, func(t *testing.T) {
					cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}}
					deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
					deps.Store = slingClaimabilityStore(cfg)
					opts := testOpts(target, tc.bead)
					opts.NoConvoy = true
					opts.Reassign = reassign

					code := doSling(opts, deps, deps.Store, stdout, stderr)

					if code != slingExitNotClaimable {
						t.Fatalf("doSling = %d, want %d; stdout=%q stderr=%q", code, slingExitNotClaimable, stdout.String(), stderr.String())
					}
					lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
					if got := lines[len(lines)-1]; got != tc.wantLine {
						t.Fatalf("last stdout line = %q, want %q; stdout=%q", got, tc.wantLine, stdout.String())
					}
					// The route is still written so the lane claims the ticket the
					// moment its blocker clears, without a second sling.
					assertStoreRoutedTo(t, deps.Store, tc.bead, target.QualifiedName())
				})
			}
		}
	}
}

func TestSlingNotClaimableShippedOpenTicket(t *testing.T) {
	const wantLine = "NOT CLAIMABLE: wk-again is open but its gc.work_outcome is shipped from an earlier round; re-sling with --reassign to clear it"
	for targetName, target := range slingClaimabilityTargets() {
		t.Run(targetName, func(t *testing.T) {
			cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}}
			deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
			deps.Store = slingClaimabilityStore(cfg)
			opts := testOpts(target, "wk-again")
			opts.NoConvoy = true

			code := doSling(opts, deps, deps.Store, stdout, stderr)

			if code != slingExitNotClaimable {
				t.Fatalf("doSling = %d, want %d; stdout=%q stderr=%q", code, slingExitNotClaimable, stdout.String(), stderr.String())
			}
			lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
			if got := lines[len(lines)-1]; got != wantLine {
				t.Fatalf("last stdout line = %q, want %q", got, wantLine)
			}
			assertStoreRoutedTo(t, deps.Store, "wk-again", target.QualifiedName())
		})
	}
}

// --reassign is the one command that repairs a ticket already open with a
// stale shipped outcome: the release clears the outcome, so the sling ends
// claimable and prints what it prints today.
func TestSlingReassignRepairsShippedOpenTicket(t *testing.T) {
	for targetName, target := range slingClaimabilityTargets() {
		t.Run(targetName, func(t *testing.T) {
			cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}}
			deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
			deps.Store = slingClaimabilityStore(cfg)
			opts := testOpts(target, "wk-again")
			opts.NoConvoy = true
			opts.Reassign = true

			code := doSling(opts, deps, deps.Store, stdout, stderr)

			if code != 0 {
				t.Fatalf("doSling = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if want := "Slung wk-again → " + target.QualifiedName() + "\n"; stdout.String() != want {
				t.Fatalf("stdout = %q, want %q", stdout.String(), want)
			}
			b, err := deps.Store.Get("wk-again")
			if err != nil {
				t.Fatal(err)
			}
			if got := b.Metadata[beadmeta.WorkOutcomeMetadataKey]; got != "" {
				t.Fatalf("gc.work_outcome = %q after --reassign, want cleared", got)
			}
		})
	}
}

func TestSlingClaimableTicketPrintsTodaysOutput(t *testing.T) {
	for targetName, target := range slingClaimabilityTargets() {
		for _, reassign := range []bool{false, true} {
			name := targetName
			if reassign {
				name += "/reassign"
			}
			t.Run(name, func(t *testing.T) {
				cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}}
				deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
				deps.Store = slingClaimabilityStore(cfg)
				opts := testOpts(target, "wk-free")
				opts.NoConvoy = true
				opts.Reassign = reassign

				code := doSling(opts, deps, deps.Store, stdout, stderr)

				if code != 0 {
					t.Fatalf("doSling = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
				}
				if want := "Slung wk-free → " + target.QualifiedName() + "\n"; stdout.String() != want {
					t.Fatalf("stdout = %q, want %q", stdout.String(), want)
				}
			})
		}
	}
}

// doSlingBatchWithJSON is the path the gc sling command itself takes.
func TestSlingCommandPathNotClaimable(t *testing.T) {
	target := config.Agent{Name: "polecat", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(3)}

	t.Run("human", func(t *testing.T) {
		cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}}
		deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
		deps.Store = slingClaimabilityStore(cfg)
		opts := testOpts(target, "wk-child")
		opts.NoConvoy = true

		code := doSlingBatchWithJSON(opts, deps, deps.Store, false, stdout, stdout, stderr)

		if code != slingExitNotClaimable {
			t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", code, slingExitNotClaimable, stdout.String(), stderr.String())
		}
		want := "Slung wk-child → polecat\nNOT CLAIMABLE: wk-child is blocked by wk-parent (open gate wk-gate)\n"
		if stdout.String() != want {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
	})

	t.Run("json", func(t *testing.T) {
		cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}}
		deps, _, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
		deps.Store = slingClaimabilityStore(cfg)
		opts := testOpts(target, "wk-again")
		opts.NoConvoy = true
		var jsonOut bytes.Buffer

		code := doSlingBatchWithJSON(opts, deps, deps.Store, true, &bytes.Buffer{}, &jsonOut, stderr)

		if code != slingExitNotClaimable {
			t.Fatalf("exit = %d, want %d; out=%q stderr=%q", code, slingExitNotClaimable, jsonOut.String(), stderr.String())
		}
		if strings.Count(jsonOut.String(), "\n") != 1 {
			t.Fatalf("stdout = %q, want one JSONL record", jsonOut.String())
		}
		var payload slingJSONResult
		if err := json.Unmarshal(jsonOut.Bytes(), &payload); err != nil {
			t.Fatalf("decode %q: %v", jsonOut.String(), err)
		}
		if !payload.Routed {
			t.Errorf("routed = false, want true: the route is written")
		}
		want := "NOT CLAIMABLE: wk-again is open but its gc.work_outcome is shipped from an earlier round; re-sling with --reassign to clear it"
		found := false
		for _, w := range payload.Warnings {
			if w == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("warnings = %q, want to contain %q", payload.Warnings, want)
		}
		if err := validateJSONAgainstResultSchemaE([]string{"sling"}, jsonOut.Bytes()); err != nil {
			t.Fatalf("payload does not validate against the sling result schema: %v", err)
		}
	})
}
