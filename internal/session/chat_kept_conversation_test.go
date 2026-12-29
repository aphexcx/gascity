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
	launch    string // the session's launch command, "" when the caller has not resolved it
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
	s.launch = "claude"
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
	_, err := s.mgr.Send(context.Background(), s.info.ID, "hello", s.resume, runtime.Config{Command: s.launch, WorkDir: s.info.WorkDir})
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
	s.want(t, "a start that lives, beside a controller", 3, s.key, "")
	controlled = false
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
	s.want(t, "the third death in a row", 7, "", "")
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

// lateHookStore lets the hook of a program that has died write its key right
// before the swap that puts the old one back.
type lateHookStore struct {
	*beads.MemStore
	late  func()
	later func() // right after the swap
}

func (s *lateHookStore) CompareAndSetMetadataKey(id, key, expected, next string) (bool, error) {
	if late := s.late; late != nil {
		s.late = nil
		late()
	}
	swapped, err := s.MemStore.CompareAndSetMetadataKey(id, key, expected, next)
	if later := s.later; later != nil && swapped {
		s.later = nil
		later()
	}
	return swapped, err
}

// The key goes back in one swap. What another writer stores after it stands, and
// the rest of the row is put back beside it.
func TestKeyThatComesAfterTheOldOneIsBackStands(t *testing.T) {
	s := newKeptSession(t, true)
	if err := s.store.SetMetadata(s.info.ID, "failed_resumes", s.key+":2"); err != nil {
		t.Fatal(err)
	}
	s.mgr.store = &lateHookStore{MemStore: s.store, later: func() {
		if err := s.store.SetMetadata(s.info.ID, "session_key", "key-of-the-newer"); err != nil {
			t.Error(err)
		}
	}}
	s.dies = func(string) bool { return true }
	if err := s.send(); !errors.Is(err, ErrConversationKept) {
		t.Fatalf("the start ended with %v, want a kept conversation", err)
	}
	if row := s.metadata(t); row["session_key"] != "key-of-the-newer" || row["started_config_hash"] != "hash-1" {
		t.Errorf("session_key = %q, started_config_hash = %q, want the newer key and the rest as before", row["session_key"], row["started_config_hash"])
	}
}

// The new program can have stored a key of its own before it died. That key goes
// with it. A reset that somebody asked for meanwhile, or a newer start, stands.
// The program's hook writes past the cache that a controller reads through.
func TestConversationComesBackWhenANewOneDiesToo(t *testing.T) {
	for _, tc := range []writeBeforeRestore{
		{name: "nothing was stored", back: true},
		{name: "the new program stored its key", write: map[string]string{"session_key": "key-of-the-dead"}, back: true},
		{name: "the new program stored its key at the last moment", write: map[string]string{"session_key": "key-of-the-dead"}, late: true, back: true},
		{name: "a reset was asked for", write: map[string]string{"restart_requested": "true"}},
		{name: "a reset was done", write: map[string]string{"session_key": "key-of-the-reset", ResetCommittedAtKey: "2026-01-01T00:00:00Z"}},
		{name: "a newer start owns the row", write: map[string]string{"instance_token": "another", "session_key": "key-of-the-newer"}},
		{name: "a start by hand runs by then", write: map[string]string{"session_key": "key-of-the-newer"}, late: true, runs: true},
	} {
		for _, cached := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cached=%v", tc.name, cached), func(t *testing.T) { tc.run(t, cached) })
		}
	}
}

// writeBeforeRestore is what somebody writes to the row between the death of the
// new conversation and the return of the old one.
type writeBeforeRestore struct {
	name  string
	write map[string]string
	late  bool // it comes at the last moment, right before the swap
	runs  bool // a program of the session is alive by then
	back  bool // the old conversation comes back all the same
}

func (tc writeBeforeRestore) run(t *testing.T, cached bool) {
	s := newKeptSession(t, true)
	if err := s.store.SetMetadataBatch(s.info.ID, map[string]string{"failed_resumes": s.key + ":2", "given_up_conversations": "an earlier line"}); err != nil {
		t.Fatal(err)
	}
	backing := &lateHookStore{MemStore: s.store}
	s.mgr.store = backing
	if cached {
		cache := beads.NewCachingStore(backing, nil)
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatal(err)
		}
		s.mgr.store = cache
	}
	s.dies = func(string) bool { return true }
	s.afterDead = func() {
		write := func() {
			if err := s.store.SetMetadataBatch(s.info.ID, tc.write); err != nil {
				t.Error(err)
			}
			if tc.runs {
				if err := s.Fake.Start(context.Background(), s.info.SessionName, runtime.Config{}); err != nil {
					t.Error(err)
				}
			}
		}
		switch {
		case len(s.commands) != 2 || len(tc.write) == 0:
		case tc.late:
			backing.late = write
		default:
			write()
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

// A new conversation that could not even be launched says nothing about the cause
// either: the old one keeps its count, and gc does not speak of a second death.
func TestNewConversationThatIsNotLaunchedLeavesTheCount(t *testing.T) {
	for name, before := range map[string]error{
		"a full disk":          runtime.NotLaunched(errors.New("creating session: no space left on device")),
		"refused in pre_start": runtime.PreStartFailed(errors.New("exit status 1")),
	} {
		t.Run(name, func(t *testing.T) {
			s := newKeptSession(t, true)
			if err := s.store.SetMetadata(s.info.ID, "failed_resumes", s.key+":2"); err != nil {
				t.Fatal(err)
			}
			s.dies = func(command string) bool { return strings.Contains(command, s.key) }
			s.StartErrors = map[string]error{s.info.SessionName: before}
			var said strings.Builder
			writer := log.Writer()
			log.SetOutput(&said)
			err := s.send()
			log.SetOutput(writer)
			if !errors.Is(err, ErrConversationKept) || errors.Is(err, ErrNewConversationDied) || !errors.Is(err, runtime.ErrSessionDiedDuringStartup) || !errors.Is(err, before) {
				t.Errorf("the start ended with %v, want a death, a kept conversation and the failure before the launch", err)
			}
			s.want(t, "a new conversation that was not launched", 2, s.key, s.key+":2")
			if row := s.metadata(t); row["given_up_conversations"] != "" || row["started_config_hash"] != "hash-1" {
				t.Errorf("the row is %v, want it as before the start", row)
			}
			if said.Len() > 0 {
				t.Errorf("gc spoke of a conversation that died or went: %s", said.String())
			}
		})
	}
}

// A key that stands on the row when this start brought no new program up is the
// key of somebody else's start.
func TestKeyOfANewerStartStaysWhenNoNewConversationWasLaunched(t *testing.T) {
	s := newKeptSession(t, true)
	if err := s.store.SetMetadata(s.info.ID, "failed_resumes", s.key+":2"); err != nil {
		t.Fatal(err)
	}
	s.StartErrors = map[string]error{s.info.SessionName: runtime.NotLaunched(errors.New("creating session: no space left on device"))}
	s.dies = func(command string) bool {
		if strings.Contains(command, s.key) {
			return true
		}
		if err := s.store.SetMetadata(s.info.ID, "session_key", "key-of-the-newer"); err != nil {
			t.Error(err)
		}
		return false
	}
	if err := s.send(); err == nil || errors.Is(err, ErrConversationKept) {
		t.Errorf("err = %v, want a failed start that kept nothing", err)
	}
	if row := s.metadata(t); row["session_key"] != "key-of-the-newer" || !strings.Contains(row["given_up_conversations"], s.key) {
		t.Errorf("session_key = %q, given_up_conversations = %q, want the newer start's key and the old one on the record", row["session_key"], row["given_up_conversations"])
	}
}

// A resume command that the city's owner wrote can fail for a reason of its own, a
// profile that is gone. A new conversation runs what the session launches with,
// never the resume command without its key, which fails the same way for good.
func TestNewConversationRunsTheLaunchCommand(t *testing.T) {
	for _, tc := range []struct {
		name, launch, stored, want string
		named                      bool
		failed                     int
	}{
		{name: "the third death", launch: "claude --model opus", stored: "claude", want: "claude --model opus", named: true, failed: 2},
		{name: "the first death of a session without a name", launch: "claude --model opus", stored: "claude", want: "claude --model opus"},
		{name: "a caller that did not resolve it", stored: "claude --model stored", want: "claude --model stored", named: true, failed: 2},
	} {
		for _, resume := range []string{"claude --resume {{.SessionKey}} --profile retired", "wrapped-claude continue {{.SessionKey}} --profile retired"} {
			t.Run(tc.name+"/"+resume, func(t *testing.T) {
				s := newKeptSession(t, tc.named)
				if err := s.store.SetMetadataBatch(s.info.ID, map[string]string{
					"command": tc.stored, "resume_command": resume, "failed_resumes": fmt.Sprintf("%s:%d", s.key, tc.failed),
				}); err != nil {
					t.Fatal(err)
				}
				s.resume, s.launch = strings.ReplaceAll(resume, "{{.SessionKey}}", s.key), tc.launch
				s.dies = func(command string) bool { return strings.Contains(command, "--profile retired") }
				if err := s.send(); err != nil {
					t.Errorf("%v, want a new conversation in the same start", err)
				}
				if len(s.commands) != 2 || s.commands[1] != tc.want {
					t.Errorf("starts = %q, want the new conversation to run %q", s.commands, tc.want)
				}
				if key := s.metadata(t)["session_key"]; key != "" {
					t.Errorf("session_key = %q, want the old one dropped", key)
				}
			})
		}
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
