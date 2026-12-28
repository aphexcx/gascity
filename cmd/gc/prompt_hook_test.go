package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/session"
)

// promptHookFakeBD answers the reads of a city with one session, gcs-1 (alias
// worker), and one unread message to worker, and logs every call.
const promptHookFakeBD = `#!/bin/sh
# As a real bd does, take the global --readonly in front of a read.
case "$1 $2" in '--readonly show' | '--readonly query') shift ;; esac
printf '%s\n' "$*" >> "$PROMPT_HOOK_BD_LOG"
session='[{"id":"gcs-1","title":"worker","status":"open","issue_type":"session","labels":["gc:session"],"created_at":"2026-01-02T03:04:05Z","metadata":{"alias":"worker","session_name":"worker-gcs-1","agent_name":"worker","template":"worker","state":"active","provider":"claude","continuation_epoch":"3","session_key":"key-1"}}]'
mail='[{"id":"gcm-1","title":"the subject","description":"the body","status":"open","issue_type":"message","assignee":"worker","labels":[],"created_at":"2026-01-02T03:04:05Z","ephemeral":true}]'
case "$*" in
  version*) echo 'bd version 1.3.1 (fake)' ;;
  context*) echo '{}' ;;
  *'--id gcm-'*)
    printf '['; sep=''
    for id in $(printf '%s' "$*" | sed 's/.*--id //' | tr ',' ' '); do
      case $id in gcm-[0-3]) status=closed ;; *) status=open ;; esac
      printf '%s{"id":"%s","title":"mail","status":"'"$status"'","issue_type":"message","assignee":"worker","created_at":"2026-01-02T03:04:05Z","ephemeral":true}' "$sep" "$id"; sep=','
    done
    echo ']' ;;
  *type=message*--assignee=worker\ * | *--assignee=worker\ *type=message*) echo "$mail" ;;
  *type=message*--assignee=* | *--assignee=*type=message*) echo '[]' ;;
  *type=message*) echo "$mail" ;;
  'show --json gcs-1' | *id=gcs-1* | *'--id gcs-1'* | *gc:session* | *type=session*) echo "$session" ;;
  show*) echo 'Error: no issue found matching that' >&2; exit 1 ;;
  *type=wisp*) echo 'Error: invalid issue type "wisp"' >&2; exit 1 ;;
  *) echo '[]' ;;
esac
`

// promptHookCity is a bd-backed city whose bd is the fake, seen from inside
// the session gcs-1. It returns the calls the fake has logged.
func promptHookCity(t *testing.T) (cityPath string, calls func() []string) {
	t.Helper()
	clearGCEnv(t)
	keepInvocationConfigs(t)
	disableManagedDoltRecoveryForTest(t)
	log := filepath.Join(t.TempDir(), "calls")
	t.Setenv("PROMPT_HOOK_BD_LOG", log)
	fakeBdCityTestSetup(t, "[workspace]\nname = \"demo\"\n\n[[agent]]\nname = \"worker\"\nprovider = \"claude\"\n\n[providers.claude]\ncommand = \"claude\"\n", promptHookFakeBD)
	cityPath = os.Getenv("GC_CITY_PATH")
	metadata := []byte("{\"database\":\"dolt\",\"backend\":\"dolt\",\"dolt_mode\":\"server\",\"dolt_database\":\"demo\"}")
	if err := os.WriteFile(filepath.Join(cityPath, ".beads", "metadata.json"), metadata, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_CITY", cityPath)
	t.Setenv("GC_SESSION_ID", "gcs-1")
	t.Setenv("GC_SESSION_NAME", "worker-gcs-1")
	t.Setenv("GC_ALIAS", "worker")
	t.Setenv("GC_AGENT", "worker")
	t.Setenv("GC_TEMPLATE", "worker")
	t.Setenv("GC_CONTINUATION_EPOCH", "3")
	prev := startNudgePoller
	startNudgePoller = func(string, string, string) error { return nil }
	t.Cleanup(func() { startNudgePoller = prev })
	return cityPath, func() []string {
		data, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

// requireHookCalls holds a hook to what it may ask of the store: at most max bd
// processes, its own session once and only by id, and nothing about bd itself.
func requireHookCalls(t *testing.T, calls []string, most int) {
	t.Helper()
	all := strings.Join(calls, "\n")
	if len(calls) > most {
		t.Errorf("the hook ran %d bd processes, want at most %d:\n%s", len(calls), most, all)
	}
	own := 0
	for _, call := range calls {
		if strings.Contains(call, "gcs-1") && !strings.Contains(call, "assignee") && !strings.HasPrefix(call, "update ") {
			own++
		}
		for _, lookup := range []string{"gc:session", "type=session", "context", "version", "nudge:"} {
			if strings.Contains(call, lookup) {
				t.Errorf("the hook asked bd %s", call)
			}
		}
	}
	if own != 1 {
		t.Errorf("the hook read its own session %d times, want once:\n%s", own, all)
	}
}

func TestPromptHooksReadTheirOwnSessionOnceByID(t *testing.T) {
	for _, format := range []string{"", "antigravity"} {
		t.Run("mail check "+format, func(t *testing.T) {
			_, calls := promptHookCity(t)
			var stdout, stderr bytes.Buffer
			if code := cmdMailCheckWithFormat(nil, true, format, &stdout, &stderr); code != 0 {
				t.Fatalf("exit %d; stderr=%s", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), "the subject") {
				t.Errorf("the unread message is not in the output: %q (stderr %q)", stdout.String(), stderr.String())
			}
			requireHookCalls(t, calls(), 4)
		})
		t.Run("nudge drain "+format, func(t *testing.T) {
			cityPath, calls := promptHookCity(t)
			// Another session's dead nudge, whose record cannot be closed.
			if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
				state.Dead = append(state.Dead, nudgequeue.Item{ID: "nudge-stuck", BeadID: "gcn-1", Agent: "other", DeadAt: time.Now().Add(-time.Hour)})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			if code := cmdNudgeDrainWithFormat(nil, true, format, &stdout, &stderr); code != 0 {
				t.Fatalf("exit %d; stderr=%s", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), "Current time") {
				t.Errorf("no clock line in %q", stdout.String())
			}
			requireHookCalls(t, calls(), 4)
			state, err := nudgequeue.LoadState(cityPath)
			if err != nil || len(state.Dead) != 1 {
				t.Errorf("dead nudges = %d (%v), want the other session's left as it was", len(state.Dead), err)
			}
		})
		t.Run("nudge drain with a backlog "+format, func(t *testing.T) {
			cityPath, calls := promptHookCity(t)
			if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
				for i := range 17 {
					item := nudgequeue.Item{
						ID: fmt.Sprintf("nudge-%d", i), BeadID: fmt.Sprintf("gcn-%d", i), Agent: "worker", SessionID: "gcs-1", Source: "session",
						Message: fmt.Sprintf("reminder %d.", i), CreatedAt: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(time.Hour),
					}
					switch {
					case i < 12:
						item.Source, item.Reference = "mail", &nudgequeue.Reference{Kind: "mail", ID: fmt.Sprintf("gcm-%d", i)}
					case i < 14: // a deferred submit
						item.BeadID = ""
					}
					state.Pending = append(state.Pending, item)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			if code := cmdNudgeDrainWithFormat(nil, true, format, &stdout, &stderr); code != 0 {
				t.Fatalf("exit %d; stderr=%s", code, stderr.String())
			}
			for i := range 17 {
				// The mail behind the first four is archived.
				if shown := strings.Contains(stdout.String(), fmt.Sprintf("reminder %d.", i)); shown != (i >= 4) {
					t.Errorf("reminder %d: in the output is %v", i, shown)
				}
			}
			// One read of the mail that twelve of them announce, an update and a
			// close for the nudges withdrawn and for those shown, and the delivery
			// time on the session.
			requireHookCalls(t, calls(), 9)
			if state, err := nudgequeue.LoadState(cityPath); err != nil || len(state.Pending)+len(state.InFlight) != 0 {
				t.Errorf("%d nudges pending and %d claimed after the drain (%v), want none", len(state.Pending), len(state.InFlight), err)
			}
		})
		t.Run("prime "+format, func(t *testing.T) {
			_, calls := promptHookCity(t)
			t.Setenv("GC_MANAGED_SESSION_HOOK", "1")
			t.Setenv("GC_HOOK_EVENT_NAME", "SessionStart")
			t.Setenv("GC_PROVIDER_SESSION_ID", "conversation-1")
			var stdout, stderr bytes.Buffer
			if code := doPrimeWithHookFormat(nil, &stdout, &stderr, true, format, false); code != 0 {
				t.Fatalf("exit %d; stderr=%s", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), "the subject") {
				t.Errorf("the unread message is not in the output: %q (stderr %q)", stdout.String(), stderr.String())
			}
			requireHookCalls(t, calls(), 6)
		})
	}
}

// An id the store does not know, or one whose session is closed, says nothing
// about the seat, so the hook resolves its alias as before.
func TestPromptHooksResolveTheAliasWhenTheIDNamesNoOpenSession(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unknown id", true: "closed session"}[closed], func(t *testing.T) {
			store, target := textDrainSession(t)
			if err := store.SetMetadata(target.sessionID, "alias", "seat"); err != nil {
				t.Fatal(err)
			}
			id := "gc-no-such-session"
			if closed {
				old, err := store.Create(beads.Bead{
					Title: "the seat's former session", Type: session.BeadType, Labels: []string{session.LabelSession},
					Metadata: map[string]string{"session_name": "former", "state": string(session.StateArchived)},
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Close(old.ID); err != nil {
					t.Fatal(err)
				}
				id = old.ID
			}
			t.Setenv("GC_SESSION_ID", id)
			t.Setenv("GC_ALIAS", "seat")
			item := newQueuedNudgeWithOptions("seat", "wake up", "session", time.Now().Add(-time.Minute), queuedNudgeOptions{})
			if err := enqueueQueuedNudge(target.cityPath, item); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			if code := cmdNudgeDrainWithFormat(nil, true, "", &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "wake up") {
				t.Fatalf("exit %d, stdout=%q stderr=%q, want the alias's nudge", code, stdout.String(), stderr.String())
			}
		})
	}
}

// Composing the city's config reads every file of every pack it imports, which a
// hook must not do again for each store it opens and each bd it runs.
func TestPromptHooksReadTheCityConfigOnce(t *testing.T) {
	for name, hook := range map[string]func(stdout, stderr io.Writer) int{
		"mail check":  func(stdout, stderr io.Writer) int { return cmdMailCheckWithFormat(nil, true, "", stdout, stderr) },
		"nudge drain": func(stdout, stderr io.Writer) int { return cmdNudgeDrainWithFormat(nil, true, "", stdout, stderr) },
		"prime": func(stdout, stderr io.Writer) int {
			return doPrimeWithHookFormat(nil, stdout, stderr, true, "", false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, _ := promptHookCity(t)
			// The built-in packs are there, as an earlier command left them: a hook
			// that has to write them first reads the config again after that.
			if err := EnsureBuiltinRuntimeAssets(cityPath, io.Discard); err != nil {
				t.Fatal(err)
			}
			builtinRuntimeReadyCache.Delete(normalizePathForCompare(cityPath))
			t.Setenv("GC_MANAGED_SESSION_HOOK", "1")
			t.Setenv("GC_HOOK_EVENT_NAME", "SessionStart")
			t.Setenv("GC_PROVIDER_SESSION_ID", "conversation-1")
			before := cityConfigReads.Load()
			var stdout, stderr bytes.Buffer
			if code := hook(&stdout, &stderr); code != 0 {
				t.Fatalf("exit %d; stderr=%s", code, stderr.String())
			}
			if reads := cityConfigReads.Load() - before; reads != 1 {
				t.Errorf("the hook read the city's config %d times, want once", reads)
			}
		})
	}
}

// What a hook keeps of the config is a good read of the same city, taken again
// when a refresh of the built-in packs changed one, and each caller can fill in
// its own copy.
func TestReadCityConfigSharesOnlyWithinAHook(t *testing.T) {
	clearGCEnv(t)
	keepInvocationConfigs(t)
	path := filepath.Join(t.TempDir(), "city.toml")
	reads := func(want int64, what string, refresh func() error) *config.City {
		t.Helper()
		before := cityConfigReads.Load()
		cfg, _, err := readCityConfig(fsys.OSFS{}, path, skipRevisionSnapshot, refresh)
		if (err != nil) != (cfg == nil) {
			t.Fatalf("%s: config %v, error %v", what, cfg, err)
		}
		if got := cityConfigReads.Load() - before; got != want {
			t.Errorf("%s: %d reads, want %d", what, got, want)
		}
		return cfg
	}
	refreshes := 0
	unchanged := func() error { refreshes++; return nil }
	changed := func() error { refreshes++; builtinPackWrites.Add(1); return nil }
	end := beginPromptHook()
	if reads(1, "a city without a config", nil) != nil {
		t.Fatal("read a config that is not there")
	}
	if err := os.WriteFile(path, []byte("[workspace]\nname = \"demo\"\n\n[[rigs]]\nname = \"r\"\npath = \"rigs/r\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	first := reads(1, "after a failed read", nil)
	if first == nil || len(first.Rigs) != 1 {
		t.Fatalf("config = %+v, want one rig", first)
	}
	first.ResolvedWorkspaceName, first.Rigs[0].Path = "changed", "changed"
	if second := reads(0, "again", nil); second.ResolvedWorkspaceName == "changed" || second.Rigs[0].Path == "changed" {
		t.Errorf("one caller's changes reached another: %q, %q", second.ResolvedWorkspaceName, second.Rigs[0].Path)
	}
	reads(0, "a refresh that changes nothing", unchanged)
	reads(0, "a second refreshed read", changed)
	if refreshes != 1 {
		t.Errorf("%d refreshes, want 1: the packs are up to date after the first", refreshes)
	}
	end()
	end = beginPromptHook()
	reads(1, "a plain read in the next hook", nil)
	reads(1, "a refresh that changes a pack", changed)
	reads(0, "a plain read after it", nil)
	end()
	reads(1, "outside a hook", nil)
	reads(1, "outside a hook again", nil)
}

// GC_CITY can name the city through a link or end in a slash.
func TestAHookReadsItsSessionOnceUnderEveryNameOfTheCity(t *testing.T) {
	cityPath, calls := promptHookCity(t)
	link := filepath.Join(t.TempDir(), "city")
	if err := os.Symlink(cityPath, link); err != nil {
		t.Skip(err)
	}
	defer beginPromptHook()()
	for _, name := range []string{cityPath, link, cityPath + "/"} {
		if _, err := readOwnSeat(name); err != nil {
			t.Fatal(err)
		}
	}
	requireHookCalls(t, calls(), 1)
}

// closeAllStore calls onCloseAll before each batch close.
type closeAllStore struct {
	*beads.MemStore
	onCloseAll func()
}

func (s closeAllStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	s.onCloseAll()
	return s.MemStore.CloseAll(ids, metadata)
}

// While a hook closes the beads of its nudges, others can use the queue. Nudges
// it has shown are off the queue by then. Nudges it withdraws stay claimed until
// they are closed.
func TestHookClosesNudgeBeadsOutsideTheQueueLock(t *testing.T) {
	for _, tc := range []struct {
		name    string
		settle  func(cityPath string, store beads.NudgesStore, items []queuedNudge) error
		claimed int
	}{
		{"shown", func(cityPath string, store beads.NudgesStore, items []queuedNudge) error {
			owed, err := ackHookNudges(cityPath, items, "gcs-1")
			closeHookNudges(cityPath, store, items, owed)
			return err
		}, 0},
		{"withdrawn", func(cityPath string, store beads.NudgesStore, items []queuedNudge) error {
			return withdrawHookNudges(cityPath, store, items, "mail-already-read")
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearGCEnv(t)
			cityPath := t.TempDir()
			settling := 0
			store := closeAllStore{MemStore: beads.NewMemStore(), onCloseAll: func() {
				settling++
				if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
					if len(state.InFlight) != tc.claimed {
						t.Errorf("%d nudges are claimed while their beads are being closed, want %d", len(state.InFlight), tc.claimed)
					}
					return nil
				}); err != nil {
					t.Errorf("the queue cannot be used while the beads are being closed: %v", err)
				}
			}}
			var items []queuedNudge
			for _, id := range []string{"nudge-a", "nudge-b"} {
				b, err := store.Create(beads.Bead{Title: id, Type: "task"})
				if err != nil {
					t.Fatal(err)
				}
				items = append(items, queuedNudge{ID: id, BeadID: b.ID, Agent: "worker", LeaseUntil: time.Now().Add(time.Minute)})
			}
			if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
				state.InFlight = append(state.InFlight, items...)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := tc.settle(cityPath, beads.NudgesStore{Store: store}, items); err != nil {
				t.Fatal(err)
			}
			if state, err := nudgequeue.LoadState(cityPath); err != nil || len(state.InFlight)+len(state.DeliveredShadows) != 0 || settling != 1 {
				t.Errorf("%d nudges claimed and %d beads owed after %d batches (%v), want none after one", len(state.InFlight), len(state.DeliveredShadows), settling, err)
			}
		})
	}
}

// A drain with nothing to hand over does not wait for whoever holds the queue.
// One with a nudge, pending or left behind by a stopped drain, does take it.
func TestDrainWithNothingQueuedDoesNotWaitForTheQueueLock(t *testing.T) {
	clearGCEnv(t)
	now := time.Now()
	target := nudgeTarget{cityPath: t.TempDir(), agent: config.Agent{Name: "worker"}, sessionID: "gcs-1"}
	mine := queuedNudge{ID: "nudge-mine", Agent: "worker", SessionID: "gcs-1", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	others := queuedNudge{ID: "nudge-others", Agent: "other", SessionID: "gcs-2", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	claimed := mine
	claimed.LeaseUntil = now.Add(time.Minute)
	if err := nudgequeue.WithState(target.cityPath, func(state *nudgequeue.State) error {
		state.Pending, state.InFlight = []queuedNudge{others}, []queuedNudge{claimed}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := nudgequeue.WithState(target.cityPath, func(*nudgequeue.State) error {
		items, err := claimHookNudgesForTarget(target.cityPath, target, now)
		if err != nil || len(items) != 0 {
			t.Errorf("a drain while the queue is held got %d nudges, %v; want none and no error", len(items), err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	items, err := claimHookNudgesForTarget(target.cityPath, target, now.Add(2*time.Minute))
	if err != nil || len(items) != 1 || items[0].ID != mine.ID {
		t.Fatalf("after the lease ran out the drain got %v, %v; want the nudge left behind", items, err)
	}
}

// The record of another session's dead nudge is closed by a drain someone runs,
// and left to others by one a prompt waits for.
func TestOnlyAPlainDrainRepairsDeadNudges(t *testing.T) {
	for _, inject := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "hook"}[inject], func(t *testing.T) {
			store, target := textDrainSession(t)
			dead := queuedNudge{ID: "nudge-dead", Agent: "other", SessionID: "gone", Source: "session", Message: "too late", LastError: "expired", DeadAt: time.Now().Add(-time.Hour)}
			id, _, err := nudgeFrontDoor(beads.NudgesStore{Store: store}).Save(dead)
			if err != nil {
				t.Fatal(err)
			}
			dead.BeadID = id
			if err := nudgequeue.WithState(target.cityPath, func(state *nudgequeue.State) error {
				state.Dead = append(state.Dead, dead)
				state.Pending = append(state.Pending, queuedNudge{ID: "nudge-own", Agent: target.agentKey(), SessionID: target.sessionID, Source: "session", Message: "hello", CreatedAt: time.Now()})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			cmdNudgeDrainWithFormat([]string{target.sessionID}, inject, "", &stdout, &stderr)
			reopened, err := openCityStoreAt(target.cityPath)
			if err != nil {
				t.Fatal(err)
			}
			b, err := reopened.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			if closed := b.Status == "closed"; closed == inject {
				t.Errorf("the dead nudge's record is %s after the drain (stderr %q)", b.Status, stderr.String())
			}
		})
	}
}

// atOutputEnd is a hook's stdout that calls check when the end text arrives.
type atOutputEnd struct {
	printed bytes.Buffer
	end     string
	check   func(printed string)
	saw     int
}

func (w *atOutputEnd) Write(p []byte) (int, error) {
	if string(p) == w.end {
		w.saw++
		w.check(w.printed.String())
	}
	return w.printed.Write(p)
}

var _ io.Writer = (*atOutputEnd)(nil)

// A hook that is stopped after it has recorded a delivery must have shown it.
// gc hook run shows what precedes the end text even then, so nothing may be
// recorded before the end text is printed.
func TestNudgeDrainRecordsTheDeliveryOnlyAfterItsOutputIsComplete(t *testing.T) {
	_, target := textDrainSession(t)
	t.Setenv("GC_SESSION_ID", target.sessionID)
	t.Setenv(hookOutputEndEnv, "\n<end>\n")
	if err := enqueueQueuedNudge(target.cityPath, newQueuedNudgeWithOptions(target.agentKey(), "review the logs", "session", time.Now().Add(-time.Minute), queuedNudgeOptionsFromTarget(target))); err != nil {
		t.Fatal(err)
	}
	stdout := &atOutputEnd{end: "\n<end>\n", check: func(printed string) {
		if !strings.Contains(printed, "review the logs") {
			t.Errorf("the output ended before the nudge was in it: %q", printed)
		}
		state, err := nudgequeue.LoadState(target.cityPath)
		if err != nil || len(state.InFlight) != 1 {
			t.Errorf("when the output ends the queue holds %d claimed nudges (%v), want the one still unacknowledged", len(state.InFlight), err)
		}
	}}
	var stderr bytes.Buffer
	if code := cmdNudgeDrainWithFormat(nil, true, "", stdout, &stderr); code != 0 {
		t.Fatalf("exit %d; stderr=%s", code, stderr.String())
	}
	state, err := nudgequeue.LoadState(target.cityPath)
	if err != nil || len(state.InFlight)+len(state.Pending) != 0 || stdout.saw != 1 {
		t.Fatalf("after the drain: %d claimed, %d pending (%v), output ended %d times; want the nudge acknowledged once", len(state.InFlight), len(state.Pending), err, stdout.saw)
	}
}

// Without a nudge the drain still prints the formula step, once in full, and
// then notes that it was shown.
func TestNudgeDrainNotesTheShownStepOnlyAfterItsOutputIsComplete(t *testing.T) {
	city, store, step := seedWispStepCity(t)
	created := createWispStepSession(t, store)
	t.Setenv("GC_SESSION_ID", created.ID)
	t.Setenv(hookOutputEndEnv, "\n<end>\n")
	stdout := &atOutputEnd{end: "\n<end>\n", check: func(printed string) {
		if !strings.Contains(printed, step.Description) {
			t.Errorf("the output ended before the step was in it: %q", printed)
		}
		if _, noted := readWispStepInjectState(city, created.ID); noted {
			t.Error("the step was noted as shown before the output ended")
		}
	}}
	var stderr bytes.Buffer
	if code := cmdNudgeDrainWithFormat(nil, true, "", stdout, &stderr); code != 0 {
		t.Fatalf("exit %d; stderr=%s", code, stderr.String())
	}
	if _, noted := readWispStepInjectState(city, created.ID); !noted || stdout.saw != 1 {
		t.Fatalf("step noted %v, output ended %d times; want it noted after one end", noted, stdout.saw)
	}
}

func TestMailCheckArchivesAHandoffOnlyAfterItsOutputIsComplete(t *testing.T) {
	store, target := textDrainSession(t)
	t.Setenv("GC_SESSION_ID", target.sessionID)
	t.Setenv(hookOutputEndEnv, "\n<end>\n")
	message := func(title string, labels ...string) string {
		b, err := store.Create(beads.Bead{Title: title, Type: "message", Assignee: target.sessionID, Labels: labels, Ephemeral: true})
		if err != nil {
			t.Fatal(err)
		}
		return b.ID
	}
	handoff := message("carry on with the release", mail.AutoHandoffLabel, mail.ArchiveAfterInjectLabel)
	ordinary := message("lunch at noon")
	status := func(id string) string {
		reopened, err := openCityStoreAt(target.cityPath)
		if err != nil {
			t.Fatal(err)
		}
		b, err := reopened.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		return b.Status
	}
	stdout := &atOutputEnd{end: "\n<end>\n", check: func(printed string) {
		if !strings.Contains(printed, "carry on with the release") || !strings.Contains(printed, "lunch at noon") {
			t.Errorf("the output ended before both messages were in it: %q", printed)
		}
		if got := status(handoff); got != "open" {
			t.Errorf("when the output ends the handoff is %s, want it still open", got)
		}
	}}
	var stderr bytes.Buffer
	if code := cmdMailCheckWithFormat(nil, true, "", stdout, &stderr); code != 0 {
		t.Fatalf("exit %d; stderr=%s", code, stderr.String())
	}
	if stdout.saw != 1 || status(handoff) != "closed" || status(ordinary) != "open" {
		t.Fatalf("output ended %d times, handoff %s, ordinary mail %s; want once, closed, open", stdout.saw, status(handoff), status(ordinary))
	}
}

func TestHookRunShowsCompleteOutputWhenTheHookIsCutOff(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	for _, tc := range []struct {
		name, script, want string
		code               int
	}{
		{"cut off after the end", `printf 'the nudge'; printf %s "$GC_HOOK_OUTPUT_END"; sleep 10`, "the nudge", 5},
		{"cut off before the end", `printf 'the nu'; sleep 10`, hookTimeoutLine("-c printf 'the nu'; sleep 10", "1s"), 5},
		{"finished", `printf 'the nudge'; printf %s "$GC_HOOK_OUTPUT_END"`, "the nudge", 0},
		{"finished with a status", `printf 'the nudge'; printf %s "$GC_HOOK_OUTPUT_END"; exit 7`, "the nudge", 7},
		{"finished without an end", `printf 'the nudge'`, "the nudge", 0},
		{"printed after the end", `printf 'a'; printf %s "$GC_HOOK_OUTPUT_END"; printf 'b'`, "ab", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := setHookRunExecutableForTest(t)
			defer restore()
			var stdout, stderr bytes.Buffer
			code := cmdHookRun([]string{"-c", tc.script}, hookRunOptions{Timeout: time.Second, TimeoutExitCode: 5}, nil, &stdout, &stderr)
			if code != tc.code || stdout.String() != tc.want {
				t.Fatalf("exit %d, stdout %q; want %d, %q (stderr %q)", code, stdout.String(), tc.code, tc.want, stderr.String())
			}
		})
	}
}

// Outside a hook command nothing changes: a store open still asks whether the
// linked library may serve it, and so does a hook in a city without a bd.
func TestOnlyPromptHooksSkipTheStorePreflight(t *testing.T) {
	cityPath, _ := promptHookCity(t)
	asks := func() bool {
		checker, logger := storePreflight(cityPath, "bd")
		if (checker.BDContext != nil) != (logger != nil) {
			t.Errorf("the check and its logger disagree: %v, %v", checker.BDContext != nil, logger != nil)
		}
		return checker.BDContext != nil
	}
	if !asks() {
		t.Error("an ordinary open skips the preflight")
	}
	end := beginPromptHook()
	if asks() {
		t.Error("an open inside a hook runs the preflight")
	}
	t.Setenv("PATH", t.TempDir())
	if !asks() {
		t.Error("a hook in a city without a bd skips the preflight")
	}
	end()
}
