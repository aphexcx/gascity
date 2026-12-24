package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/nudgequeue"
)

// writeFakeHookBD installs a fake `bd` executable in fakeBin that logs every
// invocation (one line per call) to logPath and serves realistic JSON responses
// for a wisp-backed city store (bd 1.3.1 series against the linked 1.4 beads
// library, matching production).
func writeFakeHookBD(t *testing.T, fakeBin, logPath, sessionID, alias, sessionName string, unreadMailJSON string) {
	t.Helper()
	if unreadMailJSON == "" {
		unreadMailJSON = "[]"
	}
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logPath + `"
if [ "$1" = "--readonly" ]; then shift; fi
case "$1" in
  version)
    printf 'bd version 1.3.1 (test)\n'
    exit 0
    ;;
  context)
    printf 'error: not in a git repo\n' >&2
    exit 1
    ;;
  show)
    shift
    if [ "$1" = "--json" ]; then shift; fi
    if [ "$1" = "` + sessionID + `" ]; then
      printf '[{"id":"` + sessionID + `","title":"` + alias + `","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"` + alias + `","session_name":"` + sessionName + `","template":"` + alias + `","agent_name":"` + alias + `","state":"active","provider":"claude","continuation_epoch":"1","configured_named_session":"true","configured_named_identity":"` + alias + `"}}]\n'
      exit 0
    fi
    printf 'Error: no issue found matching "%s"\n' "$1" >&2
    exit 1
    ;;
  query)
    case "$*" in
      *"type=message"*)
        printf '%s\n' '` + unreadMailJSON + `'
        exit 0
        ;;
      *"label=gc:session"*|*"type=session"*)
        printf '[{"id":"` + sessionID + `","title":"` + alias + `","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"` + alias + `","session_name":"` + sessionName + `","template":"` + alias + `","agent_name":"` + alias + `","state":"active","provider":"claude","continuation_epoch":"1","configured_named_session":"true","configured_named_identity":"` + alias + `"}}]\n'
        exit 0
        ;;
      *)
        printf '[]\n'
        exit 0
        ;;
    esac
    ;;
  list)
    case "$*" in
      *"--type=wisp"*)
        printf 'Error: unknown issue type "wisp"\n' >&2
        exit 1
        ;;
      *"--id ` + sessionID + `"*)
        printf '[{"id":"` + sessionID + `","title":"` + alias + `","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"` + alias + `","session_name":"` + sessionName + `","template":"` + alias + `","agent_name":"` + alias + `","state":"active","provider":"claude","continuation_epoch":"1","configured_named_session":"true","configured_named_identity":"` + alias + `"}}]\n'
        exit 0
        ;;
      *)
        printf '[]\n'
        exit 0
        ;;
    esac
    ;;
  update)
    printf '{"id":"updated"}\n'
    exit 0
    ;;
  close)
    printf '{"id":"closed"}\n'
    exit 0
    ;;
esac
printf '[]\n'
exit 0
`
	if err := os.WriteFile(filepath.Join(fakeBin, "bd"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake bd: %v", err)
	}
}

func readFakeBDCalls(t *testing.T, logPath string) []string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read bd log: %v", err)
	}
	var calls []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			calls = append(calls, line)
		}
	}
	return calls
}

func setupHookPerfCity(t *testing.T, hookText string) string {
	t.Helper()
	cityPath := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityPath, ".gc"), 0o755); err != nil {
		t.Fatalf("mkdir .gc: %v", err)
	}
	beadsDir := filepath.Join(cityPath, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatalf("mkdir .beads: %v", err)
	}
	meta := `{"backend":"dolt","dolt_mode":"server","dolt_database":"city","project_id":"city-proj"}`
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(meta), 0o644); err != nil {
		t.Fatalf("write metadata.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "dolt-server.port"), []byte("3307\n"), 0o644); err != nil {
		t.Fatalf("write dolt-server.port: %v", err)
	}
	toml := "[workspace]\nname = \"testcity\"\n\n[providers.claude]\nbase = \"builtin:claude\"\n"
	if hookText != "" {
		toml += "\n[agent_defaults]\nhook_text = \"" + hookText + "\"\n"
	}
	toml += "\n[[agent]]\nname = \"mayor\"\nprovider = \"claude\"\n\n[[named_session]]\ntemplate = \"mayor\"\nmode = \"always\"\n"
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte(toml), 0o644); err != nil {
		t.Fatalf("write city.toml: %v", err)
	}
	return cityPath
}

func TestMailCheckInject_SingleReadBySessionIDAndAtMostFourStoreCalls(t *testing.T) {
	const (
		sessionID   = "ci-wisp-seat1"
		alias       = "gascity/worker"
		sessionName = "worker-ci-wisp-seat1"
	)
	unreadMail := `[{"id":"ci-wisp-m1","title":"Check PR","description":"Please review","status":"open","issue_type":"message","assignee":"` + alias + `","from":"mayor","created_at":"2026-12-23T00:00:00Z","ephemeral":true,"labels":["thread:t1"]},{"id":"ci-wisp-m2","title":"Direct ID mail","description":"Sent to ID","status":"open","issue_type":"message","assignee":"` + sessionID + `","from":"mayor","created_at":"2026-12-23T00:01:00Z","ephemeral":true,"labels":["thread:t2"]}]`

	for _, tc := range []struct {
		name       string
		hookFormat string
		hookText   string
	}{
		{name: "claude_default", hookFormat: "", hookText: "new"},
		{name: "antigravity", hookFormat: "antigravity"},
		{name: "codex", hookFormat: "codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearGCEnv(t)
			disableManagedDoltRecoveryForTest(t)

			origAPIClient := mailCheckAPIClient
			mailCheckAPIClient = func(string) (*api.Client, string) { return nil, "test-direct" }
			t.Cleanup(func() { mailCheckAPIClient = origAPIClient })

			cityPath := setupHookPerfCity(t, tc.hookText)
			fakeBin := t.TempDir()
			logPath := filepath.Join(t.TempDir(), "bd-calls.log")
			writeFakeHookBD(t, fakeBin, logPath, sessionID, alias, sessionName, unreadMail)

			t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("GC_CITY", cityPath)
			t.Setenv("GC_BEADS", "bd")
			t.Setenv("GC_SESSION_ID", sessionID)
			t.Setenv("GC_ALIAS", alias)
			t.Setenv("GC_AGENT", alias)
			t.Setenv("GC_SESSION_NAME", sessionName)

			var stdout, stderr bytes.Buffer
			code := cmdMailCheckWithFormat(nil, true, tc.hookFormat, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("cmdMailCheckWithFormat = %d, want 0; stderr=%s", code, stderr.String())
			}
			out := stdout.String()
			if !strings.Contains(out, "Check PR") || !strings.Contains(out, "Direct ID mail") {
				t.Fatalf("stdout missing expected unread mail:\nstdout=%q\nstderr=%q\ncalls=%v", out, stderr.String(), readFakeBDCalls(t, logPath))
			}

			calls := readFakeBDCalls(t, logPath)
			var showCount int
			for _, c := range calls {
				if (strings.HasPrefix(c, "show ") || strings.HasPrefix(c, "--readonly show ")) && strings.Contains(c, sessionID) {
					showCount++
				}
				if strings.Contains(c, "--metadata-field alias=") ||
					strings.Contains(c, "--metadata-field session_name=") ||
					strings.Contains(c, "--metadata-field configured_named_identity=") {
					t.Errorf("unexpected session metadata lookup in hook path: %s\nall calls:\n%s", c, strings.Join(calls, "\n"))
				}
				if (strings.HasPrefix(c, "list ") || strings.HasPrefix(c, "--readonly list ")) && (strings.Contains(c, "gc:session") || strings.Contains(c, "--type=session")) {
					t.Errorf("unexpected issues-table session list in hook path: %s\nall calls:\n%s", c, strings.Join(calls, "\n"))
				}
				if (strings.HasPrefix(c, "list ") || strings.HasPrefix(c, "--readonly list ")) && strings.Contains(c, "--type=message") {
					t.Errorf("unexpected issues-side twin for mail in hook path: %s\nall calls:\n%s", c, strings.Join(calls, "\n"))
				}
			}
			if showCount != 1 {
				t.Errorf("bd show %s called %d times, want 1\nstderr=%q\nall calls:\n%s", sessionID, showCount, stderr.String(), strings.Join(calls, "\n"))
			}
			if len(calls) > 4 {
				t.Errorf("total bd calls = %d, want <= 4\nall calls:\n%s", len(calls), strings.Join(calls, "\n"))
			}
		})
	}
}

func TestNudgeDrainInject_SingleReadBySessionIDAndAtMostFourStoreCalls(t *testing.T) {
	const (
		sessionID   = "ci-wisp-mayor1"
		alias       = "mayor"
		sessionName = "mayor"
	)

	for _, tc := range []struct {
		name       string
		hookFormat string
	}{
		{name: "claude_default", hookFormat: ""},
		{name: "antigravity", hookFormat: "antigravity"},
		{name: "codex", hookFormat: "codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearGCEnv(t)
			disableManagedDoltRecoveryForTest(t)

			cityPath := setupHookPerfCity(t, "")
			fakeBin := t.TempDir()
			logPath := filepath.Join(t.TempDir(), "bd-calls.log")
			writeFakeHookBD(t, fakeBin, logPath, sessionID, alias, sessionName, "[]")

			// Seed an unrelated dead letter in state.json (mirrors live city
			// state where 7-day-old dead nudges caused repeated bd list scans).
			err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
				state.Dead = append(state.Dead, nudgequeue.Item{
					ID:        "nudge-dead-other",
					BeadID:    "ci-wisp-dead999",
					Agent:     "other/seat",
					SessionID: "ci-wisp-other",
					Source:    "mail",
					Message:   "old dead nudge",
					CreatedAt: time.Now().Add(-24 * time.Hour).UTC(),
					DeadAt:    time.Now().Add(-24 * time.Hour).UTC(),
					LastError: "session closed",
				})
				return nil
			})
			if err != nil {
				t.Fatalf("seed dead nudge: %v", err)
			}

			t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("GC_CITY", cityPath)
			t.Setenv("GC_BEADS", "bd")
			t.Setenv("GC_SESSION_ID", sessionID)
			t.Setenv("GC_ALIAS", alias)
			t.Setenv("GC_AGENT", alias)
			t.Setenv("GC_SESSION_NAME", sessionName)

			var stdout, stderr bytes.Buffer
			code := cmdNudgeDrainWithFormat(nil, true, tc.hookFormat, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("cmdNudgeDrainWithFormat = %d, want 0; stderr=%s", code, stderr.String())
			}

			calls := readFakeBDCalls(t, logPath)
			var showCount int
			for _, c := range calls {
				if (strings.HasPrefix(c, "show ") || strings.HasPrefix(c, "--readonly show ")) && strings.Contains(c, sessionID) {
					showCount++
				}
				if (strings.HasPrefix(c, "show ") || strings.HasPrefix(c, "--readonly show ")) && strings.Contains(c, " "+alias) && !strings.Contains(c, sessionID) {
					t.Errorf("hook looked up seat by alias instead of GC_SESSION_ID: %s\nall calls:\n%s", c, strings.Join(calls, "\n"))
				}
				if strings.Contains(c, "--metadata-field alias=") ||
					strings.Contains(c, "--metadata-field session_name=") ||
					strings.Contains(c, "--metadata-field configured_named_identity=") {
					t.Errorf("unexpected session metadata lookup in hook path: %s\nall calls:\n%s", c, strings.Join(calls, "\n"))
				}
				if (strings.HasPrefix(c, "list ") || strings.HasPrefix(c, "--readonly list ")) && (strings.Contains(c, "gc:session") || strings.Contains(c, "--type=session")) {
					t.Errorf("unexpected issues-table session list in hook path: %s\nall calls:\n%s", c, strings.Join(calls, "\n"))
				}
				if strings.Contains(c, "label=nudge:") {
					t.Errorf("unexpected nudge label scan for unrelated dead letter in hook path: %s\nall calls:\n%s", c, strings.Join(calls, "\n"))
				}
				if strings.Contains(c, "gc.routed_to=") {
					t.Errorf("unexpected open gc.routed_to metadata scan in prompt hook: %s\nall calls:\n%s", c, strings.Join(calls, "\n"))
				}
			}
			if showCount != 1 {
				t.Errorf("bd show %s called %d times, want 1\nstderr=%q\nall calls:\n%s", sessionID, showCount, stderr.String(), strings.Join(calls, "\n"))
			}
			if len(calls) > 4 {
				t.Errorf("total bd calls = %d, want <= 4\nall calls:\n%s", len(calls), strings.Join(calls, "\n"))
			}
		})
	}
}

func TestNudgeDrainInject_WithPendingNudgeDoesNotScanUnrelatedDeadLetters(t *testing.T) {
	const (
		sessionID   = "ci-wisp-mayor2"
		alias       = "mayor"
		sessionName = "mayor"
	)
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)

	cityPath := setupHookPerfCity(t, "")
	fakeBin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "bd-calls.log")
	writeFakeHookBD(t, fakeBin, logPath, sessionID, alias, sessionName, "[]")

	now := time.Now().UTC()
	err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
		state.Dead = append(state.Dead, nudgequeue.Item{
			ID:        "nudge-dead-other",
			BeadID:    "ci-wisp-dead999",
			Agent:     "other/seat",
			SessionID: "ci-wisp-other",
			Source:    "mail",
			Message:   "old dead nudge",
			CreatedAt: now.Add(-24 * time.Hour),
			DeadAt:    now.Add(-24 * time.Hour),
			LastError: "session closed",
		})
		state.Pending = append(state.Pending, nudgequeue.Item{
			ID:           "nudge-live-1",
			BeadID:       "ci-wisp-n1",
			Agent:        alias,
			SessionID:    sessionID,
			Source:       "session",
			Message:      "check deploy status",
			CreatedAt:    now.Add(-time.Minute),
			DeliverAfter: now.Add(-time.Second),
			ExpiresAt:    now.Add(time.Hour),
		})
		return nil
	})
	if err != nil {
		t.Fatalf("seed nudge queue: %v", err)
	}

	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GC_CITY", cityPath)
	t.Setenv("GC_BEADS", "bd")
	t.Setenv("GC_SESSION_ID", sessionID)
	t.Setenv("GC_ALIAS", alias)
	t.Setenv("GC_AGENT", alias)
	t.Setenv("GC_SESSION_NAME", sessionName)

	var stdout, stderr bytes.Buffer
	code := cmdNudgeDrainWithFormat(nil, true, "antigravity", &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cmdNudgeDrainWithFormat = %d, want 0; stderr=%s", code, stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("decode antigravity JSON: %v; raw=%s", err, stdout.String())
	}
	if !strings.Contains(stdout.String(), "check deploy status") {
		t.Fatalf("stdout missing drained nudge:\nstdout=%q\nstderr=%q\ncalls=%v", stdout.String(), stderr.String(), readFakeBDCalls(t, logPath))
	}

	calls := readFakeBDCalls(t, logPath)
	for _, c := range calls {
		if strings.Contains(c, "label=nudge:nudge-dead-other") || strings.Contains(c, "ci-wisp-dead999") {
			t.Errorf("hook touched unrelated dead letter: %s\nall calls:\n%s", c, strings.Join(calls, "\n"))
		}
	}
}

func TestPruneDeadQueuedNudges_RepairsByDirectBeadIDAndDoesNotRepeat(t *testing.T) {
	var listCalls, getCalls, updateCalls int
	missingRunner := func(_, name string, args ...string) ([]byte, error) {
		full := name + " " + strings.Join(args, " ")
		switch {
		case strings.HasPrefix(full, "bd list "),
			(strings.HasPrefix(full, "bd query ") && !strings.Contains(full, "id=ci-wisp-purged")):
			listCalls++
			return []byte(`[]`), nil
		case strings.HasPrefix(full, "bd query ") && strings.Contains(full, "id=ci-wisp-purged"):
			return []byte(`[]`), nil
		case strings.HasPrefix(full, "bd show "):
			getCalls++
			return nil, &bdNotFoundErr{msg: `Error: no issue found matching "ci-wisp-purged"`}
		case strings.HasPrefix(full, "bd update "):
			updateCalls++
			return nil, &bdNotFoundErr{msg: `Error: no issue found matching "ci-wisp-purged"`}
		}
		return []byte(`[]`), nil
	}
	store := beads.NudgesStore{Store: beads.NewBdStore(t.TempDir(), missingRunner)}
	front := nudgeFrontDoor(store)
	now := time.Now().UTC()
	state := &nudgeQueueState{
		Dead: []queuedNudge{
			{
				ID:        "nudge-purged-1",
				BeadID:    "ci-wisp-purged",
				Agent:     "mayor",
				Source:    "mail",
				Message:   "purged shadow",
				CreatedAt: now.Add(-24 * time.Hour),
				DeadAt:    now.Add(-24 * time.Hour),
				LastError: "session closed",
			},
		},
	}

	if err := pruneDeadQueuedNudges("", state, front, now, noMaintenanceDeadline()); err != nil {
		t.Fatalf("first pruneDeadQueuedNudges: %v", err)
	}
	if listCalls != 0 {
		t.Errorf("first pass issued %d list/query scans, want 0 (should check BeadID directly via Get)", listCalls)
	}
	if updateCalls != 0 {
		t.Errorf("first pass issued %d update calls on missing shadow, want 0", updateCalls)
	}
	if getCalls == 0 {
		t.Errorf("first pass getCalls = 0, want 1 direct Get of BeadID")
	}

	firstGets := getCalls
	if err := pruneDeadQueuedNudges("", state, front, now.Add(time.Minute), noMaintenanceDeadline()); err != nil {
		t.Fatalf("second pruneDeadQueuedNudges: %v", err)
	}
	if getCalls != firstGets || listCalls != 0 || updateCalls != 0 {
		t.Errorf("second pass re-queried already-verified dead letter: gets=%d->%d list=%d update=%d",
			firstGets, getCalls, listCalls, updateCalls)
	}
}

type bdNotFoundErr struct{ msg string }

func (e *bdNotFoundErr) Error() string { return e.msg }

// maybeRunHookCutoffHelper runs the real CLI hook function inside a child
// process spawned by cmdHookRun during cut-off tests, bypassing TestMain's
// test-only SIGTERM exit guard (newDoltLeakGuardedTestingM) and testscript PATH
// wrapper so the child's signal and PATH behavior matches the real gc binary.
func maybeRunHookCutoffHelper() {
	mode := os.Getenv("HOOK_CUTOFF_TEST_MODE")
	if mode == "" {
		return
	}
	mailCheckAPIClient = func(string) (*api.Client, string) { return nil, "helper-direct" }
	var code int
	switch mode {
	case "nudge-drain":
		code = cmdNudgeDrainWithFormat(nil, true, "", os.Stdout, os.Stderr)
	case "mail-check":
		code = cmdMailCheckWithFormat(nil, true, "", os.Stdout, os.Stderr)
	default:
		os.Exit(2)
	}
	os.Exit(code)
}

func runHookCutoffHelper(t *testing.T, mode, fakeBin, cityPath, sessionID, alias, sessionName, triggerMarker string, safetyTimeout time.Duration) (int, string, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	prev := hookRunExecutable
	hookRunExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { hookRunExecutable = prev })

	prevCtx := hookRunContext
	hookRunContext = func(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
		return newMarkerTimeoutContext(parent, triggerMarker, timeout)
	}
	t.Cleanup(func() { hookRunContext = prevCtx })

	t.Setenv("HOOK_CUTOFF_TEST_MODE", mode)
	t.Setenv("GC_TESTENV_PASSTHROUGH", "GC_CITY,GC_BEADS,GC_DOLT,GC_HOME,GC_CEILING_DIRECTORIES,GC_SESSION_ID,GC_ALIAS,GC_AGENT,GC_SESSION_NAME")
	t.Setenv("GC_DOLT", "skip")
	t.Setenv("GC_DOLT_HOST", "")
	t.Setenv("GC_DOLT_PORT", "")
	t.Setenv("BEADS_DOLT_SERVER_HOST", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	t.Setenv("GC_CITY", cityPath)
	t.Setenv("GC_BEADS", "bd")
	t.Setenv("GC_SESSION_ID", sessionID)
	t.Setenv("GC_ALIAS", alias)
	t.Setenv("GC_AGENT", alias)
	t.Setenv("GC_SESSION_NAME", sessionName)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BD_BIN", "")
	var stdout, stderr bytes.Buffer
	code := cmdHookRun([]string{"-hook-cutoff-helper"}, hookRunOptions{
		Timeout:         safetyTimeout,
		TimeoutExitCode: 0,
	}, nil, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestHookCutoff_NudgeDrainReleasesClaimOnCutoffBeforeWrite verifies that when
// the hook timeout cuts off `nudge drain --inject` after claiming a nudge (e.g.
// while validating a slow mail reference), the claim is released immediately
// back to Pending instead of being stranded in InFlight for the 2-minute lease.
func TestHookCutoff_NudgeDrainReleasesClaimOnCutoffBeforeWrite(t *testing.T) {
	const (
		sessionID   = "ci-wisp-cut1"
		alias       = "mayor"
		sessionName = "mayor"
	)
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)

	cityPath := setupHookPerfCity(t, "")
	fakeBin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "bd-calls.log")
	markerPath := filepath.Join(t.TempDir(), "slow-trap.marker")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logPath + `"
if [ "$1" = "--readonly" ]; then shift; fi
case "$1" in
  version) printf 'bd version 1.3.1 (test)\n'; exit 0 ;;
  context) exit 1 ;;
  show)
    shift
    if [ "$1" = "--json" ]; then shift; fi
    if [ "$1" = "` + sessionID + `" ]; then
      printf '[{"id":"` + sessionID + `","title":"mayor","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"mayor","session_name":"mayor","template":"mayor","agent_name":"mayor","state":"active","provider":"claude","continuation_epoch":"1"}}]\n'
      exit 0
    fi
    if [ "$1" = "ci-wisp-slowmail" ]; then
      printf 'hit\n' > "` + markerPath + `"
      sleep 10
      exit 1
    fi
    exit 1
    ;;
  query)
    case "$*" in
      *"label=gc:session"*|*"type=session"*)
        printf '[{"id":"` + sessionID + `","title":"mayor","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"mayor","session_name":"mayor","template":"mayor","agent_name":"mayor","state":"active","provider":"claude","continuation_epoch":"1","configured_named_session":"true","configured_named_identity":"mayor"}}]\n'
        exit 0
        ;;
      *) printf '[]\n'; exit 0 ;;
    esac
    ;;
  list)
    case "$*" in
      *"--id ` + sessionID + `"*)
        printf '[{"id":"` + sessionID + `","title":"mayor","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"mayor","session_name":"mayor","template":"mayor","agent_name":"mayor","state":"active","provider":"claude","continuation_epoch":"1","configured_named_session":"true","configured_named_identity":"mayor"}}]\n'
        exit 0
        ;;
      *) printf '[]\n'; exit 0 ;;
    esac
    ;;
  *) printf '[]\n'; exit 0 ;;
esac
`
	if err := os.WriteFile(filepath.Join(fakeBin, "bd"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake bd: %v", err)
	}

	now := time.Now().UTC()
	if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
		state.Pending = append(state.Pending, nudgequeue.Item{
			ID:           "nudge-cut-1",
			BeadID:       "ci-wisp-n-cut1",
			Agent:        alias,
			SessionID:    sessionID,
			Source:       "mail",
			Message:      "urgent mail reminder",
			Reference:    &nudgequeue.Reference{Kind: "mail", ID: "ci-wisp-slowmail"},
			CreatedAt:    now.Add(-time.Minute),
			DeliverAfter: now.Add(-time.Second),
			ExpiresAt:    now.Add(time.Hour),
		})
		return nil
	}); err != nil {
		t.Fatalf("seed nudge: %v", err)
	}

	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GC_CITY", cityPath)
	t.Setenv("GC_BEADS", "bd")
	t.Setenv("GC_SESSION_ID", sessionID)
	t.Setenv("GC_ALIAS", alias)
	t.Setenv("GC_AGENT", alias)
	t.Setenv("GC_SESSION_NAME", sessionName)

	code, _, stderr := runHookCutoffHelper(t, "nudge-drain", fakeBin, cityPath, sessionID, alias, sessionName, markerPath, 20*time.Second)
	if code != 0 {
		t.Fatalf("cmdHookRun = %d, want 0; stderr=%s", code, stderr)
	}
	if calls := readFakeBDCalls(t, logPath); !strings.Contains(strings.Join(calls, "\n"), "ci-wisp-slowmail") {
		t.Fatalf("test did not reach slow validation trap; stderr=%q calls=%v", stderr, calls)
	}

	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if len(state.InFlight) != 0 || len(state.Pending) != 1 || state.Pending[0].ID != "nudge-cut-1" {
		t.Fatalf("after mid-run cutoff: pending=%d inFlight=%d dead=%d (want pending=1, inFlight=0 so nudge is not stranded); stderr=%s",
			len(state.Pending), len(state.InFlight), len(state.Dead), stderr)
	}
}

// TestHookCutoff_NudgeDrainDoesNotLoseAckedNudgeOnLateDeadline verifies that
// if the hook timeout fires while post-ack metadata stamping is slow, the
// already-acked nudge is NEVER silently discarded from stdout.
func TestHookCutoff_NudgeDrainDoesNotLoseAckedNudgeOnLateDeadline(t *testing.T) {
	const (
		sessionID   = "ci-wisp-cut2"
		alias       = "mayor"
		sessionName = "mayor"
	)
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)

	cityPath := setupHookPerfCity(t, "")
	fakeBin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "bd-calls.log")
	markerPath := filepath.Join(t.TempDir(), "stamp-trap.marker")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logPath + `"
if [ "$1" = "--readonly" ]; then shift; fi
case "$1" in
  version) printf 'bd version 1.3.1 (test)\n'; exit 0 ;;
  context) exit 1 ;;
  show)
    shift
    if [ "$1" = "--json" ]; then shift; fi
    if [ "$1" = "` + sessionID + `" ]; then
      printf '[{"id":"` + sessionID + `","title":"mayor","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"mayor","session_name":"mayor","template":"mayor","agent_name":"mayor","state":"active","provider":"claude","continuation_epoch":"1"}}]\n'
      exit 0
    fi
    exit 1
    ;;
  update)
    case "$*" in
      *"last_nudge_delivered_at"*)
        printf 'hit\n' > "` + markerPath + `"
        sleep 10
        printf '{"id":"` + sessionID + `"}\n'
        exit 0
        ;;
    esac
    printf '{"id":"updated"}\n'
    exit 0
    ;;
  close) printf '{"id":"closed"}\n'; exit 0 ;;
  query)
    case "$*" in
      *"label=gc:session"*|*"type=session"*)
        printf '[{"id":"` + sessionID + `","title":"mayor","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"mayor","session_name":"mayor","template":"mayor","agent_name":"mayor","state":"active","provider":"claude","continuation_epoch":"1","configured_named_session":"true","configured_named_identity":"mayor"}}]\n'
        exit 0
        ;;
      *) printf '[]\n'; exit 0 ;;
    esac
    ;;
  list)
    case "$*" in
      *"--id ` + sessionID + `"*)
        printf '[{"id":"` + sessionID + `","title":"mayor","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"mayor","session_name":"mayor","template":"mayor","agent_name":"mayor","state":"active","provider":"claude","continuation_epoch":"1","configured_named_session":"true","configured_named_identity":"mayor"}}]\n'
        exit 0
        ;;
      *) printf '[]\n'; exit 0 ;;
    esac
    ;;
  *) printf '[]\n'; exit 0 ;;
esac
`
	if err := os.WriteFile(filepath.Join(fakeBin, "bd"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake bd: %v", err)
	}

	now := time.Now().UTC()
	if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
		state.Pending = append(state.Pending, nudgequeue.Item{
			ID:           "nudge-cut-2",
			BeadID:       "ci-wisp-n-cut2",
			Agent:        alias,
			SessionID:    sessionID,
			Source:       "session",
			Message:      "do not lose this nudge",
			CreatedAt:    now.Add(-time.Minute),
			DeliverAfter: now.Add(-time.Second),
			ExpiresAt:    now.Add(time.Hour),
		})
		return nil
	}); err != nil {
		t.Fatalf("seed nudge: %v", err)
	}

	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GC_CITY", cityPath)
	t.Setenv("GC_BEADS", "bd")
	t.Setenv("GC_SESSION_ID", sessionID)
	t.Setenv("GC_ALIAS", alias)
	t.Setenv("GC_AGENT", alias)
	t.Setenv("GC_SESSION_NAME", sessionName)

	code, stdout, stderr := runHookCutoffHelper(t, "nudge-drain", fakeBin, cityPath, sessionID, alias, sessionName, markerPath, 20*time.Second)
	if code != 0 {
		t.Fatalf("cmdHookRun = %d, want 0; stderr=%s", code, stderr)
	}
	if calls := readFakeBDCalls(t, logPath); !strings.Contains(strings.Join(calls, "\n"), "last_nudge_delivered_at") {
		t.Fatalf("test did not reach post-ack stamp trap; stdout=%q stderr=%q calls=%v", stdout, stderr, calls)
	}

	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	delivered := strings.Contains(stdout, "do not lose this nudge")
	stillPending := len(state.Pending) == 1 && state.Pending[0].ID == "nudge-cut-2"
	if !delivered && !stillPending {
		t.Fatalf("NUDGE LOST: stdout=%q, pending=%d, inFlight=%d, deliveries=%d, stderr=%s",
			stdout, len(state.Pending), len(state.InFlight), len(state.Deliveries), stderr)
	}
}

// TestHookCutoff_MailCheckDoesNotLoseAutoHandoffOnCutoff verifies that if the
// hook timeout fires while archiving an auto-handoff mail after writing stdout,
// the auto-handoff is NEVER archived while its stdout payload is discarded.
func TestHookCutoff_MailCheckDoesNotLoseAutoHandoffOnCutoff(t *testing.T) {
	const (
		sessionID   = "ci-wisp-cut3"
		alias       = "mayor"
		sessionName = "mayor"
	)
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)

	cityPath := setupHookPerfCity(t, "")
	fakeBin := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "bd-calls.log")
	archivedFlag := filepath.Join(t.TempDir(), "archived.flag")
	markerPath := filepath.Join(t.TempDir(), "archive-trap.marker")
	autoHandoffJSON := `[{"id":"ci-wisp-ah1","title":"Auto handoff","description":"Resume task X","status":"open","issue_type":"message","assignee":"mayor","from":"mayor","created_at":"2026-12-23T00:00:00Z","ephemeral":true,"labels":["thread:t1","gc:auto-handoff","gc:archive-after-inject"]}]`
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logPath + `"
if [ "$1" = "--readonly" ]; then shift; fi
case "$1" in
  version) printf 'bd version 1.3.1 (test)\n'; exit 0 ;;
  context) exit 1 ;;
  show)
    shift
    if [ "$1" = "--json" ]; then shift; fi
    if [ "$1" = "` + sessionID + `" ]; then
      printf '[{"id":"` + sessionID + `","title":"mayor","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"mayor","session_name":"mayor","template":"mayor","agent_name":"mayor","state":"active","provider":"claude","continuation_epoch":"1"}}]\n'
      exit 0
    fi
    if [ "$1" = "ci-wisp-ah1" ]; then
      printf '%s\n' '` + autoHandoffJSON + `'
      exit 0
    fi
    exit 1
    ;;
  query)
    case "$*" in
      *"type=message"*) printf '%s\n' '` + autoHandoffJSON + `'; exit 0 ;;
      *"label=gc:session"*|*"type=session"*)
        printf '[{"id":"` + sessionID + `","title":"mayor","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"mayor","session_name":"mayor","template":"mayor","agent_name":"mayor","state":"active","provider":"claude","continuation_epoch":"1","configured_named_session":"true","configured_named_identity":"mayor"}}]\n'
        exit 0
        ;;
      *) printf '[]\n'; exit 0 ;;
    esac
    ;;
  update)
    printf 'marked-read\n' >> "` + archivedFlag + `"
    printf 'hit\n' > "` + markerPath + `"
    sleep 10
    printf '{"id":"ci-wisp-ah1"}\n'
    exit 0
    ;;
  close)
    printf 'closed\n' >> "` + archivedFlag + `"
    printf '{"id":"ci-wisp-ah1"}\n'
    exit 0
    ;;
  list)
    case "$*" in
      *"--id ` + sessionID + `"*)
        printf '[{"id":"` + sessionID + `","title":"mayor","status":"open","issue_type":"session","ephemeral":true,"labels":["gc:session"],"metadata":{"alias":"mayor","session_name":"mayor","template":"mayor","agent_name":"mayor","state":"active","provider":"claude","continuation_epoch":"1","configured_named_session":"true","configured_named_identity":"mayor"}}]\n'
        exit 0
        ;;
      *) printf '[]\n'; exit 0 ;;
    esac
    ;;
  *) printf '[]\n'; exit 0 ;;
esac
`
	if err := os.WriteFile(filepath.Join(fakeBin, "bd"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake bd: %v", err)
	}

	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GC_CITY", cityPath)
	t.Setenv("GC_BEADS", "bd")
	t.Setenv("GC_SESSION_ID", sessionID)
	t.Setenv("GC_ALIAS", alias)
	t.Setenv("GC_AGENT", alias)
	t.Setenv("GC_SESSION_NAME", sessionName)

	code, stdout, stderr := runHookCutoffHelper(t, "mail-check", fakeBin, cityPath, sessionID, alias, sessionName, markerPath, 20*time.Second)
	if code != 0 {
		t.Fatalf("cmdHookRun = %d, want 0; stderr=%s", code, stderr)
	}
	if calls := readFakeBDCalls(t, logPath); !strings.Contains(strings.Join(calls, "\n"), "ci-wisp-ah1") {
		t.Fatalf("test did not reach auto-handoff archive trap; stdout=%q stderr=%q calls=%v", stdout, stderr, calls)
	}

	_, archivedErr := os.Stat(archivedFlag)
	wasArchived := archivedErr == nil
	delivered := strings.Contains(stdout, "Auto handoff")
	if wasArchived && !delivered {
		t.Fatalf("AUTO-HANDOFF LOST: mail was marked read/archived during hook run, yet stdout was discarded; stdout=%q stderr=%s", stdout, stderr)
	}
}
