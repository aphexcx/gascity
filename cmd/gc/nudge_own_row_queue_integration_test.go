//go:build integration

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/shellquote"
	"github.com/gastownhall/gascity/internal/worker"
	"github.com/gastownhall/gascity/test/tmuxtest"
)

// A queued reminder whose paste stands behind an earlier paste of gc in one
// row, through the queue a city runs: the poller claims it, a real tmux server
// with a Claude-shaped terminal takes it, and the queue counts the outcome. The
// waits of gc and of the queue pass in virtual time.
func TestOwnPastesRowQueueTmux(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 runs the Claude-shaped terminal")
	}
	const long, short = "Look at the build:\n- the first step\n- the second step\nThen go on.", "Run gc hook --claim now."
	for _, row := range []struct {
		name, first string
		inline      bool // the terminal shows every paste as its text
		shown, mode string
	}{
		{"long", long, false, "[Pasted text #1 +3 lines][Pasted text #2 +", "turn 2"},
		{"mixed", short, false, short + "[Pasted text #2 +", "turn 2"},
		{"short", short, true, short + "<system-reminder>", "turn 2"},
		{"long, a task under the spinner", long, false, "[Pasted text #1 +3 lines][Pasted text #2 +", "tasks 2"},
		{"long, only the busy words above the line", long, false, "[Pasted text #1 +3 lines][Pasted text #2 +", "words 2"},
	} {
		t.Run("in a turn/"+row.name, func(t *testing.T) {
			c := newOwnRowCity(t, row.inline)
			synctest.Test(t, func(t *testing.T) {
				reminder := c.pasteRow(t, row.first, row.mode, row.shown)
				behind := c.enqueue(t, "the reminder behind them")
				marks := c.marks(t)
				for poll := 1; poll <= 9; poll++ { // the first is the one that pasted
					if poll > 1 {
						c.poll(t)
					}
					state := c.queue(t)
					if len(state.Dead) != 0 {
						t.Fatalf("poll %d: the reminder is dead: attempts=%d last_error=%q", poll, state.Dead[0].Attempts, state.Dead[0].LastError)
					}
					i := slices.IndexFunc(state.Pending, func(item queuedNudge) bool { return item.ID == reminder.ID })
					if i < 0 || len(state.Pending) != 2 {
						t.Fatalf("poll %d: pending=%+v; want the reminder and the one behind it", poll, state.Pending)
					}
					if got := state.Pending[i]; got.Attempts != 0 || len(state.DraftHolds) != 0 {
						t.Errorf("poll %d: attempts=%d draft_holds=%d last_error=%q; want no attempt spent and no draft hold", poll, got.Attempts, len(state.DraftHolds), got.LastError)
					}
					if got := c.marks(t); got != marks || !strings.Contains(c.screen(t), row.shown) {
						t.Errorf("poll %d: the row or its marks changed:\n%s\nwere:\n%s\npane:\n%s", poll, got, marks, c.screen(t))
					}
				}

				c.setTerminal(t, "over")
				c.poll(t)
				if got := c.submitted(t); len(got) != 1 || !strings.HasPrefix(got[0], row.first+"<system-reminder>") || strings.Count(got[0], reminder.Message) != 1 {
					t.Fatalf("the first poll after the turn submitted %q; want the row, once", got)
				}
				for range 3 {
					c.poll(t)
				}
				got := c.submitted(t)
				if len(got) != 2 || strings.Contains(got[1], reminder.Message) || strings.Count(got[1], behind.Message) != 1 {
					t.Fatalf("the terminal took %q; want the row and then the reminder behind it", got)
				}
				if state := c.queue(t); len(state.Pending)+len(state.InFlight)+len(state.Dead)+len(state.DraftHolds) != 0 {
					t.Fatalf("the queue is not empty: %+v", state)
				}
			})
		})
	}
	t.Run("in an idle pane that takes no Enter", func(t *testing.T) {
		c := newOwnRowCity(t, false)
		synctest.Test(t, func(t *testing.T) {
			reminder := c.pasteRow(t, long, "deaf 2", "[Pasted text #1 +3 lines][Pasted text #2 +")
			for attempts := 1; attempts < defaultQueuedNudgeMaxAttempts; attempts++ {
				if state := c.queue(t); len(state.Pending) != 1 || state.Pending[0].Attempts != attempts {
					t.Fatalf("pending=%+v; want %d attempts spent", state.Pending, attempts)
				}
				c.poll(t)
			}
			state := c.queue(t)
			if len(state.Pending) != 0 || len(state.Dead) != 1 || state.Dead[0].ID != reminder.ID || state.Dead[0].Attempts != defaultQueuedNudgeMaxAttempts {
				t.Fatalf("pending=%+v dead=%+v; want the reminder dead after its last attempt", state.Pending, state.Dead)
			}
			if got := c.submitted(t); len(got) != 0 {
				t.Fatalf("the terminal took %q", got)
			}
		})
	})
	t.Run("in a program that draws nothing", func(t *testing.T) {
		c := newOwnRowCity(t, false)
		ahead := time.Now().Add(defaultQueuedNudgeTTL)
		synctest.Test(t, func(t *testing.T) {
			// tmux tells the real time of the terminal's last output. By gc's clock, a
			// day ahead of it, the terminal has drawn nothing since the paste.
			<-time.After(time.Until(ahead))
			c.setTerminal(t, "hide")
			reminder := c.enqueue(t, "the reminder it has not read")
			c.poll(t) // pastes it
			behind := c.enqueue(t, "the reminder behind it")
			for hold := 1; hold <= defaultQueuedNudgeMaxAttempts+1; hold++ {
				c.poll(t)
				<-time.After(runtime.NudgeQuietClientFactor * tmux.DefaultConfig().NudgeUnseenPasteAge)
				c.poll(t)
				state := c.queue(t)
				i := slices.IndexFunc(state.Pending, func(item queuedNudge) bool { return item.ID == reminder.ID })
				if i < 0 || len(state.Pending) != 2 {
					t.Fatalf("hold %d: pending=%+v dead=%+v; want the reminder and the one behind it waiting", hold, state.Pending, state.Dead)
				}
				if got := state.Pending[i]; got.Attempts-got.DraftHoldAttempts != 1 {
					t.Errorf("hold %d: %d attempts spent, want the one that pasted it", hold, got.Attempts-got.DraftHoldAttempts)
				}
			}
			c.setTerminal(t, "over")
			waitNudgeProofPane(t, func() string { return c.screen(t) }, "[Pasted text #1 +") // it redraws in real time
			c.poll(t)
			c.poll(t)
			if got := c.submitted(t); len(got) != 2 || strings.Count(got[0], reminder.Message) != 1 || strings.Contains(got[1], reminder.Message) || strings.Count(got[1], behind.Message) != 1 {
				t.Fatalf("the terminal took %q; want the reminder once, and then the one behind it", got)
			}
			if state := c.queue(t); len(state.Pending)+len(state.InFlight)+len(state.Dead)+len(state.DraftHolds) != 0 {
				t.Fatalf("the queue is not empty: %+v", state)
			}
		})
	})
	t.Run("in a turn that never ends", func(t *testing.T) {
		c := newOwnRowCity(t, false)
		synctest.Test(t, func(t *testing.T) {
			c.pasteRow(t, long, "turn 2", "[Pasted text #1 +3 lines][Pasted text #2 +")
			<-time.After(defaultQueuedNudgeTTL)
			c.poll(t)
			if state := c.queue(t); len(state.Pending) != 0 || len(state.Dead) != 1 || state.Dead[0].Attempts >= defaultQueuedNudgeMaxAttempts || state.Dead[0].DeadAt.Before(state.Dead[0].ExpiresAt) {
				t.Fatalf("pending=%+v dead=%+v; want the reminder expired", state.Pending, state.Dead)
			}
		})
	})
}

// ownRowCity is a made-up city with one session on a private tmux server.
type ownRowCity struct {
	dir, log, control string
	socket            string
	client            *tmux.Tmux
	provider          *tmux.Provider
	store             beads.Store
	target            nudgeTarget
}

func newOwnRowCity(t *testing.T, inline bool) *ownRowCity {
	t.Helper()
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_MAIL", "")
	guard := tmuxtest.NewGuard(t)
	dir := t.TempDir()
	t.Setenv("GC_CITY", dir)
	c := &ownRowCity{dir: dir, log: filepath.Join(dir, "tui.log"), control: filepath.Join(dir, "tui.control"), socket: guard.SocketName()}
	if err := os.WriteFile(filepath.Join(dir, "city.toml"), []byte("[workspace]\nname = \"own-row\"\n[beads]\nprovider = \"file\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := openCityStoreAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeBeadStoreHandle(store) })
	c.store = store
	sessionKey, err := session.GenerateSessionKey()
	if err != nil {
		t.Fatal(err)
	}
	sessionBead, err := store.Create(beads.Bead{
		Type: session.BeadType, Labels: []string{session.LabelSession},
		Metadata: map[string]string{"session_name": "worker", "session_key": sessionKey, "work_dir": dir, "template": "worker", "provider": "claude", "continuation_epoch": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := tmux.DefaultConfig()
	cfg.SocketName = c.socket
	cfg.NudgeIdleTimeout = 0
	cfg.NudgeReservationInvalidated = func(session, id string) (bool, error) {
		return nudgequeue.ReservationInvalidated(dir, session, id)
	}
	c.client, c.provider = tmux.NewTmuxWithConfig(cfg), tmux.NewProviderWithConfig(cfg)
	// A reminder that leaves the queue gives up its paste on this server only.
	previous := nudgeReleaseEndedReservations
	nudgeReleaseEndedReservations = func(_ string, ended []nudgeReservationRelease) ([]nudgeReservationRelease, error) {
		return releaseQueuedNudgeReservations(c.provider, ended)
	}
	t.Cleanup(func() { nudgeReleaseEndedReservations = previous })
	t.Cleanup(func() {
		if err := c.client.KillServer(); err != nil && !errors.Is(err, tmux.ErrNoServer) {
			t.Errorf("stopping private tmux server %s: %v", c.socket, err)
		}
	})
	script, err := filepath.Abs("testdata/nudge_late_paste_tui.py")
	if err != nil {
		t.Fatal(err)
	}
	collapse := 1
	if inline {
		collapse = 1000
	}
	if err := c.client.NewSessionWithCommand("worker", dir, fmt.Sprintf("python3 %s %s %s 1 %d", shellquote.Quote(script), shellquote.Quote(c.log), shellquote.Quote(c.control), collapse)); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"GC_PROVIDER": "claude", "GC_SESSION_KEY": sessionKey, "GC_DIR": dir, "CLAUDE_CONFIG_DIR": filepath.Join(dir, "claude-config")} {
		if err := c.client.SetEnvironment("worker", name, value); err != nil {
			t.Fatal(err)
		}
	}
	c.target = nudgeTarget{cityPath: dir, agent: config.Agent{Name: "worker"}, resolved: &config.ResolvedProvider{Name: "claude"}, sessionName: "worker", sessionID: sessionBead.ID, continuationEpoch: "1"}
	if c.target.cfg, err = loadCityConfigWithoutBuiltinPackRefresh(dir, nil); err != nil {
		t.Fatal(err)
	}
	waitNudgeProofPane(t, func() string { return c.screen(t) }, "fake-claude-tui")
	return c
}

// pasteRow leaves a one-shot's paste and a queued reminder's in one row of the
// terminal: the terminal hides the first past the limit of the hold on its
// empty line, and shows both, in the given mode, when the poller has pasted the
// reminder. It returns the reminder, which that poll was the first to meet.
func (c *ownRowCity) pasteRow(t *testing.T, first, mode, shown string) queuedNudge {
	t.Helper()
	c.setTerminal(t, "hide")
	if d, err := c.provider.NudgeNowDelivered("worker", runtime.TextContent(first)); err != nil || d.Submit != runtime.NudgeSubmitUnconfirmed {
		t.Fatalf("first paste: delivery=%+v err=%v; want it unseen", d, err)
	}
	// Another delivery starts the hold on the empty line, and the limit passes.
	if _, err := c.provider.NudgeNowDelivered("worker", runtime.TextContent("another")); !errors.Is(err, runtime.ErrNudgePasteUnseen) {
		t.Fatalf("the empty line is not held for the first paste: %v", err)
	}
	<-time.After(tmux.DefaultConfig().NudgeUnseenPasteAge)
	c.setTerminal(t, mode)
	reminder := c.enqueue(t, "the reminder in the row")
	c.poll(t)
	if pane := c.screen(t); !strings.Contains(pane, shown) {
		t.Fatalf("want the row %q in the pane:\n%s", shown, pane)
	}
	return reminder
}

func (c *ownRowCity) enqueue(t *testing.T, message string) queuedNudge {
	t.Helper()
	item := newQueuedNudgeWithOptions("worker", message, "session", time.Now(), queuedNudgeOptions{SessionID: c.target.sessionID, SessionName: "worker", ContinuationEpoch: "1"})
	if err := enqueueQueuedNudgeWithStore(c.dir, beads.NudgesStore{Store: c.store}, item); err != nil {
		t.Fatal(err)
	}
	return item
}

// poll is one eligible pass of the queue's poller, once every retry is due and
// the session has shown no activity for longer than the poller asks for.
func (c *ownRowCity) poll(t *testing.T) {
	t.Helper()
	<-time.After(defaultQueuedNudgeRetryDelay)
	lastActivity := time.Now().Add(-2 * defaultNudgePollQuiescence)
	landed, err := tryDeliverQueuedNudgesByPoller(c.target, c.store, c.store, c.provider, defaultNudgePollQuiescence, worker.LiveObservation{Running: true, LastActivity: &lastActivity})
	state := c.queue(t)
	var items []string
	for _, item := range append(state.Pending, state.Dead...) {
		items = append(items, fmt.Sprintf("%q attempts=%d dead=%t last_error=%q", item.Message, item.Attempts, !item.DeadAt.IsZero(), item.LastError))
	}
	t.Logf("%s poll: landed=%t err=%v queue=%s", time.Now().Format("15:04:05"), landed, err, strings.Join(items, "; "))
}

func (c *ownRowCity) queue(t *testing.T) nudgequeue.State {
	t.Helper()
	state, err := nudgequeue.LoadState(c.dir)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func (c *ownRowCity) setTerminal(t *testing.T, mode string) {
	t.Helper()
	next := c.control + ".next" // the terminal must not read half a mode
	if err := errors.Join(os.WriteFile(next, []byte(mode), 0o600), os.Rename(next, c.control)); err != nil {
		t.Fatal(err)
	}
}

func (c *ownRowCity) screen(t *testing.T) string {
	t.Helper()
	out, err := c.client.CapturePane("worker", 24)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// marks are gc's options on the pane: whose the row is, how it was shown, its
// earlier pastes and the receipts.
func (c *ownRowCity) marks(t *testing.T) string {
	t.Helper()
	out := string(runExternalOutput(t, c.dir, "tmux", "-L", c.socket, "show-options", "-p", "-t", "=worker:"))
	lines := slices.DeleteFunc(strings.Split(out, "\n"), func(line string) bool { return !strings.HasPrefix(line, "@gc-nudge-") })
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// submitted are the prompts the terminal took, in order.
func (c *ownRowCity) submitted(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(c.log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var texts []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var record struct{ Event, Text string }
		if line == "" {
			continue
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("terminal log line %q: %v", line, err)
		}
		if record.Event == "submit" {
			texts = append(texts, record.Text)
		}
	}
	return texts
}
