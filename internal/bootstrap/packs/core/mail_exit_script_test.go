package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPackScriptsKeepAMailWhoseTurnWasLost pins what the shipped senders do
// with gc's exit 4: the mail is stored and only the recipient's turn was not
// requested. Each run after it finds the send recorded and mails nothing, so
// the recipient does not get the same mail on every sweep. The two orders
// declare the lost turn to the controller, which drops the output of an order
// that exits 0. Exit 1 stays a failure that the next run sends again.
func TestPackScriptsKeepAMailWhoseTurnWasLost(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not available: %v", err)
	}
	const gate = `{"id":"hq-1","issue_type":"gate","await_type":"human","status":"open","assignee":"manager","created_at":"2020-01-01T00:00:00Z"}`
	const gc = `case "$*" in
"events "*) printf '{"payload":{"bead":%s}}\n' '` + gate + `' ;;
"bd gate list "*|"bd show "*) printf '[%s]\n' '` + gate + `' ;;
"mail send "*) exit "$SEND_EXIT" ;;
esac
exit 0
`
	for _, script := range []struct {
		name, said string
		order      bool
		args       []string
	}{
		{"escalate.sh", "gc could not request its wake", false, []string{"--subject", "Backup failed", "--incident-key", "backup"}},
		{"notify-on-human-gate-creation.sh", "gc could not request a turn", true, nil},
		{"renudge-stale-human-gates.sh", "gc could not request a turn", true, nil},
	} {
		for _, tt := range []struct {
			exit  string
			sends int
		}{{"4", 1}, {"1", 2}} {
			t.Run(script.name+" exit "+tt.exit, func(t *testing.T) {
				binDir, logPath := fakeGCBin(t, gc)
				state := t.TempDir()
				env := []string{
					"SEND_EXIT=" + tt.exit, "GC_CITY=" + state, "GC_PACK_STATE_DIR=" + state,
					"GC_ESCALATE_INCIDENT_DIR=" + state, "GC_ESCALATION_RECIPIENT=manager",
				}
				var said string
				for run := range 2 {
					outcome := filepath.Join(t.TempDir(), "outcome.json")
					out, err := runPackScript(t, "assets/scripts/"+script.name, binDir, escalationEnvKeys, append(env, "GC_ORDER_OUTCOME_FILE="+outcome), script.args...)
					if (err != nil) != (tt.exit == "1") {
						t.Fatalf("script error = %v on gc exit %s:\n%s", err, tt.exit, out)
					}
					said += out
					declared, _ := os.ReadFile(outcome)
					want := script.order && tt.exit == "4" && run == 0
					if got := strings.Contains(string(declared), `"scope":"hq-1","reason":"mailed manager, but gc could not request a turn"`); got != want {
						t.Fatalf("run %d on gc exit %s declared %q, want the lost turn named: %t", run+1, tt.exit, declared, want)
					}
				}
				if got := mailSends(t, logPath); got != tt.sends {
					t.Fatalf("mails sent in two runs = %d, want %d:\n%s", got, tt.sends, said)
				}
				if strings.Contains(said, script.said) != (tt.exit == "4") {
					t.Fatalf("output on gc exit %s:\n%s", tt.exit, said)
				}
			})
		}
	}
}

// TestRenudgeStaleHumanGatesTimeoutFitsItsSends pins the order's timeout
// between two bounds: a send can wait 40 seconds on a busy nudge queue, and the
// cooldown counts from a run's start, so a sweep that times out at or above the
// interval is followed at once by the next.
func TestRenudgeStaleHumanGatesTimeoutFitsItsSends(t *testing.T) {
	const file = "renudge-stale-human-gates.toml"
	o := readOrder(t, file)
	interval, err := time.ParseDuration(o.Interval)
	if err != nil {
		t.Fatalf("%s: interval %q is not a valid duration: %v", file, o.Interval, err)
	}
	if timeout := o.TimeoutOrDefault(); timeout >= interval || timeout < 5*40*time.Second {
		t.Errorf("%s: timeout %s, want room for five slow sends and less than the interval %s", file, timeout, interval)
	}
}

// TestNotifyOnHumanGateCreationKeepsWhatItSentWhenCutOff pins that a run ended
// by its order's timeout, here while its second send waits, has recorded the
// first: the next run mails only the second gate again.
func TestNotifyOnHumanGateCreationKeepsWhatItSentWhenCutOff(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not available: %v", err)
	}
	binDir, logPath := fakeGCBin(t, `gate() { printf '{"id":"%s","issue_type":"gate","await_type":"human","status":"open","assignee":"manager"}' "$1"; }
case "$*" in
"events "*) for id in hq-1 hq-2; do printf '{"payload":{"bead":%s}}\n' "$(gate $id)"; done ;;
"bd show "*) printf '[%s]\n' "$(gate "$3")" ;;
"mail send "*hq-2*) [ -z "$CUT_OFF" ] || kill -9 "$PPID" ;;
esac
exit 0
`)
	state := t.TempDir()
	for _, tt := range []struct {
		cutOff string
		sends  int
	}{{"yes", 2}, {"", 3}} {
		out, err := runPackScript(t, "assets/scripts/notify-on-human-gate-creation.sh", binDir, escalationEnvKeys,
			[]string{"GC_CITY=" + state, "GC_PACK_STATE_DIR=" + state, "CUT_OFF=" + tt.cutOff})
		if (err != nil) != (tt.cutOff != "") {
			t.Fatalf("cut off %q: script error = %v:\n%s", tt.cutOff, err, out)
		}
		if got := mailSends(t, logPath); got != tt.sends {
			t.Fatalf("cut off %q: mails sent so far = %d, want %d:\n%s", tt.cutOff, got, tt.sends, out)
		}
	}
}
