package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doctor"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/runtime"
)

// TestDispatchSwitchOffPreservesExistingVerbs is the shared switch-off
// regression test required across T1-T5: when [dispatch] confirm is absent,
// existing verbs must emit the exact same stdout/stderr bytes and exit codes
// as the base build, write no dispatch metadata keys, emit no new event types,
// and create no files under .gc/dispatch. Two exceptions are independent of the
// switch: a slung ticket the ready query leaves out ends with its NOT CLAIMABLE
// line and exit 4 instead of a bare "Slung", and gc mail read by a session that
// the mail is not for leaves it unread.
//
// On the unchanged origin/integration base this test passes by construction;
// each stacked build (T1-T5) runs it unchanged and grows it as new verbs are
// touched.
func TestDispatchSwitchOffPreservesExistingVerbs(t *testing.T) {
	forbiddenMetaKeys := []string{
		"gc.dispatch_at",
		"gc.dispatch_by",
		"gc.comments_shown",
		"gc.comments_notified",
		"mail.notify",
		"mail.reader_ticket",
		"mail.reader_session",
		"mail.sender_ticket",
		"mail.sender_session",
		"mail.sent_at",
		"mail.attempts",
		"mail.ack_at",
		"mail.ack_session",
		"mail.ack_incarnation",
		"mail.ack_kind",
		"mail.returned_at",
		"mail.returned_reason",
		"mail.returned_to",
		"mail.is_return",
	}
	forbiddenEventTypes := map[string]bool{
		"mail.acked":       true,
		"mail.returned":    true,
		"bead.commented":   true,
		"dispatch.overdue": true,
	}

	assertNoDispatchArtifacts := func(t *testing.T, cityDir string, store beads.Store, rec *events.Fake) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(cityDir, ".gc", "dispatch")); !os.IsNotExist(err) {
			t.Fatalf(".gc/dispatch should not exist when [dispatch] confirm is absent (stat err=%v)", err)
		}
		if store != nil {
			all, err := store.List(beads.ListQuery{AllowScan: true, IncludeClosed: true})
			if err != nil {
				t.Fatalf("listing beads: %v", err)
			}
			for _, b := range all {
				for _, k := range forbiddenMetaKeys {
					if v := strings.TrimSpace(b.Metadata[k]); v != "" {
						t.Errorf("bead %s gained dispatch metadata %s=%q with switch off", b.ID, k, v)
					}
				}
			}
		}
		if rec != nil {
			for _, ev := range rec.Events {
				if forbiddenEventTypes[ev.Type] {
					t.Errorf("unexpected dispatch event %q emitted with switch off", ev.Type)
				}
			}
		}
	}

	t.Run("sling fresh and idempotent", func(t *testing.T) {
		cityDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
			t.Fatal(err)
		}
		runner := newFakeRunner()
		sp := runtime.NewFake()
		a := config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}
		cfg := &config.City{
			Workspace: config.Workspace{Name: "switch-off-city"},
			Agents:    []config.Agent{a},
		}
		rec := events.NewFake()
		deps, stdout, stderr := testDeps(cfg, sp, runner.run)
		deps.CityPath = cityDir
		deps.Events = rec
		deps.Store = seededStore("t-100")

		opts := testOpts(a, "t-100")
		code := doSling(opts, deps, deps.Store, stdout, stderr)
		if code != 0 {
			t.Fatalf("first doSling exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "Auto-convoy gc-1\nSlung t-100 → worker\n"; got != want {
			t.Fatalf("first doSling stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("first doSling stderr = %q, want empty", stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = doSling(opts, deps, deps.Store, stdout, stderr)
		if code != 0 {
			t.Fatalf("idempotent doSling exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "Bead t-100 already routed to worker — skipping (idempotent)\n"; got != want {
			t.Fatalf("idempotent doSling stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("idempotent doSling stderr = %q, want empty", stderr.String())
		}

		assertNoDispatchArtifacts(t, cityDir, deps.Store, rec)
	})

	t.Run("mail send reply read", func(t *testing.T) {
		cityDir := t.TempDir()
		store := beads.NewMemStore()
		mp := beadmail.New(store)
		rec := events.NewFake()
		recipients := map[string]bool{"human": true, "mayor": true, "worker": true}

		var stdout, stderr bytes.Buffer
		code := doMailSend(mp, rec, recipients, "human", []string{"mayor", "status ping"}, nil, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("doMailSend exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "Sent message gc-1 to mayor\n"; got != want {
			t.Fatalf("doMailSend stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("doMailSend stderr = %q, want empty", stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = doMailSend(mp, rec, recipients, "human", []string{"mayor", "second ping"}, nil, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("second doMailSend exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "Sent message gc-2 to mayor\n"; got != want {
			t.Fatalf("second doMailSend stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("second doMailSend stderr = %q, want empty", stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = doMailReply(mp, rec, "gc-2", "mayor", "RE: status", "ack body", nil, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("doMailReply exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "Replied to gc-2 — sent message gc-3 to human\n"; got != want {
			t.Fatalf("doMailReply stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("doMailReply stderr = %q, want empty", stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = doMailRead(mp, rec, []string{"gc-3"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("doMailRead exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("doMailRead stderr = %q, want empty", stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			"ID:       gc-3\n",
			"From:     mayor\n",
			"To:       human\n",
			"Subject:  RE: status\n",
			"Body:     ack body\n",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("doMailRead stdout missing %q:\n%s", want, out)
			}
		}

		assertNoDispatchArtifacts(t, cityDir, store, rec)
	})

	t.Run("bd reopen close comments add passthrough", func(t *testing.T) {
		disableManagedDoltRecoveryForTest(t)
		cityDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(cityDir, ".beads"), 0o700); err != nil {
			t.Fatal(err)
		}
		setCwd(t, cityDir)
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte("[workspace]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeBuiltinImportsFixture(t, cityDir, "core", "bd")
		binDir := t.TempDir()
		stubBd := filepath.Join(binDir, "bd")
		script := "#!/bin/sh\necho \"bd:$*\"\n"
		if err := os.WriteFile(stubBd, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("GC_CITY", cityDir)
		t.Setenv("GC_CITY_PATH", cityDir)
		t.Setenv("GC_WORK_RECORD_ENFORCE", "")

		origCityFlag := cityFlag
		origRigFlag := rigFlag
		cityFlag = cityDir
		rigFlag = ""
		t.Cleanup(func() {
			cityFlag = origCityFlag
			rigFlag = origRigFlag
		})

		cases := []struct {
			args     []string
			wantOut  string
			wantCode int
		}{
			{args: []string{"reopen", "t-1"}, wantOut: "bd:reopen t-1\n", wantCode: 0},
			{args: []string{"close", "t-1"}, wantOut: "bd:close t-1\n", wantCode: 0},
			{args: []string{"comments", "add", "t-1", "note"}, wantOut: "bd:comments add t-1 note\n", wantCode: 0},
		}
		for _, tc := range cases {
			var stdout, stderr bytes.Buffer
			code := doBd(tc.args, &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("doBd(%v) exit = %d, want %d; stderr=%q", tc.args, code, tc.wantCode, stderr.String())
			}
			if stdout.String() != tc.wantOut {
				t.Fatalf("doBd(%v) stdout = %q, want %q", tc.args, stdout.String(), tc.wantOut)
			}
			if stderr.Len() != 0 {
				t.Fatalf("doBd(%v) stderr = %q, want empty", tc.args, stderr.String())
			}
		}

		assertNoDispatchArtifacts(t, cityDir, nil, nil)
	})

	t.Run("doctor pool-idle-routed-work check preserves base bytes and query counts", func(t *testing.T) {
		const (
			tpl         = "rig/builder"
			wantFixHint = "nudge the idle instance (gc session nudge <name>) or investigate why it has not claimed the routed work"
		)
		baseCfg := &config.City{Agents: []config.Agent{{Name: "builder", Dir: "rig"}}}

		makeSess := func(id, template, state, trigger, claim string) beads.Bead {
			meta := map[string]string{
				"template":     template,
				"state":        state,
				"session_name": id,
			}
			if trigger != "" {
				meta["gc.trigger_bead_id"] = trigger
			}
			if claim != "" {
				meta["current_claim_bead_id"] = claim
			}
			return beads.Bead{
				ID:       id,
				Status:   "open",
				Type:     "session",
				Labels:   []string{"gc:session"},
				Metadata: meta,
			}
		}
		makeWork := func(id, routed, status, assignee string, extra map[string]string) beads.Bead {
			meta := map[string]string{}
			if routed != "" {
				meta["gc.routed_to"] = routed
			}
			for k, v := range extra {
				meta[k] = v
			}
			return beads.Bead{
				ID:       id,
				Title:    "sample work",
				Type:     "task",
				Status:   status,
				Assignee: assignee,
				Metadata: meta,
			}
		}

		blockedClosedFail := makeWork("Y", tpl, "open", "", nil)
		blockedClosedFail.Dependencies = []beads.Dep{{IssueID: "Y", DependsOnID: "Q", Type: "blocks"}}

		blockedOpen := makeWork("Y", tpl, "open", "", nil)
		blockedOpen.Dependencies = []beads.Dep{{IssueID: "Y", DependsOnID: "Q", Type: "blocks"}}

		blockedOtherStore := makeWork("Y", tpl, "open", "", nil)
		blockedOtherStore.Dependencies = []beads.Dep{{IssueID: "Y", DependsOnID: "other-rig-1", Type: "blocks"}}

		bigCfg := &config.City{}
		var bigRows []beads.Bead
		var bigDetails []string
		for i := 0; i < 10; i++ {
			name := fmt.Sprintf("worker-%d", i)
			bigCfg.Agents = append(bigCfg.Agents, config.Agent{Name: name})
			bigRows = append(bigRows, makeSess("session-"+name, name, "active", "", ""))
			var ids []string
			for j := 0; j < 5; j++ {
				id := fmt.Sprintf("work-%d-%d", i, j)
				ids = append(ids, id)
				bigRows = append(bigRows, makeWork(id, name, "open", "", nil))
			}
			bigDetails = append(bigDetails, fmt.Sprintf("city pool %s has 5 unclaimed routed bead(s) (%s) while 1 instance(s) sit idle (session-%s)",
				name, strings.Join(ids, ", "), name))
		}

		cases := []struct {
			name        string
			cfg         *config.City
			rows        []beads.Bead
			wantMsg     string
			wantDetails []string
		}{
			{
				name: "baseline",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "active", "", ""),
					makeWork("Y", tpl, "open", "", nil),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name: "hook_claim_without_trigger",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "active", "", ""),
					makeSess("S-B", tpl, "active", "", "W"),
					makeWork("W", tpl, "in_progress", "S-B", map[string]string{"gc.session_id": "S-B"}),
					makeWork("Y", tpl, "open", "", nil),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 2 instance(s) sit idle (S-A, S-B)"},
			},
			{
				name: "start_failures",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "active", "", ""),
					makeWork("Y", tpl, "open", "", map[string]string{"gc.start_failures": "1", "gc.start_failure": "spawn failed"}),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name: "parked_at",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "active", "", ""),
					makeWork("Y", tpl, "open", "", map[string]string{"gc.parked_at": "2026-12-09T00:00:00Z"}),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name: "blocks_dep_on_closed_failed",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "active", "", ""),
					blockedClosedFail,
					makeWork("Q", "", "closed", "", map[string]string{"gc.outcome": "fail"}),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name: "blocks_dep_on_open",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "active", "", ""),
					blockedOpen,
					makeWork("Q", "", "open", "", nil),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name: "blocks_dep_in_another_store",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "active", "", ""),
					blockedOtherStore,
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name: "idle_session_quarantined",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "quarantined", "", ""),
					makeWork("Y", tpl, "open", "", nil),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name: "idle_session_suspended",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "suspended", "", ""),
					makeWork("Y", tpl, "open", "", nil),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name: "idle_session_failed_create",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "failed-create", "", ""),
					makeWork("Y", tpl, "open", "", nil),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name: "idle_session_archived",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "archived", "", ""),
					makeWork("Y", tpl, "open", "", nil),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name: "closed_trigger_beside_idle",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "active", "", ""),
					makeSess("S-C", tpl, "active", "Z", ""),
					makeWork("Z", tpl, "closed", "", nil),
					makeWork("Y", tpl, "open", "", nil),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name: "started_not_claimed_trigger",
				cfg:  baseCfg,
				rows: []beads.Bead{
					makeSess("S-A", tpl, "active", "", ""),
					makeSess("S-D", tpl, "active", "Y", ""),
					makeWork("Y", tpl, "open", "", nil),
				},
				wantMsg:     "1 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: []string{"city pool rig/builder has 1 unclaimed routed bead(s) (Y) while 1 instance(s) sit idle (S-A)"},
			},
			{
				name:        "ten_pools_fifty_routed",
				cfg:         bigCfg,
				rows:        bigRows,
				wantMsg:     "10 pool(s) have unclaimed routed work while an instance sits idle",
				wantDetails: bigDetails,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cityDir := t.TempDir()
				cs := &dispatchDoctorCountingStore{Store: beads.NewMemStoreFrom(0, tc.rows, nil)}
				res := newPoolIdleRoutedWorkCheck(tc.cfg, cityDir, func(string) (beads.Store, error) {
					return cs, nil
				}).Run(&doctor.CheckContext{})

				if res.Status != doctor.StatusWarning {
					t.Fatalf("status = %v, want %v (msg=%q details=%v)", res.Status, doctor.StatusWarning, res.Message, res.Details)
				}
				if res.Message != tc.wantMsg {
					t.Fatalf("message = %q, want %q", res.Message, tc.wantMsg)
				}
				if res.FixHint != wantFixHint {
					t.Fatalf("fix hint = %q, want %q", res.FixHint, wantFixHint)
				}
				if !reflect.DeepEqual(res.Details, tc.wantDetails) {
					t.Fatalf("details = %#v, want %#v", res.Details, tc.wantDetails)
				}
				if cs.lists != 2 || cs.gets != 0 {
					t.Fatalf("store calls = (lists=%d, gets=%d), want (lists=2, gets=0)", cs.lists, cs.gets)
				}
				assertNoDispatchArtifacts(t, cityDir, cs.Store, nil)
			})
		}
	})

	t.Run("sling blocked assigned asleep held and json switch off", func(t *testing.T) {
		cityDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
			t.Fatal(err)
		}
		runner := newFakeRunner()
		sp := runtime.NewFake()
		a := config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}
		cfg := &config.City{
			Workspace: config.Workspace{Name: "switch-off-city"},
			Agents:    []config.Agent{a},
		}
		rec := events.NewFake()
		asleepSess := makeDispatchSessionBead("sess-off", "worker", "asleep", map[string]string{
			"sleep_reason": "drained",
		})
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			{
				ID:     "t-201",
				Title:  "blocked task",
				Type:   "task",
				Status: "open",
				Dependencies: []beads.Dep{
					{IssueID: "t-201", DependsOnID: "t-blk", Type: "blocks"},
				},
			},
			{ID: "t-blk", Title: "open blocker", Type: "task", Status: "open"},
			{ID: "t-202", Title: "assigned task", Type: "task", Status: "open", Assignee: "mayor"},
			asleepSess,
		}, []beads.Dep{{IssueID: "t-201", DependsOnID: "t-blk", Type: "blocks"}})
		deps, stdout, stderr := testDeps(cfg, sp, runner.run)
		deps.CityPath = cityDir
		deps.Events = rec
		deps.Store = store

		// The NOT CLAIMABLE line and its exit code do not depend on the
		// [dispatch] confirm switch: a blocked ticket is routed and named,
		// never left at a bare "Slung". The switch-off contract below (no
		// claim field, no wake request, no dispatch stamp) still holds.
		code := doSling(testOpts(a, "t-201"), deps, store, stdout, stderr)
		if code != slingExitNotClaimable {
			t.Fatalf("switch-off blocked doSling exit = %d, want %d; stderr=%q", code, slingExitNotClaimable, stderr.String())
		}
		if got, want := stdout.String(), "Auto-convoy gc-1\nSlung t-201 → worker\nNOT CLAIMABLE: t-201 is blocked by t-blk (open task)\n"; got != want {
			t.Fatalf("switch-off blocked doSling stdout = %q, want %q", got, want)
		}

		stdout.Reset()
		stderr.Reset()
		var jsonOut bytes.Buffer
		code = doSlingBatchWithJSON(testOpts(a, "t-202"), deps, store, true, stdout, &jsonOut, stderr)
		if code != slingExitNotClaimable {
			t.Fatalf("switch-off json doSlingBatchWithJSON exit = %d, want %d; stderr=%q", code, slingExitNotClaimable, stderr.String())
		}
		if !strings.Contains(jsonOut.String(), `NOT CLAIMABLE: t-202 is assigned to \"mayor\"`) {
			t.Fatalf("switch-off json output does not name the assignee: %s", jsonOut.String())
		}
		if strings.Contains(jsonOut.String(), `"claim"`) {
			t.Fatalf("switch-off json output gained claim field: %s", jsonOut.String())
		}
		sessAfter, err := store.Get("sess-off")
		if err != nil {
			t.Fatal(err)
		}
		if sessAfter.Metadata["wake_request"] != "" {
			t.Fatalf("switch-off sling wrote wake_request=%q", sessAfter.Metadata["wake_request"])
		}
		assertNoDispatchArtifacts(t, cityDir, store, rec)
	})

	t.Run("bd reopen of routed ticket switch off", func(t *testing.T) {
		disableManagedDoltRecoveryForTest(t)
		cityDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(cityDir, ".beads"), 0o700); err != nil {
			t.Fatal(err)
		}
		setCwd(t, cityDir)
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte("[workspace]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeBuiltinImportsFixture(t, cityDir, "core", "bd")
		binDir := t.TempDir()
		stubBd := filepath.Join(binDir, "bd")
		script := `#!/bin/sh
if [ "$1" = "show" ]; then
  case "$*" in
    *t-routed*)
      echo '[{"id":"t-routed","title":"routed","status":"open","issue_type":"task","metadata":{"gc.routed_to":"rig/worker-a"}}]'
      exit 0
      ;;
  esac
  exit 1
fi
echo "bd:$*"
`
		if err := os.WriteFile(stubBd, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("GC_CITY", cityDir)
		t.Setenv("GC_CITY_PATH", cityDir)
		t.Setenv("GC_WORK_RECORD_ENFORCE", "")

		origCityFlag := cityFlag
		origRigFlag := rigFlag
		cityFlag = cityDir
		rigFlag = ""
		t.Cleanup(func() {
			cityFlag = origCityFlag
			rigFlag = origRigFlag
		})

		var stdout, stderr bytes.Buffer
		code := doBd([]string{"reopen", "t-routed"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("doBd(reopen t-routed) exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "bd:reopen t-routed\n"; got != want {
			t.Fatalf("doBd(reopen t-routed) stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("doBd(reopen t-routed) stderr = %q, want empty", stderr.String())
		}
		assertNoDispatchArtifacts(t, cityDir, nil, nil)
	})

	t.Run("mail send notify reply read and hook run switch off", func(t *testing.T) {
		cityDir, store := setupMailAckTestCity(t, false, "mayor", "worker", "clerk")
		mayorSess := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")
		workerSess := createTestSessionBead(t, store, "worker", "worker", "active", "2", "")
		clerkSess := createTestSessionBead(t, store, "clerk", "clerk", "active", "1", "")
		deadSess := createTestSessionBead(t, store, "dead-lane", "worker", "closed", "1", "")
		if err := store.Close(deadSess.ID); err != nil {
			t.Fatal(err)
		}

		// 1. mail send --notify with failed notify: exits 4 and prints exact base bytes on stdout.
		t.Setenv("GC_SESSION", "ssh:")
		t.Setenv("GC_SESSION_ID", mayorSess.ID)
		t.Setenv("GC_ALIAS", "mayor")
		t.Setenv("GC_AGENT", "mayor")

		var stdout, stderr bytes.Buffer
		root := newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "send", "worker", "-s", "ping", "-m", "hello", "--notify"})
		if got := commandExitCode(root.Execute()); got != 4 {
			t.Fatalf("switch-off mail send --notify exit = %d, want 4; stderr=%q", got, stderr.String())
		}
		fields := strings.Fields(stdout.String())
		if len(fields) != 5 || fields[0] != "Sent" || fields[1] != "message" || fields[3] != "to" || fields[4] != "worker" {
			t.Fatalf("switch-off mail send --notify stdout = %q, want 'Sent message <id> to worker'", stdout.String())
		}
		msgID := fields[2]
		if !strings.Contains(stderr.String(), "gc mail send: nudge failed:") {
			t.Fatalf("switch-off mail send --notify stderr = %q, want nudge failed diagnostic", stderr.String())
		}

		// 2. mail send to ended session ID: not refused when switch is off.
		stdout.Reset()
		stderr.Reset()
		root = newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "send", deadSess.ID, "-s", "legacy", "-m", "stored anyway"})
		if err := root.Execute(); err != nil {
			t.Fatalf("switch-off mail send to ended session failed: %v; stderr=%q", err, stderr.String())
		}
		if !strings.HasPrefix(stdout.String(), "Sent message ") || !strings.HasSuffix(stdout.String(), " to "+deadSess.ID+"\n") {
			t.Fatalf("switch-off mail send to ended session stdout = %q", stdout.String())
		}

		// 3. mail reply --notify with failed notify: exits 4 and prints exact base bytes on stdout.
		t.Setenv("GC_SESSION_ID", workerSess.ID)
		t.Setenv("GC_ALIAS", "worker")
		t.Setenv("GC_AGENT", "worker")
		stdout.Reset()
		stderr.Reset()
		root = newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "reply", msgID, "-m", "ack", "--notify"})
		if got := commandExitCode(root.Execute()); got != 4 {
			t.Fatalf("switch-off mail reply --notify exit = %d, want 4; stderr=%q", got, stderr.String())
		}
		if !strings.HasPrefix(stdout.String(), "Replied to "+msgID+" — sent message ") || !strings.HasSuffix(stdout.String(), " to mayor\n") {
			t.Fatalf("switch-off mail reply --notify stdout = %q", stdout.String())
		}

		// 4. gc hook run -- mail check --inject: prints exact base bytes and writes no ack metadata or events.
		childScript := makeHookRunTestChildScript(t)
		origExec := hookRunExecutable
		hookRunExecutable = func() (string, error) { return childScript, nil }
		t.Cleanup(func() { hookRunExecutable = origExec })
		stdout.Reset()
		stderr.Reset()
		if code := cmdHookRun([]string{"mail", "check", "--inject"}, hookRunOptions{Timeout: 10 * time.Second}, nil, &stdout, &stderr); code != 0 {
			t.Fatalf("switch-off cmdHookRun exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "<system-reminder>") || !strings.Contains(stdout.String(), msgID) {
			t.Fatalf("switch-off cmdHookRun stdout missing expected reminder:\n%s\nstderr=%q", stdout.String(), stderr.String())
		}

		// 5. mail read by non-recipient (clerk): leaves the mail unread for its recipient, as with
		// the switch on, and writes no ack metadata.
		t.Setenv("GC_SESSION_ID", clerkSess.ID)
		t.Setenv("GC_ALIAS", "clerk")
		t.Setenv("GC_AGENT", "clerk")
		stdout.Reset()
		stderr.Reset()
		if code := cmdMailReadWithJSON([]string{msgID}, false, &stdout, &stderr); code != 0 {
			t.Fatalf("switch-off non-recipient read exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		store2, err := openCityStoreAt(cityDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(store2) }()
		gotMsg, err := beadmail.New(store2).Get(msgID)
		if err != nil {
			t.Fatal(err)
		}
		if gotMsg.Read {
			t.Fatalf("switch-off non-recipient read took the mail from its recipient's inbox")
		}

		// 6. mailReminderItem with switch off prints exact base message.
		offItem := mailReminderItem(nudgeTarget{cfg: &config.City{}, agent: config.Agent{Name: "worker"}}, "mayor", msgID, time.Now())
		if offItem.Message != "You have mail from mayor" {
			t.Fatalf("switch-off mailReminderItem = %q, want %q", offItem.Message, "You have mail from mayor")
		}

		// No new dispatch metadata, no .gc/dispatch, no new events in events.jsonl.
		assertNoDispatchArtifacts(t, cityDir, store2, nil)
		for _, ev := range readCityEventTypes(t, cityDir) {
			if forbiddenEventTypes[ev.Type] {
				t.Errorf("switch-off emitted forbidden event %q", ev.Type)
			}
		}
	})

	t.Run("bd comments add close and hook claim switch off", func(t *testing.T) {
		env := setupCommentNoticeCity(t, false, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-off-1"),
				"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
				"t-off-1":       makeFakeWorkRecord("t-off-1", "in_progress", "worker", "sess-worker"),
				"t-off-2":       makeFakeWorkRecord("t-off-2", "in_progress", "worker", "sess-worker"),
			},
			Comments: map[string][]testFakeComment{
				"t-off-1": {{ID: "c-off-1", IssueID: "t-off-1", Author: "reviewer", Text: "switch off unseen comment", CreatedAt: "2026-12-10T03:41:00Z"}},
				"t-off-2": {{ID: "c-off-2", IssueID: "t-off-2", Author: "reviewer", Text: "switch off unseen comment 2", CreatedAt: "2026-12-10T03:42:00Z"}},
			},
		})

		// 1. Non-holder comments add: exact base bytes, exit 0, zero notice mails or events.
		t.Setenv("GC_SESSION_ID", "sess-reviewer")
		t.Setenv("BEADS_ACTOR", "reviewer")
		var stdout, stderr bytes.Buffer
		code := doBd([]string{"comments", "add", "t-off-1", "extra note"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("switch-off comments add exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "bd:comments add t-off-1 extra note\n"; got != want {
			t.Fatalf("switch-off comments add stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("switch-off comments add stderr = %q, want empty", stderr.String())
		}
		if msgs := env.messageBeads(t); len(msgs) != 0 {
			t.Fatalf("switch-off comments add created %d message(s), want 0", len(msgs))
		}

		// 2. Holder close and update --status=closed with unseen comments: exact base bytes, exit 0, no refusal.
		t.Setenv("GC_SESSION_ID", "sess-worker")
		t.Setenv("BEADS_ACTOR", "worker")
		stdout.Reset()
		stderr.Reset()
		code = doBd([]string{"close", "t-off-1"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("switch-off close exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "bd:close t-off-1\n"; got != want {
			t.Fatalf("switch-off close stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("switch-off close stderr = %q, want empty", stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = doBd([]string{"update", "t-off-2", "--status=closed"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("switch-off update --status=closed exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "bd:update t-off-2 --status=closed\n"; got != want {
			t.Fatalf("switch-off update --status=closed stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("switch-off update --status=closed stderr = %q, want empty", stderr.String())
		}

		// 3. hook --claim --json with switch off emits exact base bytes with no comment_count field.
		stdout.Reset()
		stderr.Reset()
		claimCode := writeHookClaimWorkResultForBead(
			hookClaimJSONResult{
				SchemaVersion: "1",
				OK:            true,
				Command:       "hook",
				Action:        "work",
				Reason:        "claimed",
				BeadID:        "t-off-1",
				Assignee:      "worker",
			},
			beads.Bead{ID: "t-off-1", Status: "in_progress", Assignee: "worker"},
			hookClaimOptions{
				Assignee:        "worker",
				SessionID:       "sess-worker",
				JSON:            true,
				Env:             os.Environ(),
				WorkspaceConfig: &config.City{},
			},
			hookClaimOps{
				StampWorkMeta: func(_ context.Context, _ string, _ []string, _, _ string, _ map[string]string) error { return nil },
				ReadWorkMeta: func(_ context.Context, _ string, _ []string, id, _ string) (beads.Bead, error) {
					return beads.Bead{ID: id, Status: "in_progress", Assignee: "worker"}, nil
				},
				StampSessionClaim: func(_, _ string) error { return nil },
				PublishRunMap:     func(_, _ string, _ ...string) error { return nil },
			},
			env.cityDir,
			true,
			&stdout,
			&stderr,
		)
		if claimCode != 0 {
			t.Fatalf("switch-off hook claim exit = %d, want 0; stderr=%q", claimCode, stderr.String())
		}
		wantClaimLine := "{\"schema_version\":\"1\",\"ok\":true,\"command\":\"hook\",\"action\":\"work\",\"reason\":\"claimed\",\"bead_id\":\"t-off-1\",\"assignee\":\"worker\",\"root_bead_id\":\"\",\"continuation_group\":\"\"}\n"
		if got := stdout.String(); got != wantClaimLine {
			t.Fatalf("switch-off hook claim stdout = %q, want %q", got, wantClaimLine)
		}
		if stderr.Len() != 0 {
			t.Fatalf("switch-off hook claim stderr = %q, want empty", stderr.String())
		}

		// No forbidden metadata keys on any bead, no .gc/dispatch, no forbidden events.
		st := env.loadState(t)
		for _, rec := range st.Beads {
			for _, k := range forbiddenMetaKeys {
				if v := strings.TrimSpace(rec.Metadata[k]); v != "" {
					t.Errorf("bead %s gained dispatch metadata %s=%q with switch off", rec.ID, k, v)
				}
			}
		}
		assertNoDispatchArtifacts(t, env.cityDir, nil, nil)
		for _, ev := range readCityEventTypes(t, env.cityDir) {
			if forbiddenEventTypes[ev.Type] {
				t.Errorf("switch-off emitted forbidden event %q", ev.Type)
			}
		}
	})

	t.Run("bd comments add and close on another city's ticket switch off", func(t *testing.T) {
		far := setupCommentNoticeCity(t, false, heldTicketState("t-far", commentBy("t-far", "c-1", "reviewer", "switch off unseen comment")))
		far.ownLedgerFile(t)
		near := setupSecondCity(t, far)
		for _, args := range [][]string{{"-C", far.cityDir, "comments", "add", "t-far", "note"}, {"-C", far.cityDir, "close", "t-far"}} {
			assertSwitchOffBdBytes(t, "sess-near-worker", args, "bd:"+strings.Join(args, " ")+"\n")
		}
		if got := far.loadState(t).Beads["t-far"]; got.Status != "closed" || len(near.messageBeads(t))+len(far.messageBeads(t)) != 0 {
			t.Errorf("the ticket after a switch-off close = %+v, notices = %v and %v", got, near.messageBeads(t), far.messageBeads(t))
		}
		for _, env := range []*commentNoticeTestEnv{near, far} {
			for _, rec := range env.loadState(t).Beads {
				for _, k := range forbiddenMetaKeys {
					if v := strings.TrimSpace(rec.Metadata[k]); v != "" {
						t.Errorf("bead %s gained dispatch metadata %s=%q with switch off", rec.ID, k, v)
					}
				}
			}
			assertNoDispatchArtifacts(t, env.cityDir, nil, nil)
			for _, ev := range readCityEventTypes(t, env.cityDir) {
				if forbiddenEventTypes[ev.Type] {
					t.Errorf("switch-off emitted forbidden event %q", ev.Type)
				}
			}
		}
	})

	t.Run("bd close of a molecule's last step switch off", func(t *testing.T) {
		env := setupCommentNoticeCity(t, false, moleculeState(nil))
		assertSwitchOffBdBytes(t, "sess-worker", []string{"close", "t-last"}, "bd:close t-last\n")
		state := env.loadState(t)
		for _, id := range []string{"t-last", "t-root"} {
			if rec := state.Beads[id]; rec.Status != "closed" || rec.Metadata["gc.comments_shown"] != "" {
				t.Errorf("%s after a switch-off close = %+v, want it closed and unmarked", id, rec)
			}
		}
		assertNoDispatchArtifacts(t, env.cityDir, nil, nil)
	})

	// The one difference the switch-off form may show: the class door does not
	// load the city's config again.
	t.Run("bd close of a class-owned ticket switch off", func(t *testing.T) {
		cityPath, cfg, classStore := classOwnedCloseCity(t, "off")
		full, prematerialized := loadCityConfigCalls.Load(), loadPrematerializedCityConfigCalls.Load()
		var stdout, stderr bytes.Buffer
		code, handled := maybeRouteBdByIDWithConfig(cityPath, cfg, "", []string{"close", "gc-relic7"}, &stdout, &stderr)
		full, prematerialized = loadCityConfigCalls.Load()-full, loadPrematerializedCityConfigCalls.Load()-prematerialized
		wantStderr := "gc bd: work-record gate (warn-only): close of gc-relic7: missing gc.work_outcome (want one of shipped|ran|no-op|blocked|abandoned)\n" +
			"gc bd: served in process from the infra class binding\n"
		if !handled || code != 0 || stderr.String() != wantStderr {
			t.Fatalf("close = %d (handled %v), stderr %q; want 0 and %q", code, handled, stderr.String(), wantStderr)
		}
		row, err := classStore.Get("gc-relic7")
		if err != nil || row.Status != "closed" || row.Metadata["gc.comments_shown"] != "" {
			t.Errorf("the class row = %+v (%v), want it closed and unmarked", row, err)
		}
		if full != 0 || prematerialized != 0 {
			t.Errorf("config loads for one close = %d full and %d prematerialized, want none beside the command's own", full, prematerialized)
		}
		assertNoDispatchArtifacts(t, cityPath, nil, nil)
	})

	t.Run("sling with switch off and no lane groups preserves exact base bytes and errors", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, false, false, "")
		bead := f.createTask(t, "plain switch-off bead", "open", "", nil)

		// Known target prints exact base bytes and writes no dispatch metadata or artifacts.
		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"rig/worker-a", bead.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("cmdSling(rig/worker-a, %s) exit = %d, want 0; stderr=%q", bead.ID, code, stderr.String())
		}
		if got, want := stdout.String(), fmt.Sprintf("Slung %s → rig/worker-a\n", bead.ID); got != want {
			t.Fatalf("cmdSling stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("cmdSling stderr = %q, want empty", stderr.String())
		}

		// Unknown target (not an agent, and no [[lane_group]] declared) prints exact base agentNotFoundMsg and exit 1.
		stdout.Reset()
		stderr.Reset()
		code = cmdSling([]string{"builders", bead.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 1 {
			t.Fatalf("cmdSling(builders, %s) exit = %d, want 1; stdout=%q stderr=%q", bead.ID, code, stdout.String(), stderr.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("unknown target stdout = %q, want empty", stdout.String())
		}
		if got := stderr.String(); !strings.Contains(got, `gc sling: agent "builders" not found in city.toml`) {
			t.Fatalf("unknown target stderr = %q, want agent not found message", got)
		}

		rigStoreCheck, err := openStoreAtForCity(f.rigDir, f.cityDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(rigStoreCheck) }()
		assertNoDispatchArtifacts(t, f.cityDir, rigStoreCheck, nil)
		for _, ev := range readCityEventTypes(t, f.cityDir) {
			if forbiddenEventTypes[ev.Type] {
				t.Errorf("switch-off emitted forbidden event %q", ev.Type)
			}
		}
	})
}

// assertSwitchOffBdBytes runs one gc bd command as a session and compares every
// byte it prints with bd's own answer.
func assertSwitchOffBdBytes(t *testing.T, sessionID string, args []string, want string) {
	t.Helper()
	t.Setenv("GC_SESSION_ID", sessionID)
	t.Setenv("BEADS_ACTOR", "worker")
	var stdout, stderr bytes.Buffer
	if code := doBd(args, &stdout, &stderr); code != 0 || stdout.String() != want || stderr.Len() != 0 {
		t.Errorf("switch-off gc bd %q = %d, stdout %q, stderr %q; want 0, %q and nothing", args, code, stdout.String(), stderr.String(), want)
	}
}

type dispatchDoctorCountingStore struct {
	beads.Store
	lists int
	gets  int
}

func (s *dispatchDoctorCountingStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.lists++
	return s.Store.List(q)
}

func (s *dispatchDoctorCountingStore) Get(id string) (beads.Bead, error) {
	s.gets++
	return s.Store.Get(id)
}

func TestDispatchCommandRegisteredAndTickRespectsSwitch(t *testing.T) {
	t.Run("root_has_dispatch_status_and_tick", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		root := newRootCmd(&stdout, &stderr)
		dispatchCmd, _, err := root.Find([]string{"dispatch"})
		if err != nil || dispatchCmd == nil || dispatchCmd.Name() != "dispatch" {
			t.Fatalf("root.Find(dispatch) = (%v, %v), want dispatch command", dispatchCmd, err)
		}
		for _, sub := range []string{"status", "tick"} {
			subCmd, _, err := root.Find([]string{"dispatch", sub})
			if err != nil || subCmd == nil || subCmd.Name() != sub {
				t.Fatalf("root.Find(dispatch %s) = (%v, %v), want %s subcommand", sub, subCmd, err, sub)
			}
		}
	})

	t.Run("tick_writes_nothing_when_confirm_absent", func(t *testing.T) {
		cityDir := t.TempDir()
		store := beads.NewMemStore()
		var stdout, stderr bytes.Buffer
		code := runDispatchTick(dispatchScanOptions{
			CityPath:     cityDir,
			Cfg:          &config.City{Workspace: config.Workspace{Name: "off-city"}},
			CityStore:    store,
			SessionStore: store,
			MailStore:    store,
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("runDispatchTick exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if _, err := os.Stat(filepath.Join(cityDir, ".gc", "dispatch")); !os.IsNotExist(err) {
			t.Fatalf(".gc/dispatch should not exist when [dispatch] confirm is absent (stat err=%v)", err)
		}
	})
}

// TestDispatchStatusKeyOffPreservesBaseOutput pins gc dispatch status output
// when [dispatch] confirm is absent or off so it matches integration ac83852e
// byte-for-byte, while confirming the T2 dispatch_explain reporting runs only
// behind [dispatch] confirm = "on".
func TestDispatchStatusKeyOffPreservesBaseOutput(t *testing.T) {
	now := time.Date(2026, 12, 9, 4, 20, 30, 0, time.UTC)
	dispatched180 := now.Add(-180 * time.Second).UTC().Format(time.RFC3339)
	deferUntil := now.Add(time.Hour).UTC()
	deferUntilStr := deferUntil.Format(time.RFC3339)

	agents := []config.Agent{
		{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)},
		{Name: "worker-b", Dir: "rig", MaxActiveSessions: intPtr(1)},
		{Name: "worker-c", Dir: "rig", MaxActiveSessions: intPtr(1)},
		{Name: "worker-susp", Dir: "rig", MaxActiveSessions: intPtr(1)},
		{Name: "worker-quar", Dir: "rig", MaxActiveSessions: intPtr(1)},
		{Name: "worker-wh-bool", Dir: "rig", MaxActiveSessions: intPtr(1)},
		{Name: "worker-wh-str", Dir: "rig", MaxActiveSessions: intPtr(1)},
	}

	seedStore := func() beads.Store {
		rows := []beads.Bead{
			{
				ID:     "t-01",
				Title:  "dependency blocked work",
				Type:   "task",
				Status: "open",
				Dependencies: []beads.Dep{
					{IssueID: "t-01", DependsOnID: "t-open-dep", Type: "blocks"},
				},
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-c",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			{
				ID:     "t-open-dep",
				Title:  "open blocker",
				Type:   "task",
				Status: "open",
			},
			{
				ID:     "t-02",
				Title:  "hold-labeled open work",
				Type:   "task",
				Status: "open",
				Labels: []string{beadmeta.HoldExternalLabel},
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-c",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			{
				ID:         "t-03",
				Title:      "deferred open work",
				Type:       "task",
				Status:     "open",
				DeferUntil: &deferUntil,
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-c",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			{
				ID:     "t-04",
				Title:  "budget-deferred open work",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:            "rig/worker-c",
					dispatchAtMetadataKey:                   dispatched180,
					beadmeta.BudgetDeferredUntilMetadataKey: deferUntilStr,
				},
			},
			{
				ID:       "t-05",
				Title:    "in-progress assigned to missing holder with unrelated trigger session",
				Type:     "task",
				Status:   "in_progress",
				Assignee: "sess-missing",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-a",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			{
				ID:       "t-06",
				Title:    "in-progress held by live named session without claim stamp",
				Type:     "task",
				Status:   "in_progress",
				Assignee: "sess-named",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:  "rig/worker-b",
					beadmeta.SessionIDMetadataKey: "sess-named",
					dispatchAtMetadataKey:         dispatched180,
				},
			},
			{
				ID:     "t-07",
				Title:  "work routed to suspended session",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-susp",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			{
				ID:     "t-08",
				Title:  "work routed to quarantined session",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-quar",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			{
				ID:     "t-09",
				Title:  "work routed to wait_hold=true session",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-wh-bool",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			{
				ID:     "t-10",
				Title:  "work routed to non-bool wait_hold session",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-wh-str",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			makeDispatchSessionBead("sess-other", "rig/worker-a", "active", map[string]string{
				"gc.trigger_bead_id": "t-05",
			}),
			makeDispatchSessionBead("sess-named", "rig/worker-b", "active", nil),
			makeDispatchSessionBead("sess-c", "rig/worker-c", "asleep", map[string]string{
				"sleep_reason": "drained",
			}),
			makeDispatchSessionBead("sess-susp", "rig/worker-susp", "suspended", nil),
			makeDispatchSessionBead("sess-quar", "rig/worker-quar", "quarantined", nil),
			makeDispatchSessionBead("sess-wh-bool", "rig/worker-wh-bool", "asleep", map[string]string{
				"wait_hold": "true",
			}),
			makeDispatchSessionBead("sess-wh-str", "rig/worker-wh-str", "asleep", map[string]string{
				"wait_hold": "await-human",
			}),
		}
		return beads.NewMemStoreFrom(0, rows, inlineDeps(rows))
	}

	wantKeyOff := strings.Join([]string{
		"the check is not running (health file missing)",
		"not claimed after 180 s: t-01 (it is blocked by t-open-dep (open))",
		"not claimed after 180 s: t-02 (sess-c is asleep; no wake requested)",
		"not claimed after 180 s: t-03 (sess-c is asleep; no wake requested)",
		"not claimed after 180 s: t-04 (sess-c is asleep; no wake requested)",
		"holder_gone: t-05 in progress under sess-missing (not live) after 180 s",
		"not claimed after 180 s: t-07 (sess-susp is asleep; no wake requested)",
		"not claimed after 180 s: t-08 (sess-quar is asleep; no wake requested)",
		"queued: t-09 on rig/worker-wh-bool (sess-wh-bool is held)",
		"not claimed after 180 s: t-10 (sess-wh-str is asleep; no wake requested)",
	}, "\n") + "\n"

	wantKeyOn := strings.Join([]string{
		"the check is not running (health file missing)",
		"not claimed after 180 s: t-01 (it is blocked by t-open-dep (open))",
		"not claimed after 180 s: t-02 (it is under hold label hold:external)",
		"not claimed after 180 s: t-03 (it is deferred until " + deferUntilStr + ")",
		"not claimed after 180 s: t-04 (it is deferred until " + deferUntilStr + ")",
		"holder_gone: t-06 in progress under sess-named (live, but its record names no claim) after 180 s",
		"queued: t-07 on rig/worker-susp (sess-susp is held (suspended))",
		"queued: t-08 on rig/worker-quar (sess-quar is held (quarantined))",
		"queued: t-09 on rig/worker-wh-bool (sess-wh-bool is held (wait-hold))",
		"queued: t-10 on rig/worker-wh-str (sess-wh-str is held (wait-hold))",
	}, "\n") + "\n"

	for _, tc := range []struct {
		name string
		cfg  *config.City
		want string
	}{
		{
			name: "confirm_absent",
			cfg: &config.City{
				Workspace: config.Workspace{Name: "key-off-city"},
				Agents:    agents,
			},
			want: wantKeyOff,
		},
		{
			name: "confirm_off",
			cfg: &config.City{
				Workspace: config.Workspace{Name: "key-off-city"},
				Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOff},
				Agents:    agents,
			},
			want: wantKeyOff,
		},
		{
			name: "cfg_nil",
			cfg:  nil,
			want: wantKeyOff,
		},
		{
			name: "confirm_on",
			cfg: &config.City{
				Workspace: config.Workspace{Name: "key-on-city"},
				Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
				Agents:    agents,
			},
			want: wantKeyOn,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityDir := t.TempDir()
			store := seedStore()
			var stdout, stderr bytes.Buffer
			code := runDispatchStatus(dispatchScanOptions{
				CityPath:     cityDir,
				Cfg:          tc.cfg,
				Now:          now,
				CityStore:    store,
				SessionStore: store,
				MailStore:    store,
			}, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("runDispatchStatus exit = %d, want 0; stderr=%q", code, stderr.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("runDispatchStatus stderr = %q, want empty", stderr.String())
			}
			if got := stdout.String(); got != tc.want {
				t.Fatalf("runDispatchStatus stdout mismatch:\ngot:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}

	t.Run("explain_blocked_and_deferred_status_gated_by_confirm", func(t *testing.T) {
		sessC := makeDispatchSessionBead("sess-c", "rig/worker-c", "asleep", map[string]string{
			"sleep_reason": "drained",
		})
		offCfg := &config.City{
			Workspace: config.Workspace{Name: "key-off-city"},
			Agents:    agents,
		}
		onCfg := &config.City{
			Workspace: config.Workspace{Name: "key-on-city"},
			Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
			Agents:    agents,
		}
		for _, sc := range []struct {
			id         string
			status     string
			wantOnLine string
		}{
			{id: "t-blk-st", status: "blocked", wantOnLine: "not claimed after 180 s: t-blk-st (it is blocked)"},
			{id: "t-def-st", status: "deferred", wantOnLine: "not claimed after 180 s: t-def-st (it is deferred)"},
		} {
			ticket := beads.Bead{
				ID:     sc.id,
				Title:  sc.status + " ticket",
				Type:   "task",
				Status: sc.status,
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-c",
					dispatchAtMetadataKey:        dispatched180,
				},
			}
			store := beads.NewMemStoreFrom(0, []beads.Bead{ticket, sessC}, nil)
			offExp := explainDispatch(dispatchExplainInput{
				Bead:         ticket,
				Now:          now,
				Cfg:          offCfg,
				SessionStore: store,
				WorkStore:    store,
			})
			wantOffLine := fmt.Sprintf("not claimed after 180 s: %s (sess-c is asleep; no wake requested)", sc.id)
			if offExp.Reason != dispatchReasonLaneAsleep || offExp.Line != wantOffLine {
				t.Fatalf("key-off explainDispatch(%s) = (%q, %q), want (%q, %q)", sc.id, offExp.Reason, offExp.Line, dispatchReasonLaneAsleep, wantOffLine)
			}
			onExp := explainDispatch(dispatchExplainInput{
				Bead:         ticket,
				Now:          now,
				Cfg:          onCfg,
				SessionStore: store,
				WorkStore:    store,
			})
			if onExp.Reason != dispatchReasonNotReady || onExp.Line != sc.wantOnLine {
				t.Fatalf("key-on explainDispatch(%s) = (%q, %q), want (%q, %q)", sc.id, onExp.Reason, onExp.Line, dispatchReasonNotReady, sc.wantOnLine)
			}
		}
	})
}
