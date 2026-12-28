package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// gateReminderRun is one state directory shared by the runs of one test of the
// stale-gate order. Its fake gc answers from the environment: GATE_STATUS is
// what gc says of the only gate, hq-1. MAIL_STANDS leaves the gate's earlier
// mail, hq-mail-1, in the mailbox until it is archived, and MAIL_READ marks it as
// read.
type gateReminderRun struct {
	t      *testing.T
	state  string
	binDir string
	log    string
}

func newGateReminderRun(t *testing.T) *gateReminderRun {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not available: %v", err)
	}
	binDir, log := fakeGCBin(t, `gate='{"id":"hq-1","issue_type":"gate","await_type":"human","status":"'"$GATE_STATUS"'","assignee":"'"$GATE_ASSIGNEE"'","created_at":"2020-01-01T00:00:00Z"}'
case "$*" in
"rig list "*) printf '{"rigs":[{"name":"app","prefix":"hq","hq":false}]}' ;;
"bd gate list --rig app "*)
    [ -z "$LIST_FAILS" ] || exit 1
    if [ "$GATE_STATUS" = open ] && [ -z "$LIST_SHORT" ]; then printf '[%s]' "$gate"; else printf '[]'; fi ;;
"bd gate list "*) printf '[]' ;;
"bd show hq-1 --rig app "*) [ -z "$SHOW_FAILS" ] || exit 1; printf '[%s]' "$gate" ;;
"mail send "*)
    if [ -n "$MAIL_STANDS" ] && [ ! -e "$0.archived" ]; then
        echo "Suppressed duplicate of hq-mail-1 to $GATE_ASSIGNEE (dedup key \"gate:hq-1\")"
    else
        echo "Sent message hq-mail-1 to $GATE_ASSIGNEE"
    fi ;;
"session nudge "*) exit "${NUDGE_EXIT:-0}" ;;
"mail archive "*)
    [ -z "$ARCHIVE_SAYS" ] || { echo "$ARCHIVE_SAYS" >&2; exit 1; }
    case "$*" in
    *" --include-read --dry-run "*) [ -z "$LOOK_FAILS" ] || exit 1; echo '{"count":1,"ids":["hq-mail-1"]}' ;;
    *" --dry-run "*) if [ -n "$MAIL_READ" ]; then echo '{"count":0,"ids":[]}'; else echo '{"count":1,"ids":["hq-mail-1"]}'; fi ;;
    "mail archive hq-mail-1") : >"$0.archived" ;;
    esac ;;
esac
exit 0
`)
	return &gateReminderRun{t: t, state: t.TempDir(), binDir: binDir, log: log}
}

// pass runs the order once and returns the gc calls it made that write
// something, its output, and what it declared to the controller.
func (r *gateReminderRun) pass(wantErr bool, env ...string) (calls []string, out, declared string) {
	r.t.Helper()
	if err := os.WriteFile(r.log, nil, 0o644); err != nil {
		r.t.Fatal(err)
	}
	outcome := filepath.Join(r.t.TempDir(), "outcome.json")
	out, err := runPackScript(r.t, "assets/scripts/renudge-stale-human-gates.sh", r.binDir, escalationEnvKeys, append([]string{
		"GC_CITY=" + r.state, "GC_PACK_STATE_DIR=" + r.state, "GC_ORDER_OUTCOME_FILE=" + outcome,
		"GC_STALE_GATE_RENUDGE_INTERVAL=0s", "GATE_STATUS=open", "GATE_ASSIGNEE=manager",
	}, env...))
	if (err != nil) != wantErr {
		r.t.Fatalf("order error = %v, want an error: %t\n%s", err, wantErr, out)
	}
	logged, readErr := os.ReadFile(r.log)
	if readErr != nil {
		r.t.Fatal(readErr)
	}
	// A mail's body has several lines, so a call ends where the next begins.
	for call := range strings.SplitSeq("\n"+string(logged), "\ngc ") {
		for _, verb := range []string{"mail send ", "session nudge ", "mail archive "} {
			if strings.HasPrefix(call, verb) && !strings.Contains(call, " --dry-run ") {
				calls = append(calls, "gc "+strings.TrimSpace(call))
			}
		}
	}
	raw, _ := os.ReadFile(outcome)
	return calls, out, string(raw)
}

func (r *gateReminderRun) wantCalls(got []string, want ...string) {
	r.t.Helper()
	if len(got) != len(want) {
		r.t.Fatalf("gc calls = %q, want %q", got, want)
	}
	for i, prefix := range want {
		if !strings.HasPrefix(got[i], prefix) {
			r.t.Fatalf("gc calls = %q, want %q", got, want)
		}
	}
}

const retireGateMail = "gc mail archive --all-recipients --dedup gate:hq-1 --include-read"

// TestRenudgeStaleHumanGatesAsksForTheTurnWhileTheMailStands pins what the
// interval still paces once gc holds the second mail back: the addressee's
// turn. The human mailbox has no session to give one, and a turn gc could not
// request is declared like the one of a fresh mail.
func TestRenudgeStaleHumanGatesAsksForTheTurnWhileTheMailStands(t *testing.T) {
	r := newGateReminderRun(t)
	calls, _, _ := r.pass(false)
	r.wantCalls(calls, "gc mail send manager ")
	if !strings.HasSuffix(calls[0], " --notify --dedup gate:hq-1") {
		t.Fatalf("send = %q, want the gate's dedup key", calls[0])
	}

	calls, _, declared := r.pass(false, "MAIL_STANDS=1")
	r.wantCalls(calls, "gc mail send manager ", "gc session nudge manager Human gate hq-1 is still open after ")
	if !strings.Contains(calls[1], "gc mail read hq-mail-1") || !strings.HasSuffix(calls[1], " --dedupe-key gate:hq-1 --mail hq-mail-1") || declared != "" {
		t.Fatalf("nudge = %q, declared %q; want it to name the mail, for gc too, and nothing declared", calls[1], declared)
	}

	calls, _, _ = r.pass(false, "MAIL_STANDS=1", "GC_STALE_GATE_RENUDGE_INTERVAL=1h")
	r.wantCalls(calls)

	_, _, declared = r.pass(false, "MAIL_STANDS=1", "NUDGE_EXIT=1")
	if !strings.Contains(declared, "gc could not request a turn") {
		t.Fatalf("declared %q, want the lost turn", declared)
	}

	calls, _, _ = r.pass(false, "MAIL_STANDS=1", "GATE_ASSIGNEE=human")
	r.wantCalls(calls, "gc mail send human ")
}

// TestRenudgeStaleHumanGatesReplacesAReadMail pins what a due run does when the
// gate's mail stands but was read: with no turn to ask for, a read mail reminds
// nobody, so an unread one takes its place. A run that leaves neither an unread
// mail nor a turn behind has failed, and the next pass tries again.
func TestRenudgeStaleHumanGatesReplacesAReadMail(t *testing.T) {
	const send, nudge, archive = "gc mail send ", "gc session nudge manager ", "gc mail archive hq-mail-1"
	later := "GC_STALE_GATE_RENUDGE_INTERVAL=1h"
	for _, tc := range []struct {
		name  string
		env   []string
		fails bool
		want  []string
	}{
		{"human read it", []string{"GATE_ASSIGNEE=human", "MAIL_READ=1"}, false, []string{send, archive, send}},
		{"human has not", []string{"GATE_ASSIGNEE=human"}, false, []string{send}},
		{"gc cannot say", []string{"GATE_ASSIGNEE=human", "ARCHIVE_SAYS=store is down"}, true, []string{send}},
		{"a session read it and gets its turn", []string{"MAIL_READ=1"}, false, []string{send, nudge}},
		{"a session read it and gets no turn", []string{"MAIL_READ=1", "NUDGE_EXIT=1"}, false, []string{send, nudge, archive, send}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGateReminderRun(t)
			env := append([]string{"MAIL_STANDS=1"}, tc.env...)
			calls, _, _ := r.pass(tc.fails, env...)
			r.wantCalls(calls, tc.want...)

			calls, _, _ = r.pass(tc.fails, append(env, later)...)
			if tried := len(calls) > 0; tried != tc.fails {
				t.Fatalf("gc calls within the interval = %q, want another try: %t", calls, tc.fails)
			}
		})
	}
}

// TestRenudgeStaleHumanGatesRetiresOnlyAClosedGate pins when the mail about a
// gate is archived: once, when the gate itself says closed. A list that failed
// or came back short, a gate that cannot be read, and a gate in another state
// than open leave the mail alone.
func TestRenudgeStaleHumanGatesRetiresOnlyAClosedGate(t *testing.T) {
	r := newGateReminderRun(t)
	r.pass(false)
	for _, env := range [][]string{
		{"LIST_SHORT=1"},
		{"GATE_STATUS=closed", "LIST_FAILS=1"},
		{"GATE_STATUS=closed", "SHOW_FAILS=1"},
		{"GATE_STATUS=in_progress"},
	} {
		calls, _, _ := r.pass(false, env...)
		if len(calls) != 0 {
			t.Fatalf("%q: gc calls = %q, want none", env, calls)
		}
	}
	calls, out, _ := r.pass(false, "GATE_STATUS=closed")
	r.wantCalls(calls, retireGateMail)
	if !strings.Contains(out, "retired the reminders of 1 gate(s)") {
		t.Fatalf("output does not name the retired gate:\n%s", out)
	}
	calls, _, _ = r.pass(false, "GATE_STATUS=closed")
	r.wantCalls(calls)
}

// TestRenudgeStaleHumanGatesRetriesARetireThatFailed pins that a failed archive
// is loud and tried again, but that a mail provider without dedup keys, which
// holds nothing to find, does not fail the order on every pass.
func TestRenudgeStaleHumanGatesRetriesARetireThatFailed(t *testing.T) {
	r := newGateReminderRun(t)
	r.pass(false)
	calls, out, _ := r.pass(true, "GATE_STATUS=closed", "ARCHIVE_SAYS=store is down")
	r.wantCalls(calls, retireGateMail)
	if !strings.Contains(out, "FAILED to retire the reminder of gate hq-1") || !strings.Contains(out, "store is down") {
		t.Fatalf("output does not name the failure:\n%s", out)
	}
	calls, _, _ = r.pass(false, "GATE_STATUS=closed", "ARCHIVE_SAYS=gc mail archive: mail provider does not support --dedup")
	r.wantCalls(calls, retireGateMail)
	calls, _, _ = r.pass(false, "GATE_STATUS=closed")
	r.wantCalls(calls)
}

// TestRenudgeStaleHumanGatesRetiresAGateThatIsGone pins the bound on a gate
// that can no longer be read, because it was purged or its rig removed: its
// mail is retired when the gate was not seen open for the retention time.
func TestRenudgeStaleHumanGatesRetiresAGateThatIsGone(t *testing.T) {
	r := newGateReminderRun(t)
	r.pass(false)
	note := filepath.Join(r.state, "human-gate-reminders", "hq-1")
	age := func(d time.Duration) {
		t.Helper()
		if err := os.Chtimes(note, time.Now().Add(-d), time.Now().Add(-d)); err != nil {
			t.Fatal(err)
		}
	}
	gone := []string{"GATE_STATUS=closed", "SHOW_FAILS=1"}

	age(23 * time.Hour)
	calls, _, _ := r.pass(false, gone...)
	r.wantCalls(calls)

	// A pass that sees the gate open starts the time again.
	r.pass(false, "GC_STALE_GATE_RENUDGE_INTERVAL=1h")
	calls, _, _ = r.pass(false, append(gone, "GC_STALE_GATE_STATE_RETENTION=1h")...)
	r.wantCalls(calls)

	age(25 * time.Hour)
	calls, _, _ = r.pass(false, gone...)
	r.wantCalls(calls, retireGateMail)
}

// TestRenudgeStaleHumanGatesSaysWhichMailItCouldNotRetire pins that a failed
// look for the gate's mail in other mailboxes is loud but takes nothing from the
// reminder that was delivered, and that a mail provider without dedup keys has
// no such mail to look for.
func TestRenudgeStaleHumanGatesSaysWhichMailItCouldNotRetire(t *testing.T) {
	r := newGateReminderRun(t)
	calls, out, _ := r.pass(true, "LOOK_FAILS=1")
	r.wantCalls(calls, "gc mail send manager ")
	if !strings.Contains(out, "FAILED to retire the mail about gate hq-1 in another mailbox than that of 'manager'") {
		t.Fatalf("output does not name the failure:\n%s", out)
	}
	calls, _, _ = r.pass(false, "LOOK_FAILS=1", "GC_STALE_GATE_RENUDGE_INTERVAL=1h")
	r.wantCalls(calls)
	calls, _, _ = r.pass(false, "ARCHIVE_SAYS=gc mail archive: mail provider does not support --dedup")
	r.wantCalls(calls, "gc mail send manager ")
}

// mailboxGC is a fake gc that keeps the live mail of every mailbox in the file
// $MAILBOX, one "<id> <unread or read> <to> <key> <subject>" a line, and holds a
// second mail under a key back as gc mail send --dedup does, whether or not the
// first was read. GATES is "<id>:<status>" for each gate, and "@<addressee>"
// after that for one given to somebody.
const mailboxGC = `gate() {
    status=${1#*:} assignee=
    case "$status" in *@*) assignee=${status#*@} status=${status%@*} ;; esac
    printf '{"id":"%s","issue_type":"gate","await_type":"human","status":"%s","assignee":"%s","created_at":"2020-01-01T00:00:00Z"}' "${1%:*}" "$status" "$assignee"
}
key= prev=
for arg in "$@"; do
    [ "$prev" != --dedup ] || key=$arg
    prev=$arg
done
case "$*" in
"events "*) for g in $GATES; do printf '{"payload":{"bead":%s}}\n' "$(gate "$g")"; done ;;
"bd gate list "*)
    sep='['
    for g in $GATES; do
        case "${g#*:}" in open | open@*) ;; *) continue ;; esac
        printf '%s%s' "$sep" "$(gate "$g")"; sep=,
    done
    [ "$sep" = , ] || printf '['
    printf ']' ;;
"bd show "*) for g in $GATES; do [ "${g%:*}" != "$3" ] || printf '[%s]' "$(gate "$g")"; done ;;
"mail send "*)
    standing=$(awk -v to="$3" -v key="$key" '$3 == to && $4 == key { print $1; exit }' "$MAILBOX")
    if [ -n "$key" ] && [ -n "$standing" ]; then
        echo "Suppressed duplicate of $standing to $3 (dedup key \"$key\")"
    else
        echo sent >>"$MAILBOX.sent"
        id=hq-mail-$(($(wc -l <"$MAILBOX.sent")))
        echo "$id unread $3 ${key:--} $5" >>"$MAILBOX"
        echo "Sent message $id to $3"
    fi ;;
"mail archive --all-recipients --dedup "*" --dry-run "*)
    case "$*" in *" --include-read "*) states='unread read' ;; *) states=unread ;; esac
    awk -v key="$key" -v states=" $states " 'index(states, " " $2 " ") && $4 == key { print $1 }' "$MAILBOX" | jq -Rsc 'split("\n") | map(select(. != "")) | {count: length, ids: .}' ;;
"mail archive "*)
    awk -v key="$key" -v ids=" $* " 'key != "" ? $4 != key : !index(ids, " " $1 " ")' "$MAILBOX" >"$MAILBOX.left"
    mv -f "$MAILBOX.left" "$MAILBOX" ;;
esac
exit 0
`

// TestHumanGateHasOneLiveMail pins the mail both gate orders leave behind:
// one for each open gate however often they run, at today's default recipient,
// and none once the gate is closed.
func TestHumanGateHasOneLiveMail(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not available: %v", err)
	}
	const (
		remind  = "renudge-stale-human-gates.sh"
		create  = "notify-on-human-gate-creation.sh"
		still   = "Reminder — human gate still open: "
		created = "Human gate awaiting you: "
		// read stands for the addressee, who reads every mail and archives none.
		read = "read"
	)
	type step struct {
		gates  string
		orders []string
		want   []string
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"three passes for one open gate", []step{
			{"hq-1:open", []string{remind, remind, remind}, []string{"human gate:hq-1 " + still + "hq-1"}},
		}},
		{"a closed gate loses its reminder and gets no other", []step{
			{"hq-1:open", []string{remind}, []string{"human gate:hq-1 " + still + "hq-1"}},
			{"hq-1:closed", []string{remind}, nil},
			{"hq-1:closed", []string{remind}, nil},
		}},
		{"two open gates, then one", []step{
			{"hq-1:open hq-2:open", []string{remind, remind}, []string{"human gate:hq-1 " + still + "hq-1", "human gate:hq-2 " + still + "hq-2"}},
			{"hq-1:closed hq-2:open", []string{remind}, []string{"human gate:hq-2 " + still + "hq-2"}},
		}},
		{"the creation notice is the gate's one mail", []step{
			{"hq-1:open", []string{create, remind, remind}, []string{"human gate:hq-1 " + created + "hq-1"}},
			{"hq-1:closed", []string{remind}, nil},
		}},
		{"a read reminder gives way to an unread one", []step{
			{"hq-1:open", []string{remind, read}, []string{"human gate:hq-1 " + still + "hq-1 (read)"}},
			{"hq-1:open", []string{remind}, []string{"human gate:hq-1 " + still + "hq-1"}},
			{"hq-1:open", []string{remind, read, remind}, []string{"human gate:hq-1 " + still + "hq-1"}},
			{"hq-1:closed", []string{remind}, nil},
		}},
		{"a read creation notice gives way to a reminder", []step{
			{"hq-1:open", []string{create, read, remind}, []string{"human gate:hq-1 " + still + "hq-1"}},
		}},
		{"a gate given to another addressee", []step{
			{"hq-1:open@manager", []string{create}, []string{"manager gate:hq-1 " + created + "hq-1"}},
			{"hq-1:open", []string{remind}, []string{"human gate:hq-1 " + still + "hq-1"}},
			{"hq-1:open@clerk", []string{read, remind}, []string{"clerk gate:hq-1 " + still + "hq-1"}},
			{"hq-1:open@clerk", []string{read, remind}, []string{"clerk gate:hq-1 " + still + "hq-1 (read)"}},
			{"hq-1:closed", []string{remind}, nil},
		}},
		{"one of two gates given to another addressee", []step{
			{"hq-1:open@manager hq-2:open@manager", []string{remind}, []string{"manager gate:hq-1 " + still + "hq-1", "manager gate:hq-2 " + still + "hq-2"}},
			{"hq-1:open hq-2:open@manager", []string{remind}, []string{"manager gate:hq-2 " + still + "hq-2", "human gate:hq-1 " + still + "hq-1"}},
		}},
		{"a gate closed before its first reminder", []step{
			{"hq-1:open", []string{create}, []string{"human gate:hq-1 " + created + "hq-1"}},
			{"hq-1:closed", []string{remind}, nil},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binDir, _ := fakeGCBin(t, mailboxGC)
			state := t.TempDir()
			mailbox := filepath.Join(t.TempDir(), "mailbox")
			if err := os.WriteFile(mailbox, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			for i, s := range tc.steps {
				for _, order := range s.orders {
					if order == read {
						live, err := os.ReadFile(mailbox)
						if err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(mailbox, []byte(strings.ReplaceAll(string(live), " unread ", " read ")), 0o644); err != nil {
							t.Fatal(err)
						}
						continue
					}
					if out, err := runPackScript(t, "assets/scripts/"+order, binDir, escalationEnvKeys, []string{
						"GC_CITY=" + state, "GC_PACK_STATE_DIR=" + state, "GC_STALE_GATE_RENUDGE_INTERVAL=0s",
						"GATES=" + s.gates, "MAILBOX=" + mailbox,
					}); err != nil {
						t.Fatalf("step %d: %s: %v\n%s", i+1, order, err, out)
					}
				}
				live, err := os.ReadFile(mailbox)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for line := range strings.Lines(string(live)) {
					// "<id> <unread or read> <to> <key> <subject>"
					_, line, _ = strings.Cut(strings.TrimSpace(line), " ")
					state, line, _ := strings.Cut(line, " ")
					if state == "read" {
						line += " (read)"
					}
					got = append(got, line)
				}
				if !slices.Equal(got, s.want) {
					t.Fatalf("live mail after step %d = %q, want %q", i+1, got, s.want)
				}
			}
		})
	}
}
