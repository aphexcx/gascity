package tmux

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/stretchr/testify/require"
)

type pasteFrame struct {
	Name, Message, Frame string
}

func capturedPasteFrames(t *testing.T) []pasteFrame {
	t.Helper()
	data, err := os.ReadFile("testdata/claude-2.1.309-composer.json")
	require.NoError(t, err)
	var frames []pasteFrame
	require.NoError(t, json.Unmarshal(data, &frames))
	require.Len(t, frames, 11)
	return frames
}

func framedPaste(rows []string) string {
	return "────\n❯ " + strings.Join(rows, "\n  ") + "\n────"
}

// The executor supplies the active command and the real composer capture on
// both ordinary and ownership-checked reads. The recovery pane owns the keys.
func setupPasteFrame(t *testing.T, frame string, width, height int, command string) (*Tmux, *recoveryPane, string) {
	t.Helper()
	tm, p := newRecoveryPane(t)
	p.width = width
	draft := readNudgeComposer(frame, DefaultReadyPromptPrefix, true).draft
	require.NotEmpty(t, draft)
	tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
		if slices.Contains(args, "#{pane_width}\t#{pane_height}\t#{alternate_on}\t#{pane_current_command}") {
			return fmt.Sprintf("%d\t%d\t1\t%s\n%s", width, height, command, frame), nil
		}
		out, err := p.exec(args)
		if err == nil && p.draft == draft && out == p.render() {
			return frame, nil
		}
		return out, err
	}}
	return tm, p, draft
}

func TestNudgeOwnedPasteFrames(t *testing.T) {
	frames := capturedPasteFrames(t)
	for _, sample := range frames {
		t.Run(sample.Name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p, draft := setupPasteFrame(t, sample.Frame, 80, 24, "2.1.309")
				p.afterEnter = func() {
					_, owned := ownedPasteShape(p.options[nudgeDraftPayloadOption], p.options[nudgeDraftShapeOption], draft)
					require.True(t, owned, "rendering recorded before Enter")
					require.True(t, strings.HasSuffix(p.options[nudgeDraftShapeOption], ":"+runtime.NudgePayloadDigest(draft)))
				}
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), sample.Message, p.paste(draft))
				require.NoError(t, err)
				require.Equal(t, runtime.NudgeSubmitConfirmed, d.Submit)
				require.Equal(t, 1, p.enters)
			})
		})
	}
	sample := frames[2]
	t.Run("tab at a soft wrap", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			soft := frames[4]
			message := strings.Replace(soft.Message, "   ", "\t", 1)
			tm, p, draft := setupPasteFrame(t, soft.Frame, 80, 24, "2.1.332")
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(draft))
			require.NoError(t, err)
			require.Equal(t, runtime.NudgeSubmitConfirmed, d.Submit)
			require.Equal(t, 1, p.enters)
		})
	})
	rows := strings.Split(readNudgeComposer(sample.Frame, DefaultReadyPromptPrefix, true).draft, "\n")
	for _, guard := range []string{"under cap", "submitted lines", "edited", "attached", "mark cleared", "attached mark", "already typing", "unknown version", "wrong first row", "extra blank row", "head indentation"} {
		t.Run(guard, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				message, frame, version := sample.Message, sample.Frame, "2.1.309"
				switch guard {
				case "under cap":
					frame = framedPaste(rows[1:])
				case "submitted lines":
					message = "earlier line\n" + message
				case "edited":
					frame = strings.Replace(frame, "sample010", "sample099", 1)
				case "unknown version":
					version = "2.1.310"
				case "wrong first row":
					var pairs []string
					for i := 0; i < 8; i++ {
						pairs = append(pairs, strings.Repeat(string(rune('a'+i)), 49)+" final")
					}
					message = strings.Join(pairs, " ")
					frame = framedPaste(append([]string{"final"}, pairs[2:]...))
				case "extra blank row":
					frame = framedPaste(append([]string{""}, rows...))
				case "head indentation":
					frame = framedPaste(append([]string{" " + rows[0]}, rows[1:]...))
				}
				tm, p, draft := setupPasteFrame(t, frame, 80, 24, version)
				p.attached = guard == "attached"
				if guard == "already typing" {
					p.draft = "another draft"
				}
				d, _ := tm.nudgeSessionDeliveryWith(t.Name(), message, func(_, text string, _ time.Duration) (int, error) {
					p.draft = draft
					switch guard {
					case "mark cleared":
						p.options[nudgeDraftPayloadOption] = ""
					case "attached mark":
						p.options[nudgeDraftPayloadOption] = "attached:" + runtime.NudgePayloadDigest(message)
					}
					return len(text), nil
				})
				require.NotEqual(t, runtime.NudgeSubmitConfirmed, d.Submit)
				require.Zero(t, p.enters)
				require.False(t, strings.HasSuffix(p.options[nudgeDraftShapeOption], ":"+runtime.NudgePayloadDigest(draft)))
			})
		})
	}
}

func TestNudgeOwnedPasteTailRecovery(t *testing.T) {
	sample := capturedPasteFrames(t)[2]
	for _, scenario := range []string{"same delivery", "earlier delivery", "late rendering", "unrecognized"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				frame := sample.Frame
				if scenario == "unrecognized" {
					frame = strings.Replace(frame, "sample010", "sample099", 1)
				}
				tm, p, draft := setupPasteFrame(t, frame, 80, 24, "2.1.309")
				p.loseEnter = true
				id := ""
				if scenario == "same delivery" {
					id = "first"
				}
				paste := p.paste(draft)
				if scenario == "late rendering" {
					// Initially the renderer has shown only a fragment. The
					// original paste lands in full before the retry reads it.
					paste = p.paste("fragment")
				}
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), sample.Message, id, paste)
				require.NoError(t, err)
				require.Equal(t, runtime.NudgeSubmitNotSubmitted, d.Submit)
				if scenario == "late rendering" {
					require.True(t, strings.HasSuffix(p.options[nudgeDraftShapeOption], ":"))
					p.draft = draft
					d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), sample.Message, id, func(string, string, time.Duration) (int, error) {
						t.Fatal("retry pasted the late rendering again")
						return 0, nil
					})
					require.NoError(t, err)
					require.Equal(t, runtime.NudgeSubmitNotSubmitted, d.Submit)
					require.True(t, strings.HasSuffix(p.options[nudgeDraftShapeOption], ":"+runtime.NudgePayloadDigest(draft)))
				}
				require.Equal(t, draft, p.draft)
				p.loseEnter = false
				if scenario == "same delivery" {
					d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), sample.Message, "first", func(string, string, time.Duration) (int, error) {
						t.Fatal("retry pasted again")
						return 0, nil
					})
					require.NoError(t, err)
					require.Equal(t, runtime.NudgeSubmitConfirmed, d.Submit)
					require.Equal(t, []string{draft}, p.submitted)
					return
				}
				p.agePaste(t, tm.cfg.NudgeOwnPasteAge+time.Minute)
				p.afterEnter = func() { p.busy = false; p.afterEnter = nil }
				_, err = tm.nudgeSessionDeliveryWith(t.Name(), "second", p.paste(""))
				if scenario == "unrecognized" {
					require.ErrorIs(t, err, ErrNudgeDraftDeferred)
					require.Zero(t, p.enters)
					return
				}
				require.NoError(t, err)
				require.Equal(t, []string{draft, "second"}, p.submitted)
			})
		})
	}
}

// A pinned renderer oracle supplies the untrimmed lengths of the independently
// wrapped rows (Bun.wrapAnsi with hard=true and trim=false). Rebuild the text
// from the seed so that hard breaks, spaces and the exact tail are observable.
func TestNudgeOwnedPasteTailClass(t *testing.T) {
	t.Run("Unicode cells and graphemes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			wide := strings.Repeat("界", 17)
			message := strings.TrimSpace(strings.Repeat("cafe\u0301 — 測定 👩‍🔬 "+wide+" 🪴 ", 4))
			frame := framedPaste([]string{"🪴 café — 測定 👩‍🔬", wide, "🪴"})
			tm, p, draft := setupPasteFrame(t, frame, 40, 16, "2.1.309")
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(draft))
			require.NoError(t, err)
			require.Equal(t, runtime.NudgeSubmitConfirmed, d.Submit)
			require.Equal(t, 1, p.enters)
		})
	})
	data, err := os.ReadFile("testdata/claude-wrap-lengths.txt")
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 121)
	for i, line := range lines {
		width, capRows := 40+i, 3+i%10
		var payload strings.Builder
		for j := 0; payload.Len() < (capRows+2)*width; j++ {
			if j > 0 {
				payload.WriteString(strings.Repeat(" ", 1+(i+j)%4))
			}
			payload.WriteString(strings.Repeat(string(rune('a'+j%26)), 1+(i*17+j*31)%120))
		}
		message := payload.String()
		var rows []string
		offset := 0
		for _, field := range strings.Fields(line) {
			n, err := strconv.Atoi(field)
			require.NoError(t, err)
			rows = append(rows, strings.Trim(message[offset:offset+n], " "))
			offset += n
		}
		require.Equal(t, len(message), offset)
		require.Greater(t, len(rows), capRows)
		for _, owned := range []bool{true, false} {
			t.Run(fmt.Sprintf("width%d/cap%d/owned%t", width, capRows, owned), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tail := slices.Clone(rows[len(rows)-capRows:])
					if !owned {
						tail[len(tail)-1] += "!"
					}
					tm, p, draft := setupPasteFrame(t, framedPaste(tail), width, (capRows+5)*2, "2.1.309")
					d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(draft))
					require.NoError(t, err)
					if owned {
						require.Equal(t, runtime.NudgeSubmitConfirmed, d.Submit)
						require.Equal(t, 1, p.enters)
					} else {
						require.Zero(t, p.enters)
					}
				})
			})
		}
	}
}
