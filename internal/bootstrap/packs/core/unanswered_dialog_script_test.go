package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/events"
)

const reportUnansweredDialogPath = "assets/scripts/report-unanswered-dialog.sh"

// unansweredDialogCity is a fake gc for a city in which the messages of the
// sessions s-1 to s-$FAKE_STUCK (one by default) are refused at a dialog. The
// refusal repeats with every retry, and only some callers know the session's id.
const unansweredDialogCity = `case "$1 $2" in
"events --type")
    for n in $(seq "${FAKE_STUCK:-1}"); do
        printf '{"type":"session.dialog_unanswered","subject":"s-%s","payload":{"session_id":"s-%s","session_name":"worker-s-%s","reason":"the menu stayed up"}}\n' "$n" "$n" "$n"
        printf '{"type":"session.dialog_unanswered","subject":"worker-s-%s","payload":{"session_name":"worker-s-%s","reason":"the menu stayed up"}}\n' "$n" "$n"
    done ;;
"session list")
    [ -z "${FAKE_NO_SESSIONS:-}" ] || exit 1
    printf '%s\n' '{"sessions":[{"id":"s-0","rig":"other"},{"id":"s-1","rig":"shop","session_name":"worker-s-1","agent_name":"shop/worker-1"}]}' ;;
"bd list")
    printf '%s\n' '[{"id":"sh-7","assignee":"s-1"},{"id":"sh-8","assignee":"s-0"}]' ;;
"mail send") exit "${FAKE_MAIL_EXIT:-0}" ;;
esac
`

func runReportUnansweredDialog(t *testing.T, binDir, stateDir string, extraEnv ...string) (string, error) {
	t.Helper()
	skip := map[string]struct{}{
		"GC_PACK_STATE_DIR": {}, "GC_SYSTEM_PACKS_DIR": {}, "GC_ESCALATE_SCRIPT": {}, "GC_ESCALATE_SEARCH_PACKS": {}, "GC_CITY": {},
	}
	for key := range escalationEnvKeys {
		skip[key] = struct{}{}
	}
	env := append([]string{"GC_PACK_STATE_DIR=" + stateDir, "GC_CITY=" + stateDir, "GC_ESCALATION_RECIPIENT=overseer"}, extraEnv...)
	return runPackScript(t, reportUnansweredDialogPath, binDir, skip, env)
}

func TestReportUnansweredDialogOrder(t *testing.T) {
	assertEventExecOrder(t, "report-unanswered-dialog.toml", events.SessionDialogUnanswered, "report-unanswered-dialog.sh")
}

// The city's own recipient hears once of a session that stands at a dialog gc
// could not answer, with the ticket the session holds, however often its
// messages are refused.
func TestReportUnansweredDialogTellsTheRecipientOnce(t *testing.T) {
	binDir, logPath := fakeGCBin(t, unansweredDialogCity)
	stateDir := t.TempDir()
	for range 3 {
		if out, err := runReportUnansweredDialog(t, binDir, stateDir); err != nil {
			t.Fatalf("script failed: %v\n%s", err, out)
		}
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(logged), "gc mail send overseer "); got != 1 {
		t.Fatalf("mails = %d, want 1:\n%s", got, logged)
	}
	for _, want := range []string{"worker-s-1", "sh-7", "the menu stayed up", "bd list --rig shop"} {
		if !strings.Contains(string(logged), want) {
			t.Errorf("no %q in:\n%s", want, logged)
		}
	}
	if strings.Contains(string(logged), "sh-8") {
		t.Errorf("another session's ticket is named in:\n%s", logged)
	}
}

// A mail that did not go out is not counted as a report: the run fails, and the
// next one sends it.
func TestReportUnansweredDialogRetriesAFailedMail(t *testing.T) {
	binDir, logPath := fakeGCBin(t, unansweredDialogCity)
	stateDir := t.TempDir()
	if out, err := runReportUnansweredDialog(t, binDir, stateDir, "FAKE_MAIL_EXIT=1"); err == nil {
		t.Fatalf("script passed although its mail failed:\n%s", out)
	}
	if out, err := runReportUnansweredDialog(t, binDir, stateDir); err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(logged), "gc mail send overseer "); got != 2 {
		t.Fatalf("mails = %d, want the failed one and its retry:\n%s", got, logged)
	}
}

// A lookup that failed is not a session without a ticket.
func TestReportUnansweredDialogSaysThatTheLookupFailed(t *testing.T) {
	binDir, logPath := fakeGCBin(t, unansweredDialogCity)
	if out, err := runReportUnansweredDialog(t, binDir, t.TempDir(), "FAKE_NO_SESSIONS=1"); err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), "Ticket: not known, the lookup failed") {
		t.Fatalf("the failed lookup is not named in:\n%s", logged)
	}
}

// One entry of the state file: when a session was last refused, and last
// reported. A session refused again after a pause stands at a new dialog, and
// one refused for hours is reported again, so a second standing soon after the
// first is not passed over for ever.
func TestReportUnansweredDialogReportsAgain(t *testing.T) {
	ago := func(d time.Duration) int64 { return time.Now().Add(-d).Unix() }
	for name, tc := range map[string]struct {
		state string
		want  int
	}{
		"refused all the time":        {fmt.Sprintf(`{"worker-s-1":{"seen":%d,"reported":%d}}`, ago(time.Minute), ago(time.Hour)), 0},
		"refused again after a pause": {fmt.Sprintf(`{"worker-s-1":{"seen":%d,"reported":%d}}`, ago(45*time.Minute), ago(time.Hour)), 1},
		"refused for hours":           {fmt.Sprintf(`{"worker-s-1":{"seen":%d,"reported":%d}}`, ago(time.Minute), ago(5*time.Hour)), 1},
		"a state nobody can read":     {`{"worker-s-1":"yesterday","worker-s-2":{"seen":"?"}}`, 1},
		"a state that is no JSON":     {`{"worker-s-1":`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			binDir, logPath := fakeGCBin(t, unansweredDialogCity)
			stateDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(stateDir, "unanswered-dialog-state.json"), []byte(tc.state), 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := runReportUnansweredDialog(t, binDir, stateDir); err != nil {
				t.Fatalf("script failed: %v\n%s", err, out)
			}
			logged, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(logged), "gc mail send overseer "); got != tc.want {
				t.Fatalf("mails = %d, want %d:\n%s", got, tc.want, logged)
			}
		})
	}
}

// With many sessions at a dialog the run can be cut off at its time limit. Every
// report is saved before the next mail goes out, so the next run repeats none,
// and the slow list of sessions is read once.
func TestReportUnansweredDialogSavesEveryReportAtOnce(t *testing.T) {
	const sessions = 5
	binDir, logPath := fakeGCBin(t, `if [ "$1 $2" = "mail send" ]; then
    echo "saved before this mail: $(jq length "$GC_PACK_STATE_DIR/unanswered-dialog-state.json" 2>/dev/null || echo 0)" >> "$(dirname "$0")/gc.log"
fi
`+unansweredDialogCity)
	if out, err := runReportUnansweredDialog(t, binDir, t.TempDir(), fmt.Sprintf("FAKE_STUCK=%d", sessions)); err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logged := string(data)
	for sent := range sessions {
		if want := fmt.Sprintf("saved before this mail: %d\n", sent); strings.Count(logged, want) != 1 {
			t.Errorf("no single %q in:\n%s", want, logged)
		}
	}
	if got := strings.Count(logged, "gc session list"); got != 1 {
		t.Errorf("sessions listed %d times, want once", got)
	}
}
