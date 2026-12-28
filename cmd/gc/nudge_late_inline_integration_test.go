//go:build integration

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/shellquote"
	"github.com/gastownhall/gascity/internal/worker"
	"github.com/gastownhall/gascity/test/tmuxtest"
)

// lateInlinePaste is one line that an 80-column composer breaks into two rows:
// at a space, and inside a token longer than the remaining row.
const lateInlinePaste = "Run gc hook --claim now, then report: " +
	"a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c9d0"

// The review's six steps through the queue a city runs, on a real tmux server
// with a Claude-shaped terminal. The terminal takes an inline paste and shows
// it only after the render wait; a queued nudge meets the empty composer and
// is held; then the paste shows (as itself, or changed) or never shows.
func TestLateInlinePasteQueueTmux(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 runs the Claude-shaped terminal")
	}
	for _, tc := range []string{"shown as the paste", "shown changed", "never shown"} {
		t.Run(tc, func(t *testing.T) {
			runLateInlinePasteQueue(t, tc)
		})
	}
}

func runLateInlinePasteQueue(t *testing.T, tc string) {
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_MAIL", "")
	guard := tmuxtest.NewGuard(t)
	dir := t.TempDir()
	t.Setenv("GC_CITY", dir)
	if err := os.WriteFile(filepath.Join(dir, "city.toml"), []byte("[workspace]\nname = \"late-inline\"\n[beads]\nprovider = \"file\"\n[session]\npark_alert_to = \"operator\"\nnudge_hold_notice_delay = \"1ns\"\nnudge_unseen_paste_age = \"3s\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := openCityStoreAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeBeadStoreHandle(store) })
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
	script, err := filepath.Abs("testdata/nudge_late_paste_tui.py")
	if err != nil {
		t.Fatal(err)
	}
	logPath, control := filepath.Join(dir, "tui.log"), filepath.Join(dir, "tui.control")
	cfg := tmux.DefaultConfig()
	cfg.SocketName = guard.SocketName()
	cfg.NudgeReadyTimeout = 10 * time.Second
	cfg.NudgeOwnPasteAge = time.Second
	cfg.NudgeUnseenPasteAge = 3 * time.Second
	client := tmux.NewTmuxWithConfig(cfg)
	t.Logf("private socket: %s", cfg.SocketName)
	t.Cleanup(func() {
		if err := client.KillServer(); err != nil && !errors.Is(err, tmux.ErrNoServer) {
			t.Errorf("stopping private tmux server %s: %v", cfg.SocketName, err)
		}
	})
	if err := client.NewSessionWithCommand("worker", dir, fmt.Sprintf("python3 %s %s %s", shellquote.Quote(script), shellquote.Quote(logPath), shellquote.Quote(control))); err != nil {
		t.Fatal(err)
	}
	// The poller reads a Claude session's activity from its transcript, found
	// by these. A scratch config directory holds no transcript: pane activity.
	for name, value := range map[string]string{"GC_PROVIDER": "claude", "GC_SESSION_KEY": sessionKey, "GC_DIR": dir, "CLAUDE_CONFIG_DIR": filepath.Join(dir, "claude-config")} {
		if err := client.SetEnvironment("worker", name, value); err != nil {
			t.Fatal(err)
		}
	}
	pane := func(stage string) string {
		t.Helper()
		out, err := client.CapturePane("worker", 24)
		if err != nil {
			t.Fatal(err)
		}
		if stage != "" {
			t.Logf("pane %s:\n%s", stage, strings.TrimRight(out, "\n"))
		}
		return out
	}
	option := func(name string) string {
		t.Helper()
		return strings.TrimSpace(string(runExternalOutput(t, dir, "tmux", "-L", cfg.SocketName, "show-options", "-p", "-qv", "-t", "=worker:", name)))
	}
	setControl := func(mode string) {
		t.Helper()
		if mode == "" {
			if err := os.Remove(control); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			return
		}
		if err := os.WriteFile(control, []byte(mode), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	waitNudgeProofPane(t, func() string { return pane("") }, "fake-claude-tui")
	width := strings.TrimSpace(string(runExternalOutput(t, dir, "tmux", "-L", cfg.SocketName, "display-message", "-p", "-t", "=worker:", "#{pane_width}")))
	t.Logf("pane width %s", width)

	provider := tmux.NewProviderWithConfig(cfg)
	target := nudgeTarget{cityPath: dir, agent: config.Agent{Name: "worker"}, resolved: &config.ResolvedProvider{Name: "claude"}, sessionName: "worker", sessionID: sessionBead.ID, continuationEpoch: "1"}
	if target.cfg, err = loadCityConfigWithoutBuiltinPackRefresh(dir, nil); err != nil {
		t.Fatal(err)
	}
	poll := func(stage string) (bool, error) {
		t.Helper()
		if err := nudgequeue.WithState(dir, func(s *nudgequeue.State) error {
			for i := range s.Pending {
				s.Pending[i].DeliverAfter = time.Now().Add(-time.Second)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		landed, err := tryDeliverQueuedNudgesByPoller(target, store, store, provider, 0, worker.LiveObservation{Running: true})
		status, statusErr := readNudgeStatus(dir, target, time.Now(), clock.Real{})
		if statusErr != nil {
			t.Fatal(statusErr)
		}
		hold, _ := json.Marshal(status.DraftHold)
		t.Logf("%s: landed=%t err=%v pending=%d dead=%d draft_hold=%s", stage, landed, err, len(status.Pending), len(status.Dead), hold)
		return landed, err
	}
	submits := func() []string {
		t.Helper()
		file, err := os.Open(logPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close() //nolint:errcheck // read-only
		var texts []string
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for scanner.Scan() {
			var record struct{ Event, Text string }
			if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
				t.Fatalf("terminal log line %q: %v", scanner.Text(), err)
			}
			if record.Event == "submit" {
				texts = append(texts, record.Text)
			}
		}
		if err := scanner.Err(); err != nil {
			t.Fatal(err)
		}
		return texts
	}
	notices := func() []string {
		t.Helper()
		letters, err := beadmail.New(store).Inbox("operator")
		if err != nil {
			t.Fatal(err)
		}
		var bodies []string
		for _, letter := range letters {
			bodies = append(bodies, letter.Subject+": "+letter.Body)
		}
		return bodies
	}

	// Steps 1 and 2: the terminal takes the paste; the composer does not show it.
	if tc == "never shown" {
		setControl("drop")
	} else {
		setControl("hide")
	}
	// This delivery waits its whole render budget out, a share of the lock
	// timeout, so it alone has a short one. The polls have to see their paste
	// in time, also on a slow machine: they keep the default.
	short := cfg
	short.NudgeLockTimeout = 9 * time.Second
	began := time.Now()
	d, err := tmux.NewProviderWithConfig(short).NudgeNowDelivered("worker", runtime.TextContent(lateInlinePaste))
	t.Logf("first paste: submit=%s err=%v after %s", d.Submit, err, time.Since(began).Round(time.Millisecond))
	if err != nil || d.Submit != runtime.NudgeSubmitUnconfirmed {
		t.Fatalf("first paste: delivery=%+v err=%v; want an unconfirmed submit", d, err)
	}
	if got := option("@gc-nudge-draft-payload"); got != runtime.NudgePayloadDigest(lateInlinePaste) || !strings.HasSuffix(option("@gc-nudge-draft-shape"), ":") {
		t.Fatalf("first paste marks: payload=%q shape=%q", got, option("@gc-nudge-draft-shape"))
	}
	if tc == "shown changed" {
		if err := client.SendKeysRaw("worker", " (edited by hand)"); err != nil {
			t.Fatal(err)
		}
	}
	pane("after the first paste")

	// Steps 3 and 4: a queued nudge meets the empty composer and is held.
	item := newQueuedNudgeWithOptions("worker", "follow-up reminder", "session", time.Now(), queuedNudgeOptions{SessionID: sessionBead.ID, SessionName: "worker", ContinuationEpoch: "1"})
	if err := enqueueQueuedNudgeWithStore(dir, beads.NudgesStore{Store: store}, item); err != nil {
		t.Fatal(err)
	}
	if landed, err := poll("queued nudge on the empty composer"); landed || !errors.Is(err, runtime.ErrNudgePasteUnseen) {
		t.Fatalf("empty composer: landed=%t err=%v; want an unseen-paste hold", landed, err)
	}
	heldBy := time.Now()
	if hold := option("@gc-nudge-held"); !strings.HasPrefix(hold, "own_paste:") {
		t.Fatalf("hold age mark = %q", hold)
	}

	if tc == "never shown" {
		// The lost paste: past the limit, the mark is retired and the queue flows.
		setControl("")
		select {
		case <-time.After(time.Until(heldBy.Add(cfg.NudgeUnseenPasteAge + 500*time.Millisecond))):
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
		if landed, err := poll("queued nudge after the limit"); !landed || err != nil {
			t.Fatalf("after the limit: landed=%t err=%v; want the mark retired and the nudge delivered", landed, err)
		}
		pane("after the limit")
		got := submits()
		if len(got) != 1 || !strings.Contains(got[0], item.Message) || strings.Contains(got[0], lateInlinePaste) {
			t.Fatalf("terminal took %q; want the queued nudge once and never the lost paste", got)
		}
		if option("@gc-nudge-held") != "" {
			t.Fatalf("hold age mark left behind: %q", option("@gc-nudge-held"))
		}
		return
	}

	// Step 5: the paste shows, broken into rows, older than the recovery age.
	setControl("")
	waitNudgeProofPane(t, func() string { return pane("") }, "Run gc hook --claim now")
	pane("late paste shown")

	// Step 6: the queued nudge again.
	landed, err := poll("queued nudge with the late paste shown")
	if tc == "shown changed" {
		if landed || !errors.Is(err, runtime.ErrNudgeDraftUnowned) || errors.Is(err, runtime.ErrNudgePasteUnseen) {
			t.Fatalf("changed late paste: landed=%t err=%v; want a draft hold", landed, err)
		}
		if _, err := poll("queued nudge behind the changed paste"); !errors.Is(err, runtime.ErrNudgeDraftUnowned) {
			t.Fatalf("changed late paste, next pass: %v", err)
		}
		status, err := readNudgeStatus(dir, target, time.Now(), clock.Real{})
		if err != nil {
			t.Fatal(err)
		}
		if status.DraftHold == nil || status.DraftHold.PasteUnseen || status.DraftHold.NotifiedAt.IsZero() || len(status.Pending) != 1 {
			t.Fatalf("changed late paste: status hold=%+v pending=%d", status.DraftHold, len(status.Pending))
		}
		got := notices()
		if len(got) != 1 || !strings.Contains(got[0], "waiting on preserved composer input") {
			t.Fatalf("notices = %q; want the one draft notice", got)
		}
		if texts := submits(); len(texts) != 0 || !strings.Contains(pane("held"), "(edited by hand)") {
			t.Fatalf("changed late paste was submitted: %q", texts)
		}
		return
	}
	if !landed || err != nil {
		t.Fatalf("late paste shown: landed=%t err=%v; want it recovered and the queued nudge delivered", landed, err)
	}
	pane("after recovery")
	got := submits()
	if len(got) != 2 || got[0] != lateInlinePaste || !strings.Contains(got[1], item.Message) {
		t.Fatalf("terminal took %q; want the late paste once, then the queued nudge", got)
	}
	status, err := readNudgeStatus(dir, target, time.Now(), clock.Real{})
	if err != nil {
		t.Fatal(err)
	}
	if status.DraftHold != nil || len(status.Pending)+len(status.InFlight)+len(status.Dead) != 0 {
		t.Fatalf("queue after recovery: hold=%+v pending=%d in_flight=%d dead=%d", status.DraftHold, len(status.Pending), len(status.InFlight), len(status.Dead))
	}
	t.Logf("notices: %q", notices())
}
