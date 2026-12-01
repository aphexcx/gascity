package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/rogpeppe/go-internal/testscript"
	"github.com/spf13/cobra"
)

// The three lines an agent wrote as a here-document in the incident this
// file pins: gc never read them and stored a reply with an empty body.
const mailStdinHeredocBody = "three lines\nof reply\ntext\n"

// mailVerbHangLimit is how long a mail verb may take before a test calls it
// hung. The verbs under test never wait on an idle standard input, so any
// run that reaches it is a hang, not a slow machine.
const mailVerbHangLimit = 5 * time.Second

// setupMailStdinCity builds a file-backed city whose human inbox holds one
// message from a local session aliased alice, and returns the city path and
// that message's ID. The caller acts as "human".
func setupMailStdinCity(t *testing.T) (string, string) {
	t.Helper()
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_MAIL", "")
	t.Setenv("GC_ALIAS", "")
	t.Setenv("GC_SESSION_ID", "")
	t.Setenv("GC_AGENT", "")

	cityPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte("[workspace]\nname = \"test-city\"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(city.toml): %v", err)
	}
	t.Setenv("GC_CITY", cityPath)

	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	if _, err := store.Create(beads.Bead{
		Type:     session.BeadType,
		Labels:   []string{session.LabelSession},
		Metadata: map[string]string{"alias": "alice"},
	}); err != nil {
		t.Fatalf("Create(session alice): %v", err)
	}
	original, err := beadmail.New(store).Send("alice", "human", "Question", "Can you answer?")
	if err != nil {
		t.Fatalf("Send(original): %v", err)
	}
	return cityPath, original.ID
}

// storedMailBeads returns every message bead in the city's store.
func storedMailBeads(t *testing.T, cityPath string) []beads.Bead {
	t.Helper()
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	all, err := store.List(beads.ListQuery{Type: "message", TierMode: beads.TierBoth, AllowScan: true})
	if err != nil {
		t.Fatalf("List messages: %v", err)
	}
	var messages []beads.Bead
	for _, b := range all {
		if b.Type == "message" {
			messages = append(messages, b)
		}
	}
	return messages
}

// mailReplies returns the stored replies to originalID.
func mailReplies(t *testing.T, cityPath, originalID string) []beads.Bead {
	t.Helper()
	var replies []beads.Bead
	for _, b := range storedMailBeads(t, cityPath) {
		for _, l := range b.Labels {
			if l == "reply-to:"+originalID {
				replies = append(replies, b)
			}
		}
	}
	return replies
}

// mailSentByHuman returns the stored messages the test (acting as "human")
// sent; the fixture's original message is from alice.
func mailSentByHuman(t *testing.T, cityPath string) []beads.Bead {
	t.Helper()
	var sent []beads.Bead
	for _, b := range storedMailBeads(t, cityPath) {
		if b.From == "human" {
			sent = append(sent, b)
		}
	}
	return sent
}

// heredocPipeStdin is the stdin bash (5.1+) and dash give a short
// here-document: a pipe already holding the whole text, write end closed.
func heredocPipeStdin(t *testing.T, text string) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if _, err := io.WriteString(w, text); err != nil {
		t.Fatalf("writing here-document: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("closing here-document writer: %v", err)
	}
	return r
}

// heredocFileStdin is the stdin zsh and older bash give a here-document: a
// regular temporary file holding the text.
func heredocFileStdin(t *testing.T, text string) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "heredoc")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("writing here-document file: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("opening here-document file: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// openEmptyPipeStdin is the stdin an agent harness gives every command: a
// pipe that stays open and never carries a byte.
func openEmptyPipeStdin(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = w.Close()
		_ = r.Close()
	})
	return r
}

// devNullStdin is the stdin of a command run with no input at all.
func devNullStdin(t *testing.T) *os.File {
	t.Helper()
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("opening %s: %v", os.DevNull, err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

type mailVerbRun struct {
	err    error
	stdout string
	stderr string
}

// runMailVerb executes a mail verb's cobra command with stdin as its standard
// input and fails the test if the verb does not return within
// mailVerbHangLimit.
func runMailVerb(t *testing.T, newCmd func(stdout, stderr io.Writer) *cobra.Command, stdin *os.File, args ...string) mailVerbRun {
	t.Helper()
	prev := mailStdin
	mailStdin = func() *os.File { return stdin }
	t.Cleanup(func() { mailStdin = prev })

	var stdout, stderr bytes.Buffer
	cmd := newCmd(&stdout, &stderr)
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	select {
	case err := <-done:
		return mailVerbRun{err: err, stdout: stdout.String(), stderr: stderr.String()}
	case <-time.After(mailVerbHangLimit):
		t.Fatalf("gc mail %v did not return within %s: it is waiting on standard input", args, mailVerbHangLimit)
		return mailVerbRun{}
	}
}

func assertMailVerbRefused(t *testing.T, run mailVerbRun, wantInStderr ...string) {
	t.Helper()
	if run.err == nil {
		t.Fatalf("verb succeeded, want a refusal; stdout=%q stderr=%q", run.stdout, run.stderr)
	}
	if lines := strings.Count(strings.TrimRight(run.stderr, "\n"), "\n") + 1; lines != 1 {
		t.Errorf("stderr has %d lines, want one: %q", lines, run.stderr)
	}
	for _, want := range wantInStderr {
		if !strings.Contains(run.stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", run.stderr, want)
		}
	}
}

func assertMailVerbOK(t *testing.T, run mailVerbRun) {
	t.Helper()
	if run.err != nil {
		t.Fatalf("verb failed: %v; stdout=%q stderr=%q", run.err, run.stdout, run.stderr)
	}
}

// TestMailStdinScript runs the incident's exact here-document lines through
// sh against real gc processes (testdata/mail-stdin.txtar).
func TestMailStdinScript(t *testing.T) {
	testscript.Run(t, newTestscriptParams(t, filepath.Join("testdata", "mail-stdin.txtar")))
}

// --- gc mail reply ---

func TestMailReplyRefusesHeredocBodyItDoesNotRead(t *testing.T) {
	for name, stdin := range map[string]func(*testing.T, string) *os.File{
		"pipe": heredocPipeStdin,
		"file": heredocFileStdin,
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, originalID := setupMailStdinCity(t)

			// gc mail reply <id> 2>&1 <<'EOF' ... EOF
			run := runMailVerb(t, newMailReplyCmd, stdin(t, mailStdinHeredocBody), originalID)

			assertMailVerbRefused(t, run, "standard input", "-m -", "nothing sent")
			if replies := mailReplies(t, cityPath, originalID); len(replies) != 0 {
				t.Fatalf("stored %d replies, want none: %#v", len(replies), replies)
			}
		})
	}
}

func TestMailReplyRefusesEmptyBody(t *testing.T) {
	for name, args := range map[string][]string{
		"no body":             {},
		"-m empty":            {"-m", ""},
		"-m blank":            {"-m", "  \n\t"},
		"subject, no body":    {"-s", "Re: Question"},
		"blank body words":    {" ", ""},
		"-m empty with words": {"-m", "", "   "},
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, originalID := setupMailStdinCity(t)

			run := runMailVerb(t, newMailReplyCmd, devNullStdin(t), append([]string{originalID}, args...)...)

			assertMailVerbRefused(t, run, "gc mail reply: the reply has no body", "nothing sent", `-m "`)
			if replies := mailReplies(t, cityPath, originalID); len(replies) != 0 {
				t.Fatalf("stored %d replies, want none: %#v", len(replies), replies)
			}
		})
	}
}

func TestMailReplyEmptyBodyRefusalIsJSONWithJSONFlag(t *testing.T) {
	cityPath, originalID := setupMailStdinCity(t)

	run := runMailVerb(t, newMailReplyCmd, devNullStdin(t), originalID, "--json")

	if run.err == nil {
		t.Fatalf("verb succeeded, want a refusal; stdout=%q", run.stdout)
	}
	var out cliJSONErrorOutput
	if err := json.Unmarshal([]byte(run.stdout), &out); err != nil {
		t.Fatalf("stdout is not a JSON error: %v; stdout=%q stderr=%q", err, run.stdout, run.stderr)
	}
	if out.OK || out.Error.Code != "invalid_arguments" || !strings.Contains(out.Error.Message, "the reply has no body") {
		t.Fatalf("JSON error = %+v, want invalid_arguments naming the missing body", out)
	}
	if replies := mailReplies(t, cityPath, originalID); len(replies) != 0 {
		t.Fatalf("stored %d replies, want none", len(replies))
	}
}

func TestMailReplyCarriesBodyFromFlagOrWords(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"-m":         {args: []string{"-m", "the answer"}, want: "the answer"},
		"body words": {args: []string{"the", "answer"}, want: "the answer"},
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, originalID := setupMailStdinCity(t)

			// The harness's idle open pipe must neither block the verb nor change the body.
			run := runMailVerb(t, newMailReplyCmd, openEmptyPipeStdin(t), append([]string{originalID}, tc.args...)...)

			assertMailVerbOK(t, run)
			replies := mailReplies(t, cityPath, originalID)
			if len(replies) != 1 || replies[0].Description != tc.want {
				t.Fatalf("replies = %#v, want one with body %q", replies, tc.want)
			}
		})
	}
}

func TestMailReplyReadsBodyFromStdinWithDashM(t *testing.T) {
	for name, stdin := range map[string]func(*testing.T, string) *os.File{
		"pipe": heredocPipeStdin,
		"file": heredocFileStdin,
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, originalID := setupMailStdinCity(t)

			// gc mail reply <id> -m - <<'EOF' ... EOF
			run := runMailVerb(t, newMailReplyCmd, stdin(t, mailStdinHeredocBody), originalID, "-m", "-")

			assertMailVerbOK(t, run)
			replies := mailReplies(t, cityPath, originalID)
			if want := strings.TrimRight(mailStdinHeredocBody, "\n"); len(replies) != 1 || replies[0].Description != want {
				t.Fatalf("replies = %#v, want one with body %q", replies, want)
			}
		})
	}
}

func TestMailReplyDashMRefusesWhenStdinHoldsNoBody(t *testing.T) {
	for name, stdin := range map[string]func(*testing.T) *os.File{
		"no input":      devNullStdin,
		"closed empty":  func(t *testing.T) *os.File { return heredocPipeStdin(t, "") },
		"blank heredoc": func(t *testing.T) *os.File { return heredocPipeStdin(t, "\n  \n") },
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, originalID := setupMailStdinCity(t)

			run := runMailVerb(t, newMailReplyCmd, stdin(t), originalID, "-m", "-")

			assertMailVerbRefused(t, run, "-m -", "no body", "nothing sent")
			if replies := mailReplies(t, cityPath, originalID); len(replies) != 0 {
				t.Fatalf("stored %d replies, want none", len(replies))
			}
		})
	}
}

func TestMailReplyDashMDoesNotWaitOnIdleOpenPipe(t *testing.T) {
	prevWait := mailStdinBodyIdleWait
	mailStdinBodyIdleWait = 50 * time.Millisecond
	t.Cleanup(func() { mailStdinBodyIdleWait = prevWait })
	cityPath, originalID := setupMailStdinCity(t)

	run := runMailVerb(t, newMailReplyCmd, openEmptyPipeStdin(t), originalID, "-m", "-")

	assertMailVerbRefused(t, run, "-m -", "standard input", "nothing sent")
	if replies := mailReplies(t, cityPath, originalID); len(replies) != 0 {
		t.Fatalf("stored %d replies, want none", len(replies))
	}
}

// --- gc mail send ---

func TestMailSendRefusesHeredocBodyItDoesNotRead(t *testing.T) {
	for name, args := range map[string][]string{
		// gc mail send <to> --subject "Re: ..." <<'EOF' ... EOF
		"recipient and subject": {"human", "--subject", "Re: Question"},
		// The incident's first try: a mail ID where the recipient goes.
		"mail id as recipient": {"gc-1", "--subject", "Re: Question"},
		"--to and subject":     {"--to", "human", "-s", "Re: Question"},
		"--all and subject":    {"--all", "-s", "Status"},
	} {
		for shape, stdin := range map[string]func(*testing.T, string) *os.File{
			"pipe": heredocPipeStdin,
			"file": heredocFileStdin,
		} {
			t.Run(name+"/"+shape, func(t *testing.T) {
				cityPath, _ := setupMailStdinCity(t)
				before := len(storedMailBeads(t, cityPath))

				run := runMailVerb(t, newMailSendCmd, stdin(t, mailStdinHeredocBody), args...)

				// The refusal also names the explicit no-body form, so a
				// subject-only send with stray bytes on stdin has a way out.
				assertMailVerbRefused(t, run, "gc mail send:", "standard input", "-m -", "nothing sent", `-m ""`)
				if after := len(storedMailBeads(t, cityPath)); after != before {
					t.Fatalf("message beads went from %d to %d, want nothing stored", before, after)
				}
			})
		}
	}
}

func TestMailSendKeepsSubjectOnlyForm(t *testing.T) {
	for name, stdin := range map[string]func(*testing.T) *os.File{
		"no input":       devNullStdin,
		"idle open pipe": openEmptyPipeStdin,
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, _ := setupMailStdinCity(t)

			run := runMailVerb(t, newMailSendCmd, stdin(t), "alice", "-s", "Build is green")

			assertMailVerbOK(t, run)
			sent := mailSentByHuman(t, cityPath)
			if len(sent) != 1 || sent[0].Title != "Build is green" || sent[0].Description != "" {
				t.Fatalf("sent = %#v, want one subject-only message", sent)
			}
		})
	}
}

func TestMailSendCarriesBodyGivenOnCommandLine(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"-m":                       {args: []string{"alice", "-s", "Status", "-m", "tests pass"}, want: "tests pass"},
		"body word":                {args: []string{"alice", "tests pass"}, want: "tests pass"},
		"-m empty is subject only": {args: []string{"alice", "-s", "Status", "-m", ""}, want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, _ := setupMailStdinCity(t)

			// A body on the command line is the body even when stdin holds bytes.
			run := runMailVerb(t, newMailSendCmd, heredocPipeStdin(t, "unrelated input\n"), tc.args...)

			assertMailVerbOK(t, run)
			sent := mailSentByHuman(t, cityPath)
			if len(sent) != 1 || sent[0].Description != tc.want {
				t.Fatalf("sent = %#v, want one message with body %q", sent, tc.want)
			}
		})
	}
}

func TestMailSendReadsBodyFromStdinWithDashM(t *testing.T) {
	for name, stdin := range map[string]func(*testing.T, string) *os.File{
		"pipe": heredocPipeStdin,
		"file": heredocFileStdin,
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, _ := setupMailStdinCity(t)

			// gc mail send alice -s Status -m - <<'EOF' ... EOF
			run := runMailVerb(t, newMailSendCmd, stdin(t, mailStdinHeredocBody), "alice", "-s", "Status", "-m", "-")

			assertMailVerbOK(t, run)
			sent := mailSentByHuman(t, cityPath)
			if want := strings.TrimRight(mailStdinHeredocBody, "\n"); len(sent) != 1 || sent[0].Description != want {
				t.Fatalf("sent = %#v, want one message with body %q", sent, want)
			}
		})
	}
}

func TestMailSendDashMRefusesWhenStdinHoldsNoBody(t *testing.T) {
	prevWait := mailStdinBodyIdleWait
	mailStdinBodyIdleWait = 50 * time.Millisecond
	t.Cleanup(func() { mailStdinBodyIdleWait = prevWait })
	for name, stdin := range map[string]func(*testing.T) *os.File{
		"no input":       devNullStdin,
		"idle open pipe": openEmptyPipeStdin,
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, _ := setupMailStdinCity(t)
			before := len(storedMailBeads(t, cityPath))

			run := runMailVerb(t, newMailSendCmd, stdin(t), "alice", "-s", "Status", "-m", "-")

			assertMailVerbRefused(t, run, "gc mail send:", "-m -", "nothing sent")
			if after := len(storedMailBeads(t, cityPath)); after != before {
				t.Fatalf("message beads went from %d to %d, want nothing stored", before, after)
			}
		})
	}
}

// --- standard input inspection ---

func TestMailVerbsReportMissingAddressBeforeStdin(t *testing.T) {
	for name, tc := range map[string]struct {
		newCmd func(stdout, stderr io.Writer) *cobra.Command
		args   []string
		want   string
	}{
		"reply without id":            {newCmd: newMailReplyCmd, args: nil, want: "gc mail reply: missing message ID"},
		"reply -m - without id":       {newCmd: newMailReplyCmd, args: []string{"-m", "-"}, want: "gc mail reply: missing message ID"},
		"send without recipient":      {newCmd: newMailSendCmd, args: []string{"-s", "Status"}, want: "gc mail send: missing recipient"},
		"send -m - without recipient": {newCmd: newMailSendCmd, args: []string{"-s", "Status", "-m", "-"}, want: "gc mail send: missing recipient"},
	} {
		t.Run(name, func(t *testing.T) {
			setupMailStdinCity(t)
			stdin := heredocPipeStdin(t, mailStdinHeredocBody)

			run := runMailVerb(t, tc.newCmd, stdin, tc.args...)

			// The send path loads city config before its recipient check, so
			// this fixture's missing-import warning can precede the error line.
			if run.err == nil || !strings.Contains(run.stderr, tc.want) {
				t.Fatalf("err = %v, stderr = %q; want a failure reporting %q", run.err, run.stderr, tc.want)
			}
			if strings.Contains(run.stderr, "standard input") {
				t.Errorf("stderr = %q, want the missing address reported, not standard input", run.stderr)
			}
			if holds, err := mailStdinHoldsBytes(stdin); err != nil || !holds {
				t.Errorf("stdin was read (holds=%v, err=%v); a verb missing its address must leave it alone", holds, err)
			}
		})
	}
}

func TestMailSendStdinRefusalIsJSONWithJSONFlag(t *testing.T) {
	cityPath, _ := setupMailStdinCity(t)
	before := len(storedMailBeads(t, cityPath))

	run := runMailVerb(t, newMailSendCmd, heredocPipeStdin(t, mailStdinHeredocBody), "alice", "-s", "Status", "--json")

	if run.err == nil {
		t.Fatalf("verb succeeded, want a refusal; stdout=%q", run.stdout)
	}
	var out cliJSONErrorOutput
	if err := json.Unmarshal([]byte(run.stdout), &out); err != nil {
		t.Fatalf("stdout is not a JSON error: %v; stdout=%q stderr=%q", err, run.stdout, run.stderr)
	}
	if out.OK || out.Error.Code != "invalid_arguments" || !strings.Contains(out.Error.Message, "-m -") {
		t.Fatalf("JSON error = %+v, want invalid_arguments naming -m -", out)
	}
	if after := len(storedMailBeads(t, cityPath)); after != before {
		t.Fatalf("message beads went from %d to %d, want nothing stored", before, after)
	}
}

func TestReadMailStdinBodyRefusesOverLimit(t *testing.T) {
	_, err := readMailStdinBody(strings.NewReader("12345678901"), time.Second, 10)
	if !errors.Is(err, errMailStdinTooLarge) {
		t.Fatalf("readMailStdinBody(11 bytes, limit 10) error = %v, want errMailStdinTooLarge", err)
	}
	body, err := readMailStdinBody(strings.NewReader("1234567890"), time.Second, 10)
	if err != nil || string(body) != "1234567890" {
		t.Fatalf("readMailStdinBody(10 bytes, limit 10) = %q, %v; want the whole body", body, err)
	}
}

func TestReadMailStdinBodyRefusesStallMidStream(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = w.Close()
		_ = r.Close()
	})
	// A writer that sends part of a body and then stalls without closing.
	if _, err := io.WriteString(w, "first line\n"); err != nil {
		t.Fatalf("writing partial body: %v", err)
	}

	_, err = readMailStdinBody(r, 50*time.Millisecond, mailStdinBodyMaxBytes)

	if !errors.Is(err, errMailStdinIdle) {
		t.Fatalf("readMailStdinBody(stalled writer) error = %v, want errMailStdinIdle", err)
	}
}

func TestMailStdinPendingBytes(t *testing.T) {
	for name, tc := range map[string]struct {
		stdin func(*testing.T) *os.File
		want  bool
	}{
		"heredoc pipe":   {stdin: func(t *testing.T) *os.File { return heredocPipeStdin(t, "x\n") }, want: true},
		"heredoc file":   {stdin: func(t *testing.T) *os.File { return heredocFileStdin(t, "x\n") }, want: true},
		"idle open pipe": {stdin: openEmptyPipeStdin, want: false},
		"closed pipe":    {stdin: func(t *testing.T) *os.File { return heredocPipeStdin(t, "") }, want: false},
		"empty file":     {stdin: func(t *testing.T) *os.File { return heredocFileStdin(t, "") }, want: false},
		"dev null":       {stdin: devNullStdin, want: false},
		"no stdin":       {stdin: func(*testing.T) *os.File { return nil }, want: false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := mailStdinHoldsBytes(tc.stdin(t))
			if err != nil {
				t.Fatalf("mailStdinHoldsBytes: %v", err)
			}
			if got != tc.want {
				t.Fatalf("mailStdinHoldsBytes = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMailBodyVerbsDocumentStdinForm(t *testing.T) {
	for name, newCmd := range map[string]func(stdout, stderr io.Writer) *cobra.Command{
		"send":  newMailSendCmd,
		"reply": newMailReplyCmd,
	} {
		t.Run(name, func(t *testing.T) {
			cmd := newCmd(io.Discard, io.Discard)
			help := cmd.Long + "\n" + cmd.Example
			if !strings.Contains(help, "-m - <<'EOF'") {
				t.Errorf("gc mail %s help does not show the here-document form -m - <<'EOF':\n%s", name, help)
			}
			if usage := cmd.Flags().Lookup("message").Usage; !strings.Contains(usage, `"-"`) {
				t.Errorf("gc mail %s -m usage = %q, want it to say \"-\" reads standard input", name, usage)
			}
		})
	}
}
