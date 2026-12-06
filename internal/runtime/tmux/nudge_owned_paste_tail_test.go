package tmux

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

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
	samples := capturedPasteFrames(t)
	sample := samples[2]
	tail := readNudgeComposer(sample.Frame, DefaultReadyPromptPrefix, true).rows
	// Bun 1.4.4 hard-wraps the column68 fixture into these four rows at
	// 36 input cells. At a 16-row pane height only the last three fit.
	narrow := []string{
		"alpha beta gamma delta alpha beta", "gamma delta alpha beta gamma delta",
		"Traverse the numbered samples and", "describe their order. zzzzzzzzzz",
	}
	wide := strings.Repeat("界", 17)
	unicodeRows := []string{"café — 測定 😊", wide, "🪴 café — 測定 😊", wide, "🪴 café — 測定 😊", wide, "🪴 café — 測定 😊", wide, "🪴"}
	unicodePaste := pasteFrame{Message: strings.TrimSpace(strings.Repeat("cafe\u0301 — 測定 😊 "+wide+" 🪴 ", 4)), Frame: framedPaste(unicodeRows[6:])}
	for _, view := range []struct {
		name                        string
		sample                      pasteFrame
		rows                        []string
		initialWidth, initialHeight int
		width, height               int
	}{
		{"clipped to clipped", sample, tail[1:], 80, 24, 80, 22},
		{"clipped to full", sample, []string{sample.Message}, 80, 24, 700, 24},
		{"full to clipped", samples[4], narrow[1:], 80, 24, 40, 16},
		{"full to full", samples[4], narrow, 80, 24, 40, 24},
		{"normalized clipped to full", unicodePaste, unicodeRows, 40, 16, 40, 50},
	} {
		for _, resume := range []bool{false, true} {
			for _, busy := range []bool{false, true} {
				t.Run(fmt.Sprintf("resize after swallowed Enter/%s/resume%t/busy%t", view.name, resume, busy), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						sample := view.sample
						tm, p, draft := setupPasteFrame(t, sample.Frame, view.initialWidth, view.initialHeight, "2.1.309")
						p.loseEnter = true
						paste := p.paste(draft)
						if resume {
							d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), sample.Message, "first", paste)
							require.NoError(t, err)
							require.Equal(t, runtime.NudgeSubmitNotSubmitted, d.Submit)
							p.enters = 0
							paste = func(string, string, time.Duration) (int, error) {
								t.Fatal("retry pasted again")
								return 0, nil
							}
						}
						frame := framedPaste(view.rows)
						resized := readNudgeComposer(frame, DefaultReadyPromptPrefix, true).draft
						run := tm.exec.(*fakeExecutor).fn
						tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
							if p.draft == resized && slices.Contains(args, "#{pane_width}\t#{pane_height}\t#{alternate_on}\t#{pane_current_command}") {
								return fmt.Sprintf("%d\t%d\t1\t2.1.309\n%s", view.width, view.height, frame), nil
							}
							out, err := run(args)
							if p.enters > 0 && p.draft == draft {
								p.draft, p.busy, p.width = resized, busy, view.width
							}
							return out, err
						}}
						d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), sample.Message, "first", paste)
						require.NoError(t, err)
						require.Equal(t, runtime.NudgeSubmitNotSubmitted, d.Submit)
						require.Empty(t, p.submitted)
						if busy {
							require.Equal(t, 1, p.enters, "changed rows must not authorize a proof retry")
						}
						require.Equal(t, runtime.NudgePayloadDigest(sample.Message), p.options[nudgeDraftPayloadOption])
						require.True(t, strings.HasSuffix(p.options[nudgeDraftShapeOption], ":"+runtime.NudgePayloadDigest(resized)))
					})
				})
			}
		}
	}
	for _, scenario := range []string{"same delivery", "earlier delivery", "late rendering", "retry record failure", "unrecognized"} {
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
				late := scenario == "late rendering" || scenario == "retry record failure"
				if late {
					// Initially the renderer has shown only a fragment. The
					// original paste lands in full before the retry reads it.
					paste = p.paste("fragment")
				}
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), sample.Message, id, paste)
				require.NoError(t, err)
				require.Equal(t, runtime.NudgeSubmitNotSubmitted, d.Submit)
				if late {
					require.True(t, strings.HasSuffix(p.options[nudgeDraftShapeOption], ":"))
					p.draft = draft
					writeErr := errors.New("record unavailable")
					if scenario == "retry record failure" {
						run := tm.exec.(*fakeExecutor).fn
						tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
							if slices.Contains(args, "if-shell") && strings.Contains(args[len(args)-2], " "+nudgeDraftShapeOption+" ") {
								return "", writeErr
							}
							return run(args)
						}}
					}
					d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), sample.Message, id, func(string, string, time.Duration) (int, error) {
						t.Fatal("retry pasted the late rendering again")
						return 0, nil
					})
					if scenario == "retry record failure" {
						require.ErrorIs(t, err, ErrNudgeDraftDeferred)
						require.ErrorIs(t, err, writeErr)
						require.Zero(t, p.enters)
						require.Equal(t, draft, p.draft)
						return
					}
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
	t.Run("pinned Bun 1.4.4 scalar widths", func(t *testing.T) {
		// One byte per code point in ascending order. The oracle uses
		// Bun.stringWidth(String.fromCodePoint(cp)) for L/N/P/S and space,
		// zero elsewhere. This also catches Unicode table upgrades in Go.
		widths := make([]byte, utf8.MaxRune+1)
		for i := range widths {
			widths[i] = byte(claudeCellWidth(rune(i)))
		}
		// Both versions of the standard library's Unicode category tables
		// were swept against the same Bun executable.
		require.Contains(t, []string{
			"68ae74d2f0724896975dec51b8202c400f1a573e876851b9723bc8d0389a84b1", // Go 1.26.6
			"2593c2c676e700721eff425ad51b901d0600a1e5976a2ccab5b1c052da954f12", // Go 1.27.3
		}, fmt.Sprintf("%x", sha256.Sum256(widths)))
	})
	t.Run("renderer widths cannot authorize a false tail", func(t *testing.T) {
		// At 36 input cells Bun fits all 39 dashes in two rows. Counting
		// each as four cells would make this fragment look like the last
		// three of five rows. Regional indicators also differ in isolation.
		for _, glyph := range []string{"⸻", "⸺", "🇬"} {
			t.Run(glyph, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					n := map[string]int{"⸻": 9, "⸺": 12, "🇬": 18}[glyph]
					message := strings.Repeat(glyph, 4*n+3)
					frame := framedPaste([]string{strings.Repeat(glyph, n), strings.Repeat(glyph, n), strings.Repeat(glyph, 3)})
					tm, p, draft := setupPasteFrame(t, frame, 40, 16, "2.1.309")
					_, _ = tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(draft))
					require.Zero(t, p.enters)
				})
			})
		}
	})
	t.Run("Unicode cells and graphemes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			wide := strings.Repeat("界", 17)
			message := strings.TrimSpace(strings.Repeat("cafe\u0301 — 測定 😊 "+wide+" 🪴 ", 4))
			frame := framedPaste([]string{"🪴 café — 測定 😊", wide, "🪴"})
			tm, p, draft := setupPasteFrame(t, frame, 40, 16, "2.1.309")
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(draft))
			require.NoError(t, err)
			require.Equal(t, runtime.NudgeSubmitConfirmed, d.Submit)
			require.Equal(t, 1, p.enters)
		})
	})
	t.Run("unmeasured joined glyph", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			wide := strings.Repeat("界", 17)
			message := strings.TrimSpace(strings.Repeat("café — 測定 👩‍🔬 "+wide+" 🪴 ", 4))
			frame := framedPaste([]string{"🪴 café — 測定 👩‍🔬", wide, "🪴"})
			tm, p, draft := setupPasteFrame(t, frame, 40, 16, "2.1.309")
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(draft))
			require.NoError(t, err)
			require.Equal(t, runtime.NudgeSubmitNotSubmitted, d.Submit)
			require.Zero(t, p.enters)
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
