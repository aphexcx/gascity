package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// escalateScriptPath is the on-disk copy of the escalation hook. The other
// tests in this package read the embedded FS because they assert on content;
// these run the script, so they need a real path.
const escalateScriptPath = "assets/scripts/escalate.sh"

// fakeGCBin writes a `gc` shim that appends its argv to a log and then behaves
// as body says. Returns the bin dir and the log path.
func fakeGCBin(t *testing.T, body string) (binDir, logPath string) {
	t.Helper()
	binDir = t.TempDir()
	logPath = filepath.Join(binDir, "gc.log")
	script := "#!/bin/sh\nprintf 'gc %s\\n' \"$*\" >> " + logPath + "\n" + body
	if err := os.WriteFile(filepath.Join(binDir, "gc"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake gc: %v", err)
	}
	return binDir, logPath
}

// escalationEnvKeys are the escalate.sh settings each test supplies itself. A
// live Gas City session exports GC_ESCALATION_RECIPIENT, so an inherited copy
// makes the default-recipient assertion read the host's routing rather than
// the script's own default.
var escalationEnvKeys = map[string]struct{}{
	"GC_ESCALATION_RECIPIENT":            {},
	"GC_ESCALATE_SEND_TIMEOUT_SECS":      {},
	"GC_ESCALATE_TIMEOUT_IS_UNCONFIRMED": {},
}

func runEscalate(t *testing.T, binDir string, extraEnv ...string) (string, error) {
	t.Helper()
	cmd := escalateCommand(binDir, extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func shellScriptCommand(shell string, args ...string) *exec.Cmd {
	return exec.Command(shell, args...)
}

func escalateCommand(binDir string, extraEnv ...string) *exec.Cmd {
	cmd := shellScriptCommand("bash", escalateScriptPath, "--subject", "Dolt backup: 1/2 databases failed to sync [MEDIUM]", "--message", "Failed databases: hq(sync failed)")
	inherited := os.Environ()
	env := make([]string, 0, len(inherited)+1+len(extraEnv))
	for _, entry := range inherited {
		if key, _, ok := strings.Cut(entry, "="); ok {
			if _, skip := escalationEnvKeys[key]; skip {
				continue
			}
		}
		env = append(env, entry)
	}
	env = append(env, "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	env = append(env, extraEnv...)
	cmd.Env = env
	return cmd
}

// TestEscalateWakesAnAgentRecipient pins that an escalation addressed to an
// agent session carries --notify.
//
// Without it the send writes a message bead and emits an event with no
// subscriber, so a paused agent finds the escalation only on a turn boundary
// it may never reach. That is not hypothetical: one city's backup advisory
// fired every six hours for a day and reached nobody, while the bead store it
// was warning about went 18 hours without a backup.
func TestEscalateWakesAnAgentRecipient(t *testing.T) {
	binDir, logPath := fakeGCBin(t, "exit 0\n")

	out, err := runEscalate(t, binDir, "GC_ESCALATION_RECIPIENT=local-core.manager")
	if err != nil {
		t.Fatalf("escalate.sh failed: %v\n%s", err, out)
	}

	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	if !strings.Contains(string(logged), "mail send local-core.manager --notify") {
		t.Fatalf("escalation to an agent must pass --notify, got:\n%s", logged)
	}
}

// TestEscalateDoesNotNotifyTheOperatorInbox is the other half of the same
// contract. `human` names an operator mail inbox with no session behind it, so
// there is nothing to wake and the flag would fail against it. The routing
// default is unchanged by this rule; only the wake is conditional.
func TestEscalateDoesNotNotifyTheOperatorInbox(t *testing.T) {
	binDir, logPath := fakeGCBin(t, "exit 0\n")

	out, err := runEscalate(t, binDir)
	if err != nil {
		t.Fatalf("escalate.sh failed: %v\n%s", err, out)
	}

	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	if !strings.Contains(string(logged), "mail send human ") {
		t.Fatalf("default recipient changed, got:\n%s", logged)
	}
	if strings.Contains(string(logged), "--notify") {
		t.Fatalf("the operator inbox has no session to wake; --notify must be omitted:\n%s", logged)
	}
}

// TestEscalateSurvivesAHangingWake pins that a wake outliving its bound does
// not take the caller down with it.
//
// The wake can block well past the send it follows, and escalate.sh runs
// inline in deterministic maintenance orders. An unbounded hang there would
// stall the very run that raised the alarm. The mail is already written by the
// time the wake blocks, so a bound that trips costs the wake and not the
// message, and reporting failure would make a caller retry a message that
// landed.
func TestEscalateSurvivesAHangingWake(t *testing.T) {
	realTimeout, err := exec.LookPath("timeout")
	if err != nil {
		t.Skipf("timeout(1) not available: %v", err)
	}
	binDir, logPath := fakeGCBin(t, "printf 'ready\\n' >&4\nexec sleep 30\n")
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = readyRead.Close(); _ = readyWrite.Close() })
	// This double expires only after gc has logged its send. The real timeout
	// below is a readiness watchdog, not the one-second behavior being tested.
	// Its failure must not masquerade as the injected timeout result.
	const timeoutDouble = `#!/bin/sh
if [ "$1" != 1 ]; then
    echo "unexpected send timeout: $1" >&2
    exit 125
fi
shift
"$GC_TEST_REAL_TIMEOUT" --kill-after=1 30 sh -c '
    "$@" 3<&- &
    child=$!
    trap '\''kill "$child" 2>/dev/null || :; wait "$child" 2>/dev/null || :'\'' EXIT
    trap '\''exit 125'\'' TERM
    IFS= read -r ready <&3 || exit 125
    [ "$ready" = ready ] || exit 125
    exit 42
' timeout-double "$@"
result=$?
if [ "$result" = 42 ]; then
    exit 124
fi
echo "fake gc readiness failed: $result" >&2
exit 125
`
	if err := os.WriteFile(filepath.Join(binDir, "timeout"), []byte(timeoutDouble), 0o755); err != nil {
		t.Fatalf("write timeout double: %v", err)
	}

	cmd := escalateCommand(binDir,
		"GC_TEST_REAL_TIMEOUT="+realTimeout,
		"GC_ESCALATION_RECIPIENT=local-core.manager",
		"GC_ESCALATE_SEND_TIMEOUT_SECS=1")
	cmd.ExtraFiles = []*os.File{readyRead, readyWrite}
	output, err := cmd.CombinedOutput()
	out := string(output)
	if err != nil {
		t.Fatalf("a hung wake must not fail the escalation: %v\n%s", err, out)
	}
	if !strings.Contains(out, "wake exceeded") {
		t.Errorf("an abandoned wake must say so rather than pass silently:\n%s", out)
	}

	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	if !strings.Contains(string(logged), "mail send local-core.manager --notify") {
		t.Fatalf("the send must still have been attempted:\n%s", logged)
	}
}

// TestEscalateRealTimeoutBoundsCommand owns the real timeout boundary. A
// deadline can expire before gc starts; send ordering belongs to the ready
// fixture above, while this proof requires the actual timeout to stop a hang.
func TestEscalateRealTimeoutBoundsCommand(t *testing.T) {
	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skipf("timeout(1) not available: %v", err)
	}
	binDir, _ := fakeGCBin(t, "exec sleep 30\n")
	out, err := runEscalate(t, binDir,
		"GC_ESCALATION_RECIPIENT=local-core.manager",
		"GC_ESCALATE_SEND_TIMEOUT_SECS=1")
	if err != nil {
		t.Fatalf("a hung command must not fail the escalation: %v\n%s", err, out)
	}
	if !strings.Contains(out, "wake exceeded 1s") {
		t.Fatalf("real timeout must bound the command:\n%s", out)
	}
}

func TestT3Opus2CorePackScriptsTreatExit4AsStored(t *testing.T) {
	t.Run("escalate_treats_exit_4_as_stored_in_best_effort_mode", func(t *testing.T) {
		binDir, logPath := fakeGCBin(t, "exit 4\n")
		out, err := runEscalate(t, binDir, "GC_ESCALATION_RECIPIENT=local-core.manager")
		if err != nil {
			t.Fatalf("escalate.sh failed on gc mail send exit 4 (stored, wake failed): %v\n%s", err, out)
		}
		logged, readErr := os.ReadFile(logPath)
		if readErr != nil {
			t.Fatalf("read gc log: %v", readErr)
		}
		if !strings.Contains(string(logged), "mail send local-core.manager --notify") {
			t.Fatalf("expected mail send --notify attempt, got:\n%s", logged)
		}
	})

	t.Run("notify_on_human_gate_creation_treats_exit_4_as_stored_and_dedups", func(t *testing.T) {
		if _, err := exec.LookPath("jq"); err != nil {
			t.Skip("jq not installed")
		}
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sendLog := filepath.Join(tmp, "sends.log")
		fakeGC := `#!/bin/sh
case "$1 $2" in
  "events --type"*)
    printf '{"payload":{"id":"gt-1","issue_type":"gate"}}\n'
    exit 0
    ;;
  "rig list")
    printf '{"rigs":[]}\n'
    exit 0
    ;;
  "bd show")
    printf '{"id":"gt-1","status":"open","await_type":"human","assignee":"worker","title":"Approve release"}\n'
    exit 0
    ;;
  "mail send")
    printf 'send %s\n' "$*" >> "` + sendLog + `"
    exit 4
    ;;
esac
exit 0
`
		if err := os.WriteFile(filepath.Join(binDir, "gc"), []byte(fakeGC), 0o755); err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(tmp, "state")
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runOnce := func() (string, error) {
			cmd := shellScriptCommand("bash", "assets/scripts/notify-on-human-gate-creation.sh")
			cmd.Env = []string{
				"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"HOME=" + tmp,
				"GC_CITY=" + tmp,
				"GC_PACK_STATE_DIR=" + stateDir,
				"GC_ESCALATION_RECIPIENT=worker",
			}
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		if out, err := runOnce(); err != nil {
			t.Fatalf("first run failed on exit 4: %v\n%s", err, out)
		}
		if out, err := runOnce(); err != nil {
			t.Fatalf("second run failed: %v\n%s", err, out)
		}
		raw, err := os.ReadFile(sendLog)
		if err != nil {
			t.Fatalf("read send log: %v", err)
		}
		sendCount := 0
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "send ") {
				sendCount++
			}
		}
		if sendCount != 1 {
			t.Fatalf("expected 1 stored mail across two sweeps on exit 4, got %d:\n%s", sendCount, string(raw))
		}
	})

	t.Run("renudge_stale_human_gates_treats_exit_4_as_stored_and_dedups", func(t *testing.T) {
		if _, err := exec.LookPath("jq"); err != nil {
			t.Skip("jq not installed")
		}
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sendLog := filepath.Join(tmp, "sends.log")
		fakeGC := `#!/bin/sh
case "$1 $2" in
  "rig list")
    printf '{"rigs":[]}\n'
    exit 0
    ;;
  "bd gate")
    printf '[{"id":"gt-2","status":"open","await_type":"human","created_at":"2020-01-01T00:00:00Z"}]\n'
    exit 0
    ;;
  "bd show")
    printf '{"id":"gt-2","status":"open","await_type":"human","assignee":"worker","title":"Stale approval"}\n'
    exit 0
    ;;
  "mail send")
    printf 'send %s\n' "$*" >> "` + sendLog + `"
    exit 4
    ;;
esac
exit 0
`
		if err := os.WriteFile(filepath.Join(binDir, "gc"), []byte(fakeGC), 0o755); err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(tmp, "state")
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runOnce := func() (string, error) {
			cmd := shellScriptCommand("bash", "assets/scripts/renudge-stale-human-gates.sh")
			cmd.Env = []string{
				"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"HOME=" + tmp,
				"GC_CITY=" + tmp,
				"GC_PACK_STATE_DIR=" + stateDir,
				"GC_ESCALATION_RECIPIENT=worker",
				"GC_STALE_GATE_THRESHOLD=1m",
				"GC_STALE_GATE_RENUDGE_INTERVAL=1h",
			}
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		if out, err := runOnce(); err != nil {
			t.Fatalf("first renudge run failed on exit 4: %v\n%s", err, out)
		}
		if out, err := runOnce(); err != nil {
			t.Fatalf("second renudge run failed: %v\n%s", err, out)
		}
		raw, err := os.ReadFile(sendLog)
		if err != nil {
			t.Fatalf("read send log: %v", err)
		}
		sendCount := 0
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "send ") {
				sendCount++
			}
		}
		if sendCount != 1 {
			t.Fatalf("expected 1 stored re-nudge mail across two sweeps on exit 4, got %d:\n%s", sendCount, string(raw))
		}
	})

	t.Run("jsonl_export_treats_exit_4_from_escalate_as_escalated", func(t *testing.T) {
		raw, err := os.ReadFile("assets/scripts/jsonl-export.sh")
		if err != nil {
			t.Fatalf("read jsonl-export.sh: %v", err)
		}
		body := string(raw)
		if !strings.Contains(body, "-eq 4") {
			t.Fatalf("jsonl-export.sh does not treat escalate exit 4 as stored before mark_push_failure_escalated")
		}
	})
}
