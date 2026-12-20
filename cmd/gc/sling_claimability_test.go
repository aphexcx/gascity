package main

import (
	"bytes"
	"encoding/json"
	"errors"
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
			wantLine: "NOT CLAIMABLE: wk-held is blocked by wk-holder (open task)",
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

// relationlessSlingStore answers DepList the way the bd Postgres backend does
// while bd show still carries each bead's edges inline.
type relationlessSlingStore struct {
	*beads.MemStore
}

func (relationlessSlingStore) DepList(string, string) ([]beads.Dep, error) {
	return nil, errors.New(`bd dep list: operation "IssueRelations" not supported by the postgres backend`)
}

// A plain route on such a store already stops at sling's dependency-cycle check
// (it lists edges too); --force skips that check, so this is the route that
// reaches the claimability read there.
func TestSlingClaimabilityWithoutTheRelationRead(t *testing.T) {
	newStore := func() beads.Store {
		return relationlessSlingStore{beads.NewMemStoreFrom(100, []beads.Bead{
			{ID: "wk-free", Title: "ready work", Type: "task", Status: "open"},
			{
				ID: "wk-child", Title: "child work", Type: "task", Status: "open",
				Dependencies: []beads.Dep{{IssueID: "wk-child", DependsOnID: "wk-parent", Type: "parent-child"}},
			},
			{
				ID: "wk-parent", Title: "parent", Type: "epic", Status: "open",
				Dependencies: []beads.Dep{{IssueID: "wk-parent", DependsOnID: "wk-gate", Type: "blocks"}},
			},
			{ID: "wk-gate", Title: "gate", Type: "gate", Status: "open"},
		}, nil)}
	}
	target := config.Agent{Name: "polecat", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(3)}

	t.Run("claimable prints today's output and nothing on stderr", func(t *testing.T) {
		cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}}
		deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
		deps.Store = newStore()
		opts := testOpts(target, "wk-free")
		opts.NoConvoy = true
		opts.Force = true

		code := doSlingBatchWithJSON(opts, deps, deps.Store, false, stdout, stdout, stderr)

		if code != 0 || stdout.String() != "Slung wk-free → polecat\n" || stderr.Len() != 0 {
			t.Fatalf("exit=%d stdout=%q stderr=%q; want 0, today's line, empty stderr", code, stdout.String(), stderr.String())
		}
	})

	t.Run("a held ticket is named from its inline edges", func(t *testing.T) {
		cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}}
		deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
		deps.Store = newStore()
		opts := testOpts(target, "wk-child")
		opts.NoConvoy = true
		opts.Force = true

		code := doSlingBatchWithJSON(opts, deps, deps.Store, false, stdout, stdout, stderr)

		want := "Slung wk-child → polecat\nNOT CLAIMABLE: wk-child is blocked by wk-parent (open gate wk-gate)\n"
		if code != slingExitNotClaimable || stdout.String() != want {
			t.Fatalf("exit=%d stdout=%q stderr=%q; want %d and %q", code, stdout.String(), stderr.String(), slingExitNotClaimable, want)
		}
	})
}

// Under [dispatch] confirm = "on" a NOT CLAIMABLE route skips the claim wait,
// but it is still a dispatch: it keeps its gc.dispatch_at / gc.dispatch_by.
func TestSlingNotClaimableUnderConfirmStampsDispatch(t *testing.T) {
	cfg := slingConfirmTestConfig("50ms")
	store := slingClaimabilityStore(cfg)
	deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
	target := cfg.Agents[0]
	opts := testOpts(target, "wk-child")
	opts.NoConvoy = true

	code := doSlingBatchWithJSON(opts, deps, store, false, stdout, stdout, stderr)

	if code != slingExitNotClaimable {
		t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", code, slingExitNotClaimable, stdout.String(), stderr.String())
	}
	if want := "NOT CLAIMABLE: wk-child is blocked by wk-parent (open gate wk-gate)\n"; stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
	b, err := store.Get("wk-child")
	if err != nil {
		t.Fatal(err)
	}
	if b.Metadata[dispatchAtMetadataKey] == "" || b.Metadata[dispatchByMetadataKey] == "" {
		t.Fatalf("dispatch stamp = (%q, %q), want both set", b.Metadata[dispatchAtMetadataKey], b.Metadata[dispatchByMetadataKey])
	}
}

// slingBdLedger stands in for bd over a few tickets and keeps bd's
// .beads/last-touched: bd show and bd update record the (first) id they name,
// and that id is what a later bd update or bd close given no id acts on. bd
// list, bd dep list and bd ready leave it alone.
type slingBdLedger struct {
	rows        map[string]map[string]any
	order       []string
	deps        map[string][]map[string]any
	lastTouched string
	calls       []string
}

func newSlingBdLedger() *slingBdLedger {
	return &slingBdLedger{rows: map[string]map[string]any{}, deps: map[string][]map[string]any{}}
}

func (f *slingBdLedger) add(id, typ string) {
	f.rows[id] = map[string]any{"id": id, "title": id, "status": "open", "issue_type": typ, "metadata": map[string]any{}}
	f.order = append(f.order, id)
}

func (f *slingBdLedger) edge(from, to, typ string) {
	f.deps[from] = append(f.deps[from], map[string]any{"id": to, "title": to, "status": "open", "issue_type": "task", "dependency_type": typ})
}

func (f *slingBdLedger) rowsFor(ids []string) ([]byte, error) {
	out := []map[string]any{}
	for _, id := range ids {
		if row, ok := f.rows[id]; ok {
			out = append(out, row)
		}
	}
	return json.Marshal(out)
}

func (f *slingBdLedger) run(_, _ string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	for _, a := range args {
		if a == "--help" {
			return []byte("bd help"), nil
		}
	}
	var positional []string
	for i := 1; i < len(args); i++ {
		switch {
		case strings.HasPrefix(args[i], "--") && strings.Contains(args[i], "="):
		case args[i] == "--json" || args[i] == "--all" || strings.HasPrefix(args[i], "--include-"):
		case strings.HasPrefix(args[i], "-"):
			i++
		default:
			positional = append(positional, args[i])
		}
	}
	switch {
	case args[0] == "show":
		if len(positional) == 0 {
			return nil, errors.New("fake bd: show without an id")
		}
		if _, ok := f.rows[positional[0]]; !ok {
			return nil, errors.New("no issue found matching " + positional[0])
		}
		f.lastTouched = positional[0]
		return f.rowsFor(positional)
	case args[0] == "list":
		for i := range args {
			if args[i] == "--id" && i+1 < len(args) {
				return f.rowsFor(strings.Split(args[i+1], ","))
			}
		}
		return f.rowsFor(f.order)
	case args[0] == "dep" && len(args) > 2 && args[1] == "list":
		edges := f.deps[args[2]]
		if edges == nil {
			edges = []map[string]any{}
		}
		return json.Marshal(edges)
	case args[0] == "ready":
		return f.rowsFor(f.order)
	case args[0] == "update":
		if len(positional) == 0 {
			return nil, errors.New("fake bd: update without an id")
		}
		row, ok := f.rows[positional[0]]
		if !ok {
			return nil, errors.New("no issue found matching " + positional[0])
		}
		f.lastTouched = positional[0]
		meta := row["metadata"].(map[string]any)
		for i := 1; i+1 < len(args); i++ {
			switch args[i] {
			case "--set-metadata":
				if k, v, ok := strings.Cut(args[i+1], "="); ok {
					meta[k] = v
				}
			case "--status":
				row["status"] = args[i+1]
			case "--assignee":
				row["assignee"] = args[i+1]
			}
		}
		return f.rowsFor(positional[:1])
	}
	return nil, errors.New("fake bd: unexpected command " + strings.Join(args, " "))
}

// The gate's sequence: on a bd store (not proxied), with confirmation off,
// gc sling worker wk-child --force --no-convoy and then a bare bd update: the
// update must still land on wk-child, the ticket sling routed. No diagnostic
// read of the claimability check may move .beads/last-touched onto the
// parent.
func TestSlingClaimabilityKeepsTheRoutedTicketLastTouched(t *testing.T) {
	ledger := newSlingBdLedger()
	ledger.add("wk-child", "task")
	ledger.add("wk-parent", "task")
	ledger.edge("wk-child", "wk-parent", "parent-child")
	cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}}
	deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
	deps.Store = beads.NewBdStore(t.TempDir(), ledger.run)
	opts := testOpts(config.Agent{Name: "worker", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(3)}, "wk-child")
	opts.Force = true
	opts.NoConvoy = true

	code := doSling(opts, deps, deps.Store, stdout, stderr)

	if code != 0 {
		t.Fatalf("doSling = %d, want 0; stdout=%q stderr=%q; bd calls: %q", code, stdout.String(), stderr.String(), ledger.calls)
	}
	if ledger.lastTouched != "wk-child" {
		t.Fatalf("a bare bd update after the sling would act on %q, want wk-child; bd calls: %q", ledger.lastTouched, ledger.calls)
	}
}
