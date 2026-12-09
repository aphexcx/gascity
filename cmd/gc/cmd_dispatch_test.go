package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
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
		"gc.comments_notified",
		"mail.notify",
		"mail.reader_ticket",
		"mail.reader_session",
		"mail.ack_at",
		"mail.ack_session",
		"mail.ack_incarnation",
		"mail.ack_kind",
		"mail.returned_at",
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
