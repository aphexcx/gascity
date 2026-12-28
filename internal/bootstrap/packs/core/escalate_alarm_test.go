package core

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// alarmGC is a fake gc whose mailbox may hold an earlier mail of the incident:
// MAILBOX is unread, read, unknown (gc cannot list the mailbox) or empty (no
// mail stands).
const alarmGC = `case "$*" in
"mail send "*)
    if [ -n "$MAILBOX" ] && [ ! -e "$ARCHIVED" ]; then
        echo 'Suppressed duplicate of hq-1 to human (dedup key "dolt-backup:hq")'
    else
        echo 'Sent message hq-2 to human'
    fi ;;
"mail archive "*" --dry-run "*)
    case "$MAILBOX" in
    unread) echo '{"count":1,"ids":["hq-1"]}' ;;
    read) echo '{"count":0,"ids":[]}' ;;
    *) exit 1 ;;
    esac ;;
"mail archive hq-1") : >"$ARCHIVED" ;;
esac
exit 0
`

// TestEscalateHoldsBackWhileTheLastMailIsUnread pins the mailbox half of an
// incident: one unread mail for each key. A mail that was read makes room for
// the next, one gc cannot vouch for as read does not, and a run that mailed
// nothing about a change exits 3 and leaves the record as it was.
func TestEscalateHoldsBackWhileTheLastMailIsUnread(t *testing.T) {
	const (
		send = "gc mail send human -s Dolt backup failed [MEDIUM] -m now --dedup dolt-backup:hq"
		look = "gc mail archive --all-recipients --dedup dolt-backup:hq --dry-run --json"
	)
	for _, tc := range []struct {
		name, now, fingerprint, standing string
		exit                             int
		sent                             bool
		calls                            []string
	}{
		{"changed, none stands", "2000", "hq:auth", "", 0, true, []string{send}},
		{"changed, unread", "2000", "hq:auth", "unread", 3, false, []string{send, look}},
		{"changed, read", "2000", "hq:auth", "read", 0, true, []string{send, look, "gc mail archive hq-1", send}},
		{"changed, gc cannot say", "2000", "hq:auth", "unknown", 3, false, []string{send, look}},
		{"unchanged, read, reminder not due", "2000", "hq:timeout", "read", 0, false, nil},
		{"unchanged, read, reminder due", "90000", "hq:timeout", "read", 0, true, []string{send, look, "gc mail archive hq-1", send}},
		{"unchanged, unread, reminder due", "90000", "hq:timeout", "unread", 0, false, []string{send, look}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binDir, logPath := fakeGCBin(t, alarmGC)
			incidentDir := t.TempDir()
			if out, err := runIncidentEscalate(t, binDir, incidentDir, "1000", "hq:timeout", "first"); err != nil {
				t.Fatalf("first alarm: %v\n%s", err, out)
			}
			before := incidentStates(t, incidentDir)
			if err := os.WriteFile(logPath, nil, 0o644); err != nil {
				t.Fatal(err)
			}

			out, err := runIncidentEscalate(t, binDir, incidentDir, tc.now, tc.fingerprint, "now",
				"MAILBOX="+tc.standing, "ARCHIVED="+filepath.Join(t.TempDir(), "archived"))
			exit := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exit = exitErr.ExitCode()
			}
			if exit != tc.exit {
				t.Fatalf("exit = %d, want %d:\n%s", exit, tc.exit, out)
			}
			logged, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			var calls []string
			for line := range strings.Lines(string(logged)) {
				calls = append(calls, strings.TrimSpace(line))
			}
			if !slices.Equal(calls, tc.calls) {
				t.Fatalf("gc calls = %q, want %q", calls, tc.calls)
			}
			if recorded := incidentStates(t, incidentDir) != before; recorded != tc.sent {
				t.Fatalf("incident recorded again: %t, want %t:\n%s", recorded, tc.sent, out)
			}
			if !tc.sent && !strings.Contains(out, "escalate: incident dolt-backup:hq ") {
				t.Fatalf("a run that mailed nothing must say why:\n%s", out)
			}
		})
	}
}

// TestEscalateWithoutAKeyAsksNothingOfTheMailbox pins that an escalation that
// is no incident is one plain send, as before keys.
func TestEscalateWithoutAKeyAsksNothingOfTheMailbox(t *testing.T) {
	binDir, logPath := fakeGCBin(t, alarmGC)
	if out, err := runEscalate(t, binDir); err != nil {
		t.Fatalf("escalate.sh failed: %v\n%s", err, out)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logged), "archive") || strings.Contains(string(logged), "--dedup") {
		t.Fatalf("an escalation without a key used the mailbox:\n%s", logged)
	}
}

// wakeGC is a fake gc with one mailbox: the first alarm is stored and stays
// unread, and each later one is held back for it. WAKE_FAILS makes gc fail to
// ask for the recipient's turn, whether for the mail or by itself.
const wakeGC = `case "$*" in
"mail send "*)
    if [ -e "$0.stored" ]; then
        echo "Suppressed duplicate of hq-1 to $3 (dedup key \"dolt-backup:hq\")"
        exit 0
    fi
    : >"$0.stored"
    echo "Sent message hq-1 to $3"
    [ -z "$WAKE_FAILS" ] || exit 4 ;;
"mail archive "*" --dry-run "*) echo '{"count":1,"ids":["hq-1"]}' ;;
"session nudge "*) [ -z "$WAKE_FAILS" ] || exit 1 ;;
esac
exit 0
`

// TestEscalateAsksForTheTurnOfAnUnreadAlarm pins that a wake that failed is
// asked for again. The alarm's mail is stored once and stays unread; the runs
// held back for it ask for the agent's turn, once for a reminder interval and
// once for each change, until gc could ask. Once the interval has passed every
// run is due, because nothing is mailed that would start it again, and the
// second one within an interval (91000 after 90000) asks for no turn: the
// interval sets the pace, not how often the order runs. The human mailbox has no
// turn to ask for.
func TestEscalateAsksForTheTurnOfAnUnreadAlarm(t *testing.T) {
	type run struct {
		now, fingerprint string
		wakeFails        bool
		turns            int
	}
	for _, tc := range []struct {
		name, recipient string
		runs            []run
	}{
		{"the wake failed once", "manager", []run{
			{"1000", "hq:timeout", true, 0},
			{"2000", "hq:timeout", false, 0},
			{"90000", "hq:timeout", false, 1},
			{"91000", "hq:timeout", false, 0},
			{"180000", "hq:timeout", false, 1},
		}},
		{"the wake fails again", "manager", []run{
			{"1000", "hq:timeout", true, 0},
			{"90000", "hq:timeout", true, 1},
			{"91000", "hq:timeout", false, 1},
			{"92000", "hq:timeout", false, 0},
		}},
		{"the alarm changes while its mail is unread", "manager", []run{
			{"1000", "hq:timeout", true, 0},
			{"2000", "hq:auth", false, 1},
			{"3000", "hq:auth", false, 0},
			{"4000", "hq:disk", false, 1},
		}},
		{"human has no turn", "human", []run{
			{"1000", "hq:timeout", false, 0},
			{"90000", "hq:timeout", false, 0},
			{"91000", "hq:auth", false, 0},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binDir, logPath := fakeGCBin(t, wakeGC)
			incidentDir := t.TempDir()
			var stored int
			for i, r := range tc.runs {
				if err := os.WriteFile(logPath, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				env := []string{"GC_ESCALATION_RECIPIENT=" + tc.recipient}
				if r.wakeFails {
					env = append(env, "WAKE_FAILS=1")
				}
				out, _ := runIncidentEscalate(t, binDir, incidentDir, r.now, r.fingerprint, "now", env...)
				stored += strings.Count(out, "Sent message ")
				logged, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				if turns := strings.Count(string(logged), "gc session nudge "+tc.recipient+" "); turns != r.turns || strings.Count(string(logged), "gc session nudge ") != r.turns {
					t.Errorf("run %d at %s asked for %d turns, want %d:\n%s%s", i+1, r.now, turns, r.turns, logged, out)
				}
				if named := strings.Count(string(logged), " --dedupe-key dolt-backup:hq --mail hq-1\n"); named != r.turns {
					t.Errorf("run %d at %s gave gc the unread mail with %d of %d nudges:\n%s", i+1, r.now, named, r.turns, logged)
				}
			}
			if stored != 1 {
				t.Errorf("mails stored = %d, want 1", stored)
			}
		})
	}
}

// TestEscalateNudgeNamesTheMailThatIsUnread pins the words that ask for the turn
// of an unread alarm. The mail they point to reports the incident as it was, so
// a change since then is not said to be in it, and an incident whose record is
// gone may have changed.
func TestEscalateNudgeNamesTheMailThatIsUnread(t *testing.T) {
	const (
		subject = "Dolt backup failed [MEDIUM]"
		earlier = "An earlier mail about this incident is unread: gc mail read hq-1. The incident "
	)
	for _, tc := range []struct {
		name, fingerprint string
		forgotten         bool
		want              string
	}{
		{"unchanged", "hq:timeout", false, subject + " is unread: gc mail read hq-1"},
		{"changed", "hq:auth", false, earlier + "has changed since then, now: " + subject},
		{"no record of the mail", "hq:timeout", true, earlier + "may have changed since then, now: " + subject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binDir, logPath := fakeGCBin(t, wakeGC)
			incidentDir := t.TempDir()
			if out, err := runIncidentEscalate(t, binDir, incidentDir, "1000", "hq:timeout", "first", "GC_ESCALATION_RECIPIENT=manager"); err != nil {
				t.Fatalf("first alarm: %v\n%s", err, out)
			}
			if tc.forgotten {
				incidentDir = t.TempDir()
			}
			out, _ := runIncidentEscalate(t, binDir, incidentDir, "90000", tc.fingerprint, "now", "GC_ESCALATION_RECIPIENT=manager")
			logged, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if want := "gc session nudge manager " + tc.want + " --dedupe-key "; !strings.Contains(string(logged), want) {
				t.Fatalf("gc calls:\n%s\nwant %q\n%s", logged, want, out)
			}
		})
	}
}

func incidentStates(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		all.Write(data)
	}
	return all.String()
}
