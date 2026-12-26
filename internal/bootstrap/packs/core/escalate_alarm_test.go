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
