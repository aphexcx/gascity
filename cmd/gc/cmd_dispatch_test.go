package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doctor"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/git"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/runtime"
)

// TestDispatchSwitchOffPreservesExistingVerbs is the shared switch-off
// regression test required across T1-T5: when [dispatch] confirm is absent,
// existing verbs must emit the exact same stdout/stderr bytes and exit codes
// as the base build, write no dispatch metadata keys, emit no new event types,
// and create no files under .gc/dispatch.
//
// On the unchanged origin/integration base this test passes by construction;
// each stacked build (T1-T5) runs it unchanged and grows it as new verbs are
// touched.
func TestDispatchSwitchOffPreservesExistingVerbs(t *testing.T) {
	forbiddenMetaKeys := []string{
		"gc.dispatch_at",
		"gc.dispatch_by",
		"gc.comments_shown",
		"gc.comments_shown_session",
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
		"mail.recovery_key",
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
			{args: []string{"done", "t-1"}, wantOut: "bd:done t-1\n", wantCode: 0},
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
		}, nil)
		deps, stdout, stderr := testDeps(cfg, sp, runner.run)
		deps.CityPath = cityDir
		deps.Events = rec
		deps.Store = store

		code := doSling(testOpts(a, "t-201"), deps, store, stdout, stderr)
		if code != 0 {
			t.Fatalf("switch-off blocked doSling exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "Auto-convoy gc-1\nSlung t-201 → worker\n"; got != want {
			t.Fatalf("switch-off blocked doSling stdout = %q, want %q", got, want)
		}

		stdout.Reset()
		stderr.Reset()
		var jsonOut bytes.Buffer
		code = doSlingBatchWithJSON(testOpts(a, "t-202"), deps, store, true, stdout, &jsonOut, stderr)
		if code != 0 {
			t.Fatalf("switch-off json doSlingBatchWithJSON exit = %d, want 0; stderr=%q", code, stderr.String())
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

		// 1. mail send --notify with failed notify: exits 0 and prints exact base bytes.
		t.Setenv("GC_SESSION", "ssh:")
		t.Setenv("GC_SESSION_ID", mayorSess.ID)
		t.Setenv("GC_ALIAS", "mayor")
		t.Setenv("GC_AGENT", "mayor")

		var stdout, stderr bytes.Buffer
		root := newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "send", "worker", "-s", "ping", "-m", "hello", "--notify"})
		if err := root.Execute(); err != nil {
			t.Fatalf("switch-off mail send --notify failed: %v; stderr=%q", err, stderr.String())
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

		// 3. mail reply --notify with failed notify: exits 0 and prints exact base bytes.
		t.Setenv("GC_SESSION_ID", workerSess.ID)
		t.Setenv("GC_ALIAS", "worker")
		t.Setenv("GC_AGENT", "worker")
		stdout.Reset()
		stderr.Reset()
		root = newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "reply", msgID, "-m", "ack", "--notify"})
		if err := root.Execute(); err != nil {
			t.Fatalf("switch-off mail reply --notify failed: %v; stderr=%q", err, stderr.String())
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

		// 5. mail read by non-recipient (clerk): marks read as today and writes no ack metadata.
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
		if !gotMsg.Read {
			t.Fatalf("switch-off non-recipient read must preserve base behavior (mark read)")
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

	t.Run("sling with switch off and no lane groups preserves exact base bytes and errors", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, false, false, "")
		bead := f.createTask(t, "plain switch-off bead", "open", "", nil)
		beadJSON := f.createTask(t, "json switch-off bead", "open", "", nil)

		gitCalls := 0
		prevList := slingGroupListWorktrees
		slingGroupListWorktrees = func(string) ([]git.Worktree, error) {
			gitCalls++
			return nil, nil
		}
		t.Cleanup(func() { slingGroupListWorktrees = prevList })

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

		// JSON sling with switch off and no groups emits single-line JSON without claim object.
		stdout.Reset()
		stderr.Reset()
		code = cmdSlingWithJSON([]string{"rig/worker-a", beadJSON.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", true, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("cmdSlingWithJSON(rig/worker-a, %s) exit = %d, want 0; stderr=%q", beadJSON.ID, code, stderr.String())
		}
		if strings.Contains(stdout.String(), `"claim"`) {
			t.Fatalf("switch-off no-group sling JSON gained claim field: %s", stdout.String())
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
		cfg, err := loadCityConfig(f.cityDir)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := stderr.String(), agentNotFoundMsg("gc sling", "builders", cfg)+"\n"; got != want {
			t.Fatalf("unknown target stderr = %q, want exact %q", got, want)
		}
		if gitCalls != 0 {
			t.Fatalf("no-group switch-off sling ran %d git calls, want 0", gitCalls)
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

	t.Run("config show json omits Dispatch and LaneGroups with switch off and no groups", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, false, false, "")
		var stdout, stderr bytes.Buffer
		code := doConfigShow(false, false, true, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("doConfigShow --json exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		var doc map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &doc); err != nil {
			t.Fatalf("json.Unmarshal(config show --json): %v", err)
		}
		if cfgObj, ok := doc["config"].(map[string]any); ok {
			doc = cfgObj
		}
		for _, forbidden := range []string{"Dispatch", "dispatch", "LaneGroups", "lane_groups"} {
			if _, present := doc[forbidden]; present {
				t.Fatalf("gc config show --json emitted %q when [dispatch] and [[lane_group]] are absent:\n%s", forbidden, stdout.String())
			}
		}
		assertNoDispatchArtifacts(t, f.cityDir, nil, nil)
	})

	t.Run("disabled dispatch tick writes zero files and no events.jsonl", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, false, false, "")
		var stdout, stderr bytes.Buffer
		if code := cmdDispatchTick(&stdout, &stderr); code != 0 {
			t.Fatalf("disabled cmdDispatchTick exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("disabled cmdDispatchTick output = (%q, %q), want empty", stdout.String(), stderr.String())
		}
		if _, err := os.Stat(filepath.Join(f.cityDir, ".gc", "events.jsonl")); !os.IsNotExist(err) {
			t.Fatalf("disabled cmdDispatchTick created .gc/events.jsonl (err=%v)", err)
		}
		assertNoDispatchArtifacts(t, f.cityDir, nil, nil)
	})

	t.Run("class-door close on split-storage city emits no duplicate config warnings with switch off", func(t *testing.T) {
		cityDir, classStore := foreignProviderCity(t)
		// Add a non-fatal config warning (events.rotation archive_retain_age < 24h) with confirm absent.
		raw, err := os.ReadFile(filepath.Join(cityDir, "city.toml"))
		if err != nil {
			t.Fatal(err)
		}
		withWarn := string(raw) + "\n[events.rotation]\narchive_retain_age = \"1h\"\n"
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(withWarn), 0o644); err != nil {
			t.Fatal(err)
		}
		b, err := classStore.Create(beads.Bead{Title: "class bead", Type: "convoy"})
		if err != nil {
			t.Fatal(err)
		}
		t.Chdir(cityDir)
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

		// Capture process os.Stderr alongside the command stderr buffer: a helper
		// that calls loadCityConfigWithoutBuiltinPackRefresh without a warning writer
		// writes duplicate config warnings straight to os.Stderr.
		origStderr := os.Stderr
		rPipe, wPipe, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = wPipe
		beforePremat := loadPrematerializedCityConfigCalls.Load()
		var stdout, stderr bytes.Buffer
		code := doBd([]string{"close", b.ID}, &stdout, &stderr)
		_ = wPipe.Close()
		os.Stderr = origStderr
		rawOSErr, readErr := io.ReadAll(rPipe)
		_ = rPipe.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		if code != 0 {
			t.Fatalf("switch-off class-door close exit=%d, want 0; stdout=%q stderr=%q osStderr=%q", code, stdout.String(), stderr.String(), string(rawOSErr))
		}
		combinedStderr := stderr.String() + string(rawOSErr)
		if count := strings.Count(combinedStderr, "archive_retain_age=1h"); count != 1 {
			t.Fatalf("switch-off class-door close printed config warning %d times, want 1; stderr=%q osStderr=%q", count, stderr.String(), string(rawOSErr))
		}
		if extra := loadPrematerializedCityConfigCalls.Load() - beforePremat; extra != 0 {
			t.Fatalf("switch-off class-door close ran %d extra prematerialized config load(s), want 0", extra)
		}
		assertNoDispatchArtifacts(t, cityDir, classStore, nil)
	})

	t.Run("prime SessionStart with unread mail performs no extra config load with switch off", func(t *testing.T) {
		cityDir, store := setupMailAckTestCity(t, false, "worker")
		sess := createTestSessionBead(t, store, "worker", "worker", "active", "1", "")

		t.Chdir(cityDir)
		t.Setenv("GC_SESSION_ID", sess.ID)
		t.Setenv("GC_SESSION_NAME", sess.Metadata["session_name"])
		t.Setenv("GC_ALIAS", "worker")
		t.Setenv("GC_AGENT", "worker")

		runSessionStartPrime := func() (string, int64, int64) {
			origStdin := os.Stdin
			rIn, wIn, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := wIn.WriteString(`{"hook_event_name":"SessionStart"}`); err != nil {
				t.Fatal(err)
			}
			_ = wIn.Close()
			os.Stdin = rIn
			defer func() {
				os.Stdin = origStdin
				_ = rIn.Close()
			}()

			beforeFull := loadCityConfigCalls.Load()
			beforePremat := loadPrematerializedCityConfigCalls.Load()
			var stdout, stderr bytes.Buffer
			code := doPrimeWithHookFormat([]string{"worker"}, &stdout, &stderr, true, "", false)
			if code != 0 {
				t.Fatalf("switch-off doPrimeWithHookFormat exit=%d, want 0; stderr=%q", code, stderr.String())
			}
			return stdout.String(), loadCityConfigCalls.Load() - beforeFull, loadPrematerializedCityConfigCalls.Load() - beforePremat
		}

		// Baseline: SessionStart prime with 0 unread messages does not enter preparePrimeMailInjectWithConfirm.
		_, baseFull, basePremat := runSessionStartPrime()

		// Now add 1 unread message and run SessionStart prime again. With [dispatch] confirm off,
		// preparePrimeMailInjectWithConfirm must reuse the loaded config and add 0 extra config loads.
		mp := beadmail.New(store)
		if _, err := mp.Send("human", "worker", "hello", "switch-off prime body"); err != nil {
			t.Fatalf("Send: %v", err)
		}
		outWithMail, mailFull, mailPremat := runSessionStartPrime()
		if !strings.Contains(outWithMail, "switch-off prime body") {
			t.Fatalf("switch-off SessionStart prime did not inject unread mail; stdout=%q", outWithMail)
		}
		if mailFull != baseFull || mailPremat != basePremat {
			t.Fatalf("switch-off SessionStart prime with unread mail performed (%d full, %d premat) config loads vs baseline (%d full, %d premat), want equal (0 extra loads)",
				mailFull, mailPremat, baseFull, basePremat)
		}
		assertNoDispatchArtifacts(t, cityDir, store, nil)
	})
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

func TestT1Codex16DisabledTickWritesNoFilesOrShims(t *testing.T) {
	configureIsolatedRuntimeEnv(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")

	cityDir := t.TempDir()
	if err := ensureScopedFileStoreLayout(cityDir); err != nil {
		t.Fatal(err)
	}
	if err := ensurePersistedScopeLocalFileStore(cityDir); err != nil {
		t.Fatal(err)
	}
	// Do NOT import builtin packs into .gc/system/packs so ensureBuiltinPacksForConfigLoad
	// would materialize builtin packs/bd shim if called on the disabled tick path!
	cityTOML := "[workspace]\nname = \"tick-ro\"\nprefix = \"ct\"\n\n[beads]\nprovider = \"file\"\n\n[[agent]]\nname = \"worker-a\"\nmax_active_sessions = 1\n"
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityDir, ".gc", "site.toml"), []byte("workspace_name = \"tick-ro\"\nworkspace_prefix = \"ct\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	snapshotTree := func(root string) map[string]int64 {
		snap := make(map[string]int64)
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			if d.IsDir() {
				snap[rel+"/"] = -1
			} else if info, statErr := d.Info(); statErr == nil {
				snap[rel] = info.Size()
			}
			return nil
		})
		return snap
	}

	before := snapshotTree(cityDir)

	t.Chdir(cityDir)
	t.Setenv("GC_CITY", cityDir)
	t.Setenv("GC_CITY_PATH", cityDir)
	origCityFlag := cityFlag
	cityFlag = cityDir
	t.Cleanup(func() { cityFlag = origCityFlag })

	var out, errBuf bytes.Buffer
	if code := cmdDispatchTick(&out, &errBuf); code != 0 {
		t.Fatalf("cmdDispatchTick exit = %d, stderr=%q", code, errBuf.String())
	}
	afterTick := snapshotTree(cityDir)
	if !reflect.DeepEqual(before, afterTick) {
		var added []string
		for k := range afterTick {
			if _, ok := before[k]; !ok {
				added = append(added, k)
			}
		}
		t.Fatalf("disabled gc dispatch tick wrote files: added=%v", added)
	}

	// Read-only gc dispatch status must also never create .gc/events.jsonl or builtin shims.
	out.Reset()
	errBuf.Reset()
	if code := cmdDispatchStatus(&out, &errBuf); code != 0 {
		t.Fatalf("cmdDispatchStatus exit = %d, stderr=%q", code, errBuf.String())
	}
	afterStatus := snapshotTree(cityDir)
	if !reflect.DeepEqual(before, afterStatus) {
		var added []string
		for k := range afterStatus {
			if _, ok := before[k]; !ok {
				added = append(added, k)
			}
		}
		t.Fatalf("read-only gc dispatch status wrote files: added=%v", added)
	}
}
