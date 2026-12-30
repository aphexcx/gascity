package tmux

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// The screens are captured from Claude Code 2.1.358 in a pane of 120 by 40
// (gf-ha4ov). In the two at rest that go on drawing, a background agent's row
// counts its seconds, or a status line refreshes: tmux's activity stamp was
// never older than two seconds there, for as long as they were watched.
func TestInputAtRest(t *testing.T) {
	const payload = "0123456789abcdef"
	rule := strings.Repeat("─", 40)
	for _, tc := range []struct {
		name    string
		fixture string // testdata/claude-rest/2.1.358-<fixture>.ansi
		pane    string
		mark    string // the payload mark of gc's own paste
		want    runtime.InputState
	}{
		{name: "nothing runs", fixture: "idle", want: runtime.InputAtRest},
		{name: "a background agent counts under the footer", fixture: "background-agent", want: runtime.InputAtRest},
		{name: "a status line refreshes", fixture: "refreshing-status-line", want: runtime.InputAtRest},
		{name: "a turn runs", fixture: "turn", want: runtime.InputTurnRuns},
		{name: "a turn runs beside a background agent", fixture: "turn-and-background-agent", want: runtime.InputTurnRuns},
		{name: "the turn's stop hook runs", fixture: "stop-hook", want: runtime.InputStopHooksRun},
		{name: "two stop hooks run", fixture: "two-stop-hooks", want: runtime.InputStopHooksRun},
		{name: "an agent, a shell and a monitor run for more than a minute", fixture: "three-background-tasks", want: runtime.InputAtRest},
		{name: "the survey stands over a boxed line", pane: feedbackSurveySessionFixture, want: runtime.InputAtRest},
		{name: "the memory survey stands over a boxed line", pane: feedbackSurveyMemoryFixture, want: runtime.InputAtRest},
		{name: "somebody writes in a boxed line", pane: strings.Replace(feedbackSurveySessionFixture, "│ ❯             ", "│ ❯ half a thought", 1), want: runtime.InputHoldsText},
		{name: "somebody writes", fixture: "background-agent-typed-draft", want: runtime.InputHoldsText},
		{name: "gc's own paste waits for its submit", fixture: "background-agent-typed-draft", mark: payload, want: runtime.InputHoldsOwnPaste},
		{name: "a client was attached since gc's paste", fixture: "background-agent-typed-draft", mark: "attached:" + payload, want: runtime.InputHoldsText},
		{
			name: "the transcript quotes a running turn",
			pane: strings.Join([]string{"⏺ The pane said ✶ Stewing… (2m 3s · esc to interrupt)", "", "✻ Worked for 3s", "", rule, "❯ ", rule, claudeIdleFooter}, "\n"),
			want: runtime.InputAtRest,
		},
		{name: "no input line on screen", pane: "❯ an earlier prompt\n⏺ Done.", want: runtime.InputNotShown},
		{name: "a permission prompt", pane: strings.Join([]string{rule, "Bash command", "", "  rm -f notes.txt", "", "Do you want to proceed?", "❯ 1. Yes", "  2. No", "", "Esc to cancel · Tab to amend"}, "\n"), want: runtime.InputPermissionPrompt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pane := tc.pane
			if tc.fixture != "" {
				data, err := os.ReadFile(filepath.Join("testdata", "claude-rest", "2.1.358-"+tc.fixture+".ansi"))
				if err != nil {
					t.Fatal(err)
				}
				pane = string(data)
			}
			tm := inputRestTmux(func(args []string) (string, error) {
				command := strings.Join(args, " ")
				switch {
				case strings.Contains(command, "capture-pane"):
					return pane, nil
				case strings.Contains(command, "show-environment") && strings.Contains(command, "GC_PROVIDER"):
					return "GC_PROVIDER=claude", nil
				case strings.Contains(command, nudgeDraftPayloadOption):
					return tc.mark, nil
				case strings.Contains(command, "list-panes"):
					return "%0\t2.1.358\t4242", nil
				}
				return "", nil
			})
			got, err := tm.InputState("seat")
			if err != nil {
				t.Fatalf("InputState: %v", err)
			}
			if got != tc.want {
				t.Fatalf("InputState = %d, want %d", got, tc.want)
			}
		})
	}
	t.Run("another provider", func(t *testing.T) {
		tm := inputRestTmux(func([]string) (string, error) { return "GC_PROVIDER=codex", nil })
		if state, err := tm.InputState("seat"); state != runtime.InputNotShown || !errors.Is(err, runtime.ErrInteractionUnsupported) {
			t.Fatalf("InputState = %d, %v, want InputNotShown and ErrInteractionUnsupported", state, err)
		}
	})
	t.Run("a pane that cannot be read is no pane at rest", func(t *testing.T) {
		unread := errors.New("the server is busy")
		tm := inputRestTmux(func(args []string) (string, error) {
			if strings.Contains(strings.Join(args, " "), "capture-pane") {
				return "", unread
			}
			return "GC_PROVIDER=claude", nil
		})
		if state, err := tm.InputState("seat"); state != runtime.InputNotShown || !errors.Is(err, unread) {
			t.Fatalf("InputState = %d, %v, want InputNotShown and the read's error", state, err)
		}
	})
}

func inputRestTmux(answer func(args []string) (string, error)) *Tmux {
	tm := NewTmuxWithConfig(DefaultConfig())
	tm.exec = &fakeExecutor{fn: answer}
	return tm
}

// Two terminals on one session are as much a person as one is.
func TestObserveTerminal(t *testing.T) {
	made := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		attached string // tmux's answer
		created  string
		want     bool
		wantErr  bool
	}{
		"nobody":                  {attached: "seat|0", created: "1798617600"},
		"one terminal":            {attached: "seat|1", created: "1798617600", want: true},
		"two terminals":           {attached: "seat|2", created: "1798617600", want: true},
		"an answer cut short":     {attached: "seat|", created: "1798617600", wantErr: true},
		"another session answers": {attached: "seat-2|0", created: "1798617600", wantErr: true},
		"no answer":               {wantErr: true},
		"no time":                 {attached: "seat|0", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := NewProviderWithConfig(DefaultConfig())
			p.tm = inputRestTmux(func(args []string) (string, error) {
				answer := tc.attached
				if strings.Contains(strings.Join(args, " "), "session_created") {
					answer = tc.created
				}
				if answer == "" {
					return "", errors.New("the server is busy")
				}
				return answer, nil
			})
			got, err := p.ObserveTerminal("seat")
			if tc.wantErr {
				if !errors.Is(err, runtime.ErrRuntimeUnavailable) {
					t.Fatalf("ObserveTerminal = %+v, %v, want ErrRuntimeUnavailable", got, err)
				}
				return
			}
			if err != nil || got.Attached != tc.want || !got.CreatedAt.Equal(made) {
				t.Fatalf("ObserveTerminal = %+v, %v, want attached %v, made at %s", got, err, tc.want, made)
			}
		})
	}
}
