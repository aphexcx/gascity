//go:build integration

package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/stretchr/testify/require"
)

type viewportTrace struct {
	realExecutor
	visibleRows, enters int
}

func (v *viewportTrace) executeCtx(ctx context.Context, args []string) (string, error) {
	out, err := v.realExecutor.executeCtx(ctx, args)
	if slices.Contains(args, "capture-pane") && !slices.Contains(args, "display-message") {
		r := readNudgeComposer(out, DefaultReadyPromptPrefix, true)
		if r.draft != "" {
			v.visibleRows = max(v.visibleRows, len(r.rows))
		}
	}
	if slices.Contains(args, "if-shell") && strings.HasSuffix(args[len(args)-2], " Enter") {
		v.enters++
	}
	return out, err
}

func TestNudgeLiveClaudeOwnedPasteViewport(t *testing.T) {
	project := os.Getenv("GC_TEST_LIVE_CLAUDE_DIR")
	if project == "" {
		t.Skip("set GC_TEST_LIVE_CLAUDE_DIR to a trusted scratch project for the real Claude Code input")
	}
	samples := capturedPasteFrames(t)
	bannerVersion := regexp.MustCompile(`Claude Code v([^[:space:]]+)`)
	for _, test := range []struct {
		name         string
		message      string
		height, rows int
	}{
		{"tail20", samples[2].Message, 20, 5},
		{"tail24", samples[2].Message, 24, 7},
		{"tail28", samples[2].Message, 28, 9},
		{"spaces24", samples[4].Message, 24, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			const settings = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"cd \"$GC_TEST_HOOK_DIR\" && f=$(mktemp turn.XXXXXXXX) && cat > \"$f\" && mv \"$f\" \"$f.json\""}]}]}}`
			require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.json"), []byte(settings), 0o600))
			cfg := DefaultConfig()
			cfg.SocketName = privateSocketName("viewport")
			tm := NewTmuxWithConfig(cfg)
			trace := &viewportTrace{}
			tm.exec = trace
			const session = "scratch"
			const command = `exec env -u NO_COLOR claude --model haiku --tools '' --strict-mcp-config --setting-sources '' --settings "$GC_TEST_HOOK_DIR/settings.json"`
			_, err := tm.run("new-session", "-d", "-s", session, "-c", project, "-x", "80", "-y", strconv.Itoa(test.height),
				"-e", "GC_PROVIDER=claude", "-e", sessionReadyPromptEnvKey+"="+DefaultReadyPromptPrefix, "-e", "GC_TEST_HOOK_DIR="+dir, command)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, tm.KillServer()) })
			require.Eventually(t, func() bool {
				ready, err := tm.snapshotPaneIdleWithPrefix(session, DefaultReadyPromptPrefix)
				return err == nil && ready
			}, 30*time.Second, 100*time.Millisecond)
			welcome, err := tm.CapturePane(session, test.height)
			require.NoError(t, err)
			version := bannerVersion.FindStringSubmatch(welcome)
			if len(version) != 2 || version[1] != measuredClaudeVersion {
				t.Skipf("startup banner %q, viewport measured on %s", version, measuredClaudeVersion)
			}
			t.Logf("running Claude Code %s", version[1])
			d, err := tm.nudgeSessionDelivery(session, test.message)
			if !errors.Is(err, ErrNudgeSubmitDeliveredUnobserved) {
				require.NoError(t, err)
			}
			require.Equal(t, runtime.NudgeSubmitConfirmed, d.Submit)
			require.Equal(t, test.rows, trace.visibleRows)
			require.Equal(t, 1, trace.enters)
			records := func() []string {
				files, err := filepath.Glob(filepath.Join(dir, "turn.*.json"))
				require.NoError(t, err)
				return files
			}
			require.Eventually(t, func() bool { return len(records()) > 0 }, 30*time.Second, 100*time.Millisecond)
			require.Never(t, func() bool { return len(records()) > 1 }, time.Second, 100*time.Millisecond)
			files := records()
			require.Len(t, files, 1)
			raw, err := os.ReadFile(files[0])
			require.NoError(t, err)
			var turn struct{ Prompt string }
			require.NoError(t, json.Unmarshal(raw, &turn))
			require.Equal(t, test.message, turn.Prompt)
			t.Logf("80x%d: %d input rows, one Enter and one complete UserPromptSubmit", test.height, trace.visibleRows)
		})
	}
}
