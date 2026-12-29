package session

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/sessionlog"
)

// keptSession is a configured named session at rest, whose conversation lies in a
// real file, on a runtime that lets each start die or live.
type keptSession struct {
	*runtime.Fake
	mgr       *Manager
	store     *beads.MemStore
	info      Info
	key       string
	resume    string
	dies      func(command string) bool
	afterDead func() // what the program did before it died
	commands  []string
}

func (s *keptSession) Start(ctx context.Context, name string, cfg runtime.Config) error {
	s.commands = append(s.commands, cfg.Command)
	if s.dies(cfg.Command) {
		if s.afterDead != nil {
			s.afterDead()
		}
		return fmt.Errorf("%w: session %q", runtime.ErrSessionDiedDuringStartup, name)
	}
	return s.Fake.Start(ctx, name, cfg)
}

func newKeptSession(t *testing.T, named bool) *keptSession {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	observed, workDir := t.TempDir(), t.TempDir()
	s := &keptSession{Fake: runtime.NewFake(), store: beads.NewMemStore(), dies: func(string) bool { return false }}
	s.mgr = NewManagerWithOptions(s.store, s, WithStaleKeyDetectionWaiter(immediateStaleKeyDetectionWaiter), WithTranscriptSearchPaths([]string{observed}))
	extra := map[string]string{"session_origin": "manual"}
	if named {
		extra = map[string]string{"session_origin": "named", "configured_named_session": "true", "configured_named_identity": "seat"}
	}
	info, err := s.mgr.CreateSession(context.Background(), CreateOptions{
		Template: "seat", Command: "claude", WorkDir: workDir, Provider: "claude",
		Resume: ProviderResume{ResumeFlag: "--resume", SessionIDFlag: "--session-id"}, ExtraMeta: extra,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.info = info
	s.key = s.metadata(t)["session_key"]
	s.resume = "claude --resume " + s.key
	file := filepath.Join(observed, sessionlog.ProjectSlug(workDir), s.key+".jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetMetadata(info.ID, "started_config_hash", "hash-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.mgr.Suspend(info.ID); err != nil {
		t.Fatal(err)
	}
	s.commands = nil
	return s
}

func (s *keptSession) metadata(t *testing.T) map[string]string {
	t.Helper()
	row, err := s.store.Get(s.info.ID)
	if err != nil {
		t.Fatal(err)
	}
	return row.Metadata
}

// send is how a message starts a session that is down, without the controller.
func (s *keptSession) send() error {
	_, err := s.mgr.Send(context.Background(), s.info.ID, "hello", s.resume, runtime.Config{WorkDir: s.info.WorkDir})
	return err
}

func (s *keptSession) want(t *testing.T, step string, starts int, key, failed string) {
	t.Helper()
	row := s.metadata(t)
	if len(s.commands) != starts || row["session_key"] != key || row["failed_resumes"] != failed {
		t.Fatalf("%s: starts = %q, session_key = %q, failed_resumes = %q, want %d starts, %q and %q", step, s.commands, row["session_key"], row["failed_resumes"], starts, key, failed)
	}
}

// A person or a message that starts the session meets the same rule as the
// controller, and its count is one with the controller's.
func TestStartByAMessageKeepsTheConversationForTwoDeaths(t *testing.T) {
	s := newKeptSession(t, true)
	old := s.dies
	s.dies = func(command string) bool { return strings.Contains(command, s.key) }
	for n := 1; n < MaxFailedResumes; n++ {
		err := s.send()
		if !errors.Is(err, ErrConversationKept) || !errors.Is(err, runtime.ErrSessionDiedDuringStartup) {
			t.Fatalf("death %d: %v, want a start that died and a kept conversation", n, err)
		}
		s.want(t, fmt.Sprintf("death %d", n), n, s.key, fmt.Sprintf("%s:%d", s.key, n))
	}

	s.dies = old
	controlled := true
	s.mgr.controllerRunning = func() bool { return controlled }
	if err := s.mgr.Start(context.Background(), s.info.ID, s.resume, runtime.Config{WorkDir: s.info.WorkDir}); err != nil {
		t.Fatal(err)
	}
	s.want(t, "a start that lives, beside a controller that watches the session", 3, s.key, s.key+":2")
	controlled = false
	if err := s.mgr.Suspend(s.info.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.send(); err != nil {
		t.Fatal(err)
	}
	s.want(t, "a start that lives", 4, s.key, "")
	if err := s.mgr.Suspend(s.info.ID); err != nil {
		t.Fatal(err)
	}

	s.dies = func(command string) bool { return strings.Contains(command, s.key) }
	for range MaxFailedResumes - 1 {
		if err := s.send(); !errors.Is(err, ErrConversationKept) {
			t.Fatal(err)
		}
	}
	if err := s.send(); err != nil {
		t.Fatalf("the third death in a row: %v, want a new conversation in the same start", err)
	}
	s.want(t, "the third death in a row", 8, "", "")
	if got := s.metadata(t)["given_up_conversations"]; !strings.Contains(got, fmt.Sprintf("session_key=%q started_config_hash=%q", s.key, "hash-1")) {
		t.Errorf("given_up_conversations = %q, want the old key and hash", got)
	}
}

// Without a count nothing bounds how often a bad conversation is tried, so other
// sessions start afresh at the first death, as before.
func TestStartByAMessageOfAnUnnamedSessionStartsAfresh(t *testing.T) {
	s := newKeptSession(t, false)
	s.dies = func(command string) bool { return strings.Contains(command, s.key) }
	var said strings.Builder
	before := log.Writer()
	log.SetOutput(&said)
	err := s.send()
	log.SetOutput(before)
	if err != nil {
		t.Fatal(err)
	}
	s.want(t, "the first death", 2, "", "")
	if want := "only a configured named session tries it again (failed starts in a row: 1, old=" + s.key + ")"; !strings.Contains(said.String(), want) {
		t.Errorf("gc did not say %q: %s", want, said.String())
	}
}

// The new program can have stored a key of its own before it died. That key goes
// with it. A reset that somebody asked for meanwhile, or a newer start, stands.
func TestConversationComesBackWhenANewOneDiesToo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write map[string]string
		back  bool
	}{
		{name: "nothing was stored", back: true},
		{name: "the new program stored its key", write: map[string]string{"session_key": "key-of-the-dead"}, back: true},
		{name: "a reset was asked for", write: map[string]string{"restart_requested": "true"}},
		{name: "a reset was done", write: map[string]string{"session_key": "key-of-the-reset", ResetCommittedAtKey: "2026-01-01T00:00:00Z"}},
		{name: "a newer start owns the row", write: map[string]string{"instance_token": "another", "session_key": "key-of-the-newer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newKeptSession(t, true)
			if err := s.store.SetMetadataBatch(s.info.ID, map[string]string{"failed_resumes": s.key + ":2", "given_up_conversations": "an earlier line"}); err != nil {
				t.Fatal(err)
			}
			s.dies = func(string) bool { return true }
			s.afterDead = func() {
				if len(s.commands) == 2 && len(tc.write) > 0 {
					if err := s.store.SetMetadataBatch(s.info.ID, tc.write); err != nil {
						t.Error(err)
					}
				}
			}
			var said strings.Builder
			before := log.Writer()
			log.SetOutput(&said)
			err := s.send()
			log.SetOutput(before)
			want := "kept the conversation of " + s.info.SessionName + ": a new conversation died as well"
			if !tc.back {
				want = "came in between (failed starts in a row: 3, old=" + s.key + ")"
			}
			if strings.Count(said.String(), want) != 1 {
				t.Errorf("gc did not say once %q: %s", want, said.String())
			}
			if !errors.Is(err, runtime.ErrSessionDiedDuringStartup) || errors.Is(err, ErrConversationKept) != tc.back {
				t.Errorf("the start ended with %v, want a death and a kept conversation: %v", err, tc.back)
			}
			if len(s.commands) != 2 || strings.Contains(s.commands[1], s.key) {
				t.Errorf("starts = %q, want one in each conversation", s.commands)
			}
			row := s.metadata(t)
			if tc.back {
				if row["session_key"] != s.key || row["started_config_hash"] != "hash-1" || row["continuation_reset_pending"] != "" || row["failed_resumes"] != "" || row["given_up_conversations"] != "an earlier line" {
					t.Errorf("the row is %v, want it as before the start, with no count", row)
				}
				return
			}
			if row["session_key"] != tc.write["session_key"] || !strings.Contains(row["given_up_conversations"], s.key) {
				t.Errorf("session_key = %q, given_up_conversations = %q, want what the other wrote and the old key on the record", row["session_key"], row["given_up_conversations"])
			}
		})
	}
}

// orphanedSession is a kept session with an old process that nobody can end. The
// second look finds it, the one before a new conversation.
type orphanedSession struct {
	*keptSession
	looks int
}

func (s *orphanedSession) FindRuntimesBySessionID(id string) ([]runtime.LiveRuntime, error) {
	if s.looks++; s.looks < 2 {
		return nil, nil
	}
	return []runtime.LiveRuntime{{SessionID: id, PID: 99999999, ProviderName: "old"}}, nil
}

func (s *orphanedSession) TerminateRuntime(runtime.LiveRuntime) error {
	return errors.New("operation not permitted")
}

// The third death in a row whose new conversation cannot be tried leaves the old
// one as it was, with the count it had.
func TestConversationComesBackWhenNoNewOneCanBeTried(t *testing.T) {
	s := newKeptSession(t, true)
	if err := s.store.SetMetadata(s.info.ID, "failed_resumes", s.key+":2"); err != nil {
		t.Fatal(err)
	}
	s.dies = func(string) bool { return true }
	s.mgr.sp = &orphanedSession{keptSession: s}
	err := s.send()
	if !errors.Is(err, ErrConversationKept) || errors.Is(err, ErrNewConversationDied) || !errors.Is(err, runtime.ErrSessionDiedDuringStartup) || !strings.Contains(err.Error(), "operation not permitted") {
		t.Errorf("the start ended with %v, want a death, a kept conversation and the cleanup's error", err)
	}
	s.want(t, "no new conversation", 1, s.key, s.key+":2")
	if row := s.metadata(t); row["given_up_conversations"] != "" || row["started_config_hash"] != "hash-1" {
		t.Errorf("the row is %v, want it as before the start", row)
	}
}

// A new conversation that lives when the start's time is up stays, and gc says
// what it dropped for it.
func TestNewConversationStaysWhenTheStartRunsOutOfTime(t *testing.T) {
	s := newKeptSession(t, true)
	if err := s.store.SetMetadata(s.info.ID, "failed_resumes", s.key+":2"); err != nil {
		t.Fatal(err)
	}
	s.dies = func(command string) bool { return strings.Contains(command, s.key) }
	s.mgr.staleKeyDetectionWaiter = func(context.Context, string) error { return context.DeadlineExceeded }
	var said strings.Builder
	before := log.Writer()
	log.SetOutput(&said)
	err := s.send()
	log.SetOutput(before)
	if !errors.Is(err, context.DeadlineExceeded) || !s.IsRunning(s.info.SessionName) {
		t.Errorf("err = %v, running %v, want the time-out and the new program", err, s.IsRunning(s.info.SessionName))
	}
	s.want(t, "a new conversation that nobody looked at again", 2, "", "")
	if want := "dropped the conversation of " + s.info.SessionName + ": every start died on it"; strings.Count(said.String(), want) != 1 {
		t.Errorf("gc did not say once %q: %s", want, said.String())
	}
}

// A store that fails leaves the conversation where it is.
func TestConversationStaysWhenItCannotBeGivenUp(t *testing.T) {
	s := newKeptSession(t, true)
	if err := s.store.SetMetadata(s.info.ID, "failed_resumes", s.key+":2"); err != nil {
		t.Fatal(err)
	}
	s.mgr.store = updateFailStore{Store: s.store, err: errors.New("the store is away")}
	s.dies = func(string) bool { return true }
	if err := s.send(); err == nil || !strings.Contains(err.Error(), "giving up the conversation") {
		t.Errorf("err = %v, want the failed write", err)
	}
	s.want(t, "a failed write", 1, s.key, s.key+":2")
}
