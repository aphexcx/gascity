package tmux

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		want    bool
	}{
		{name: "nothing runs", fixture: "idle", want: true},
		{name: "a background agent counts under the footer", fixture: "background-agent", want: true},
		{name: "a status line refreshes", fixture: "refreshing-status-line", want: true},
		{name: "a turn runs", fixture: "turn"},
		{name: "a turn runs beside a background agent", fixture: "turn-and-background-agent"},
		{name: "the turn's stop hook runs", fixture: "stop-hook"},
		{name: "somebody writes", fixture: "background-agent-typed-draft"},
		{name: "gc's own paste waits for its submit", fixture: "background-agent-typed-draft", mark: payload, want: true},
		{name: "a client was attached since gc's paste", fixture: "background-agent-typed-draft", mark: "attached:" + payload},
		{
			name: "the transcript quotes a running turn",
			pane: strings.Join([]string{"⏺ The pane said ✶ Stewing… (2m 3s · esc to interrupt)", "", "✻ Worked for 3s", "", rule, "❯ ", rule, claudeIdleFooter}, "\n"),
			want: true,
		},
		{name: "no input line on screen", pane: "❯ an earlier prompt\n⏺ Done."},
		{name: "a permission prompt", pane: strings.Join([]string{rule, "Bash command", "", "  rm -f notes.txt", "", "Do you want to proceed?", "❯ 1. Yes", "  2. No", "", "Esc to cancel · Tab to amend"}, "\n")},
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
			got, err := tm.InputAtRest("seat")
			if err != nil {
				t.Fatalf("InputAtRest: %v", err)
			}
			if got != tc.want {
				t.Fatalf("InputAtRest = %t, want %t", got, tc.want)
			}
		})
	}
	t.Run("another provider", func(t *testing.T) {
		tm := inputRestTmux(func([]string) (string, error) { return "GC_PROVIDER=codex", nil })
		if rest, err := tm.InputAtRest("seat"); rest || !errors.Is(err, runtime.ErrInteractionUnsupported) {
			t.Fatalf("InputAtRest = %t, %v, want false and ErrInteractionUnsupported", rest, err)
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
		if rest, err := tm.InputAtRest("seat"); rest || !errors.Is(err, unread) {
			t.Fatalf("InputAtRest = %t, %v, want false and the read's error", rest, err)
		}
	})
}

func inputRestTmux(answer func(args []string) (string, error)) *Tmux {
	tm := NewTmuxWithConfig(DefaultConfig())
	tm.exec = &fakeExecutor{fn: answer}
	return tm
}
