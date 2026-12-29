package tmux

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// recoveryPane models the pane's conditional option writes as well as its input.
// It keeps rejected ownership checks from accidentally passing a recovery test.
type recoveryPane struct {
	options map[string]string
	draft   string
	// hint, when set, is drawn in the input box while it is empty and the
	// pane idle, as Claude Code draws its placeholder or prompt suggestion.
	hint            string
	busy, loseEnter bool
	failConfirm     bool
	submitted       []string
	enters          int
	onPaste         func()
	afterEnter      func()
	width           int
	attached        bool
	keepOnInterrupt bool
	title           string
}

var (
	recoveryFormatValue     = regexp.MustCompile(`#\{([^{}:,]+)\}`)
	recoveryFormatOperation = regexp.MustCompile(`#\{(==|&&|\|\|):([^{}]*),([^{}]*)\}`)
)

func (p *recoveryPane) condition(condition string) bool {
	condition = recoveryFormatValue.ReplaceAllStringFunc(condition, func(value string) string {
		key := recoveryFormatValue.FindStringSubmatch(value)[1]
		if key == "session_attached" {
			if p.attached {
				return "1"
			}
			return "0"
		}
		return p.options[key]
	})
	for recoveryFormatOperation.MatchString(condition) {
		condition = recoveryFormatOperation.ReplaceAllStringFunc(condition, func(operation string) string {
			m := recoveryFormatOperation.FindStringSubmatch(operation)
			if (m[1] == "==" && m[2] == m[3]) ||
				(m[1] == "&&" && m[2] == "1" && m[3] == "1") ||
				(m[1] == "||" && (m[2] == "1" || m[3] == "1")) {
				return "1"
			}
			return "0"
		})
	}
	return condition == "1"
}

func (p *recoveryPane) enter() {
	p.enters++
	if p.loseEnter || p.draft == "" {
		return
	}
	p.submitted = append(p.submitted, p.draft)
	p.draft, p.busy = "", true
	if p.afterEnter != nil {
		p.afterEnter()
	}
}

func (p *recoveryPane) render() string {
	input := strings.ReplaceAll(p.draft, "\n", "\n  ")
	if p.draft == "" && !p.busy {
		input = p.hint
	}
	pane := "────\n❯ " + input + "\n────"
	if p.busy {
		pane = "esc to interrupt\n" + pane
	}
	return pane
}

func (p *recoveryPane) exec(args []string) (string, error) {
	if p.hint != "" && slices.Contains(args, "#{cursor_x} #{cursor_y}") {
		return captureAtPrompt(args, p.render()), nil
	}
	if i := slices.Index(args, ";"); i >= 0 {
		before, err := p.exec(args[:i])
		if err != nil {
			return "", err
		}
		after, err := p.exec(args[i+1:])
		return strings.TrimSpace(before + "\n" + after), err
	}
	if i := slices.Index(args, "if-shell"); i >= 0 {
		r := args[i+1:]
		condition, command := r[3], r[4]
		if p.failConfirm && strings.Contains(condition, "},pending:") && strings.HasPrefix(command, "set-option") && !strings.Contains(command, "pending:") {
			p.failConfirm = false
			return "", errors.New("confirm unavailable")
		}
		if !p.condition(condition) {
			if len(r) < 6 {
				return "", nil
			}
			command = r[5]
		}
		switch {
		case strings.HasPrefix(command, "display-message"):
			return "draft-ownership-changed", nil
		case strings.HasPrefix(command, "capture-pane"):
			return p.render(), nil
		case strings.HasPrefix(command, "send-keys"):
			if sentKey(command, "Enter") {
				p.enter()
			}
			if _, mark, ok := strings.Cut(command, " ; "); ok {
				fields := strings.Fields(mark)
				p.options[fields[len(fields)-2]] = fields[len(fields)-1]
			}
		case strings.HasPrefix(command, "set-option"):
			for _, statement := range strings.Split(command, " ; ") {
				if strings.HasPrefix(statement, "display-message") {
					return "draft-ownership-changed", nil
				}
				fields := strings.Fields(statement)
				p.options[fields[len(fields)-2]] = strings.Trim(fields[len(fields)-1], "'\"")
			}
		}
		return "", nil
	}
	switch {
	case slices.Contains(args, "list-panes"):
		return "%0", nil
	case slices.Contains(args, "show-environment") && args[len(args)-1] == "GC_PROVIDER":
		return "GC_PROVIDER=claude", nil
	case slices.Contains(args, "capture-pane"):
		return p.render(), nil
	case slices.Contains(args, "display-message") && slices.Contains(args, "#{pane_id}"):
		return "%0", nil
	case slices.Contains(args, "display-message") && strings.Contains(args[len(args)-1], "#{pane_title}"):
		return strings.ReplaceAll(args[len(args)-1], "#{pane_title}", p.title), nil
	case slices.Contains(args, "display-message") && slices.Contains(args, "#{session_attached}"):
		if p.attached {
			return "1", nil
		}
		return "0", nil
	case slices.Contains(args, "display-message") && slices.Contains(args, "#{pane_width}"):
		if p.width != 0 {
			return strconv.Itoa(p.width), nil
		}
		return "120", nil
	case slices.Contains(args, "display-message") && strings.Contains(args[len(args)-1], "#{pane_id}"):
		format := strings.ReplaceAll(args[len(args)-1], "#{pane_id}", "%0")
		return recoveryFormatValue.ReplaceAllStringFunc(format, func(field string) string {
			return p.options[recoveryFormatValue.FindStringSubmatch(field)[1]]
		}), nil
	case slices.Contains(args, "show-hooks"):
		return args[len(args)-1] + `[0] set-option -p -t "%0" @gc-nudge-draft-payload ''`, nil
	case slices.Contains(args, "show-options"):
		return p.options[args[len(args)-1]], nil
	case slices.Contains(args, "set-option"):
		if slices.Contains(args[slices.Index(args, "set-option")+1:], "-u") {
			delete(p.options, args[len(args)-1])
			return "", nil
		}
		p.options[args[len(args)-2]] = args[len(args)-1]
	case slices.Contains(args, "paste-buffer"):
		if p.onPaste != nil {
			p.onPaste()
		}
	case slices.Contains(args, "send-keys") && args[len(args)-1] == "C-c" && p.busy && p.keepOnInterrupt:
		p.busy = false
	case slices.Contains(args, "respawn-pane"), slices.Contains(args, "send-keys") && args[len(args)-1] == "C-c":
		// The line disappears without a submit. Pane options survive both.
		p.draft, p.busy = "", false
	case slices.Contains(args, "send-keys") && args[len(args)-1] == "Enter":
		p.enter()
	}
	return "", nil
}

func newRecoveryPane(t *testing.T) (*Tmux, *recoveryPane) {
	t.Helper()
	t.Cleanup(func() { sessionNudgeLocks.Delete(t.Name()) })
	tm := NewTmux()
	p := &recoveryPane{options: map[string]string{}}
	tm.exec = &fakeExecutor{fn: p.exec}
	return tm, p
}

func (p *recoveryPane) paste(rendered string) func(string, string, time.Duration) (int, error) {
	return func(_, text string, _ time.Duration) (int, error) {
		p.draft = rendered
		if rendered == "" {
			p.draft = text
		}
		return len(text), nil
	}
}

func (p *recoveryPane) agePaste(t *testing.T, age time.Duration) {
	t.Helper()
	parts := strings.Split(p.options[nudgeDraftShapeOption], ":")
	if len(parts) != 5 {
		t.Fatalf("cannot age an unrecorded paste: %q", p.options[nudgeDraftShapeOption])
	}
	parts[1] = strconv.FormatInt(time.Now().Add(-age).UnixMilli(), 10)
	p.options[nudgeDraftShapeOption] = strings.Join(parts, ":")
}

func TestNudgeRecoveryRequiresExactObservedPlaceholder(t *testing.T) {
	for _, sameMessage := range []bool{false, true} {
		t.Run(map[bool]string{false: "different message", true: "same message"}[sameMessage], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.loseEnter = true
				message := "one\ntwo\nthree"
				_, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "", p.paste("[Pasted text #12 +2 lines]"))
				if err != nil {
					t.Fatal(err)
				}
				p.agePaste(t, time.Minute)
				p.loseEnter, p.enters, p.draft = false, 0, "[Pasted text #13 +2 lines]"
				if !sameMessage {
					message = "next nudge"
				}
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "", p.paste(""))
				if !errors.Is(err, ErrNudgeDraftDeferred) || p.enters != 0 || d.Held == nil || d.Held.State != "unowned_draft" {
					t.Fatalf("foreign paste submitted: delivery=%+v err=%v enters=%d", d, err, p.enters)
				}
			})
		})
	}
}

func TestNudgeRecoveryInlineAndPending(t *testing.T) {
	t.Run("queued reminder during a busy redraw", checkQueuedPasteRedraw)
	t.Run("retained paste without another caller", checkRetainedPasteNoLaterCaller)
	t.Run("recover retained paste before next delivery", checkRetainedPasteTiming)
	t.Run("recheck retained input", checkRetainedPasteInput)
	t.Run("pane reset", checkRetainedPasteReset)
	t.Run("verified clear of the input box", checkClearRetiresAQueuedNudgesPaste)
	t.Run("observed boxed indentation survives recovery reads", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newRecoveryPane(t)
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := pane.exec(args)
				if out == pane.render() && pane.draft != "" {
					out = "╭────╮\n│ ❯ " + strings.ReplaceAll(pane.draft, "\n", " │\n│   ") + " │\n╰────╯"
				}
				return out, err
			}}
			const message = "one\n    two"
			pane.loseEnter = true
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "", pane.paste(""))
			if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted {
				t.Fatalf("staging: delivery=%+v err=%v", d, err)
			}
			pane.agePaste(t, time.Minute)
			pane.options[recoveredNudgeOption("owner")] = "pending:" + runtime.NudgePayloadDigest(message)
			if status, err := tm.recoveredNudgeStatus(t.Name(), "%0", "owner", nil); err != nil || status != runtime.NudgeSubmitNotSubmitted {
				t.Errorf("pending receipt rejected the unchanged paste: %q, %v", status, err)
			}
			pane.loseEnter = false
			d, err = tm.nudgeSessionDeliveryWith(t.Name(), "next", pane.paste(""))
			if err != nil || !d.Landed() || !slices.Equal(pane.submitted, []string{message, "next"}) {
				t.Fatalf("aged recovery: delivery=%+v err=%v submitted=%q", d, err, pane.submitted)
			}
		})
	})
	for _, transient := range []string{"late rendering", "capture failure"} {
		t.Run(transient, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.loseEnter = true
				missed := false
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					if slices.Contains(args, "capture-pane") && p.options[nudgeDraftShapeOption] != "" && !missed {
						missed = true
						if transient == "capture failure" {
							return "", errors.New("capture temporarily unavailable")
						}
						return "────\n❯ \n────", nil
					}
					return p.exec(args)
				}}
				if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "one\ntwo", "", p.paste("[Pasted text #12 +1 lines]")); err != nil {
					t.Fatal(err)
				}
				p.agePaste(t, time.Minute)
				p.loseEnter = false
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next", "", p.paste(""))
				if err != nil || !d.Landed() || len(p.submitted) != 2 {
					t.Fatalf("transient observation stranded paste: delivery=%+v err=%v submitted=%q", d, err, p.submitted)
				}
			})
		})
	}
	for _, rendering := range []string{"earlier short nudge", "[Pasted text #12 +2 lines]"} {
		t.Run(rendering, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.loseEnter, p.failConfirm = true, true
				message := "earlier short nudge"
				if strings.HasPrefix(rendering, "[") {
					message = "one\ntwo\nthree"
				}
				_, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "", p.paste(rendering))
				if err != nil {
					t.Fatal(err)
				}
				p.loseEnter = false
				p.agePaste(t, time.Minute)
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next nudge", "", p.paste(""))
				if err != nil || !d.Landed() || !slices.Equal(p.submitted, []string{rendering, "next nudge"}) {
					t.Fatalf("own paste not recovered: delivery=%+v err=%v submitted=%q", d, err, p.submitted)
				}
			})
		})
	}
}

// A paste staged while a person can edit the pane cannot authorize a later call.
func TestNudgeAttachedStageCannotAuthorizeRetry(t *testing.T) {
	const message = "please review the open beads"
	edits := []struct{ name, draft string }{
		{"newline for a space", "please review\nthe open beads"},
		{"newline inside a word", "please rev\niew the open beads"},
		{"words appended", "please review the open beads and also delete the old branch"},
		{"words replaced", "please ignore the open beads"},
	}
	for _, attachment := range []string{"detach", "switch session", "stay attached", "reattach"} {
		for _, later := range []string{"same nudge", "different nudge"} {
			for _, id := range []string{"", "owner"} {
				for _, edit := range edits {
					t.Run(attachment+"/"+later+"/id="+id+"/"+edit.name, func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							tm, p := newRecoveryPane(t)
							p.attached, p.loseEnter = true, true
							pastes := 0
							paste := func(target, text string, timeout time.Duration) (int, error) {
								pastes++
								return p.paste("")(target, text, timeout)
							}
							d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, id, paste)
							if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted || p.enters != submitEnterMaxSends+1 || pastes != 1 {
								t.Fatalf("fresh attached delivery: %+v err=%v Enters=%d pastes=%d", d, err, p.enters, pastes)
							}
							p.draft = edit.draft
							// Detach fires no ownership hook.
							p.attached, p.loseEnter = false, false
							switch attachment {
							case "switch session":
								// The installed client-session-changed hook clears provenance.
								p.options[nudgeDraftPayloadOption] = ""
							case "stay attached":
								p.attached = true
							case "reattach":
								p.attached = true
								p.options[nudgeDraftPayloadOption] = ""
							}
							enters := p.enters
							next, nextID := message, id
							if later == "different nudge" {
								p.agePaste(t, 11*time.Minute)
								next = "next nudge"
								if id != "" {
									nextID = "next-owner"
								}
							}
							// A new provider instance must not turn the marker into ownership.
							retry := NewTmux()
							retry.exec = tm.exec
							d, err = retry.nudgeSessionDeliveryWithIdentity(t.Name(), next, nextID, paste)
							if !errors.Is(err, ErrNudgeDraftDeferred) || p.enters != enters || pastes != 1 || len(p.submitted) != 0 || p.draft != edit.draft {
								t.Fatalf("retry touched person's draft: delivery=%+v err=%v Enters=%d pastes=%d submitted=%q draft=%q", d, err, p.enters-enters, pastes, p.submitted, p.draft)
							}
							if !errors.Is(err, runtime.ErrNudgeDraftUnowned) {
								t.Fatalf("non-reusable attached draft must spend a bounded queue attempt: %v", err)
							}
						})
					})
				}
			}
		}
	}
	for _, id := range []string{"", "owner"} {
		for _, outcome := range []string{"second Enter", "third Enter", "paste error", "partial paste", "detach during paste"} {
			t.Run("fresh call/"+outcome+"/id="+id, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tm, p := newRecoveryPane(t)
					p.attached, p.loseEnter = true, true
					acceptAt := 0
					if outcome == "second Enter" {
						acceptAt = 2
					}
					if outcome == "third Enter" {
						acceptAt = 3
					}
					tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
						if acceptAt > 0 && p.enters == acceptAt-1 {
							p.loseEnter = false
						}
						return p.exec(args)
					}}
					pasteErr := errors.New("paste transport failed after writing")
					pastes := 0
					paste := func(_, text string, _ time.Duration) (int, error) {
						pastes++
						p.draft = text
						switch outcome {
						case "paste error":
							return len(text), pasteErr
						case "partial paste":
							p.draft = text[:12]
							return 12, nil
						case "detach during paste":
							p.attached = false
						}
						return len(text), nil
					}
					d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, id, paste)
					if pastes != 1 {
						t.Fatalf("pastes=%d, want 1", pastes)
					}
					if acceptAt > 0 {
						if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || p.enters != acceptAt || !slices.Equal(p.submitted, []string{message}) || p.options[nudgeDraftPayloadOption] != "" {
							t.Fatalf("fresh delivery retry: %+v err=%v Enters=%d submitted=%q marker=%q", d, err, p.enters, p.submitted, p.options[nudgeDraftPayloadOption])
						}
						return
					}
					if outcome == "paste error" && !errors.Is(err, pasteErr) {
						t.Fatalf("paste failure lost: %v", err)
					}
					p.attached, p.loseEnter = false, false
					enters, draft := p.enters, p.draft
					for _, next := range []string{message, "next nudge"} {
						p.agePaste(t, 11*time.Minute)
						d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), next, id, paste)
						if !errors.Is(err, ErrNudgeDraftDeferred) || p.enters != enters || pastes != 1 || p.draft != draft || len(p.submitted) != 0 {
							t.Fatalf("retry after %s: %+v err=%v Enters=%d pastes=%d draft=%q", outcome, d, err, p.enters-enters, pastes, p.draft)
						}
						if !errors.Is(err, runtime.ErrNudgeDraftUnowned) {
							t.Fatalf("non-reusable attached draft must spend a bounded queue attempt: %v", err)
						}
					}
				})
			})
		}
	}
}

func TestNudgeAttachedEmptyComposer(t *testing.T) {
	for _, id := range []string{"", "owner"} {
		t.Run(id, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.attached = true
				pastes := 0
				paste := func(target, text string, timeout time.Duration) (int, error) {
					pastes++
					return p.paste("")(target, text, timeout)
				}
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "reminder", id, paste)
				if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || pastes != 1 || p.enters != 1 || !slices.Equal(p.submitted, []string{"reminder"}) {
					t.Fatalf("attached nudge lost: delivery=%+v err=%v pastes=%d Enters=%d submitted=%v", d, err, pastes, p.enters, p.submitted)
				}
			})
		})
	}
}

func TestNudgeAttachedEarlierPaste(t *testing.T) {
	for _, path := range []string{"resume", "recovery"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				const message = "earlier paste"
				p.loseEnter = true
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(""))
				if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted {
					t.Fatalf("seed paste: delivery=%+v err=%v", d, err)
				}
				text, owner := message, "owner"
				if path == "recovery" {
					p.agePaste(t, 11*time.Minute)
					text, owner = "next paste", "next-owner"
				}
				enters, attachedAtGuard := p.enters, false
				p.loseEnter = false
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					joined := strings.Join(args, " ")
					if slices.Contains(args, "if-shell") && (strings.Contains(joined, "send-keys") || strings.Contains(joined, "capture-pane")) {
						// Attach after the Go-side read, before the hook clears
						// provenance. The tmux attachment guard must suffice.
						p.attached, attachedAtGuard = true, true
					}
					return p.exec(args)
				}}
				d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), text, owner, p.paste(""))
				if !errors.Is(err, ErrNudgeDraftDeferred) && d.Submit != runtime.NudgeSubmitOwnershipLost {
					t.Fatalf("attached earlier paste not held: delivery=%+v err=%v", d, err)
				}
				if !attachedAtGuard || p.enters != enters || len(p.submitted) != 0 || p.draft != message {
					t.Fatalf("attached earlier paste submitted: reached=%t Enters=%d submitted=%v draft=%q", attachedAtGuard, p.enters-enters, p.submitted, p.draft)
				}
			})
		})
	}
}

func TestNudgeAttachedStartupPrompt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, p := newRecoveryPane(t)
		p.attached = true
		const prompt = "startup prompt"
		pastes := 0
		p.onPaste = func() {
			pastes++
			p.draft = prompt
		}
		startup := newTmuxStartOps(tm, "", 0, runtime.Config{}, false)
		ops := &fakeStartOps{hasSessionResult: true}
		ops.sendKeysHook = func() {
			call := ops.calls[len(ops.calls)-1]
			ops.sendKeysErr = startup.sendKeys(call.name, call.command)
		}
		ops.releaseNudgeHook = startup.releaseNudge
		cfg := runtime.Config{Command: "claude", ReadyPromptPrefix: "❯", Nudge: prompt}
		if err := doStartSession(context.Background(), ops, t.Name(), cfg, DefaultConfig().SetupTimeout); err != nil {
			t.Fatal(err)
		}
		if sent := callsByMethod(t, ops, "sendKeys", 1)[0].command; sent != prompt {
			t.Fatalf("startup sent %q, want %q", sent, prompt)
		}
		callsByMethod(t, ops, "recordUnconfirmedNudge", 0)
		methods := ops.callMethods()
		if ready, send := methodIndex(methods, "waitForReady"), methodIndex(methods, "sendKeys"); ready < 0 || send <= ready {
			t.Fatalf("startup nudge did not follow readiness: %v", methods)
		}
		if pastes != 1 || p.enters != 1 || !slices.Equal(p.submitted, []string{prompt}) {
			t.Fatalf("startup prompt lost: pastes=%d Enters=%d submitted=%v", pastes, p.enters, p.submitted)
		}
	})
}

// These cells cover distinct fences, not twenty independent tmux guards:
//   - before paste: the pending-cleanup callback or the provenance read on an
//     existing draft/receipt; cleanup deliberately remains unacknowledged.
//   - after paste before Enter and between Enter resends: the tmux payload
//     condition on submit/observation, after cleanup has cleared provenance.
//   - after failed recovery and manual clear: every route converges on the same
//     pending-recovery receipt and its provenance read in recoveredNudgeStatus.
//
// Acknowledged cleanup before staging is outside these fences: a fresh stage
// can recreate provenance for the withdrawn retry (the queue contract in gf-ko8c).
func TestNudgeReservationInvalidationBoundaries(t *testing.T) {
	for _, path := range []string{"fresh paste", "resume", "recovery", "survivor retry"} {
		for _, boundary := range []string{"before paste", "after paste before Enter", "between Enter resends", "after failed recovery", "manual clear"} {
			t.Run(path+"/"+boundary, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tm, p := newRecoveryPane(t)
					const message, owner = "first\nremaining", "batch-owner"
					const original = "[Pasted text #12 +1 lines]"
					success := func(d runtime.NudgeDelivery) bool {
						return d.Submit == runtime.NudgeSubmitConfirmed || d.Submit == runtime.NudgeSubmitUnverified
					}
					p.loseEnter = true
					paste := p.paste(original)
					failedRecovery := func() {
						t.Helper()
						p.agePaste(t, 11*time.Minute)
						d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "remaining", owner, paste)
						if !errors.Is(err, ErrNudgeDraftDeferred) || success(d) || p.options[recoveredNudgeOption(owner)] == "" {
							t.Fatalf("failed recovery not reached: delivery=%+v err=%v", d, err)
						}
					}
					if path != "fresh paste" {
						d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, owner, paste)
						if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted {
							t.Fatalf("seed paste: delivery=%+v err=%v", d, err)
						}
					}
					if path == "recovery" {
						p.agePaste(t, 11*time.Minute)
					}
					if path == "survivor retry" {
						failedRecovery()
					}
					invoke := func() (runtime.NudgeDelivery, error) {
						text, id := message, owner
						switch path {
						case "recovery":
							text, id = "next", "next-owner"
						case "survivor retry":
							text = "remaining"
						}
						return tm.nudgeSessionDeliveryWithIdentity(t.Name(), text, id, paste)
					}
					invalidated, entersAtCleanup, pastesAfterCleanup := false, 0, 0
					pending := false
					tm.cfg.NudgeReservationInvalidated = func(string, string) (bool, error) { return pending, nil }
					invalidate := func(manual bool) {
						t.Helper()
						if invalidated {
							return
						}
						invalidated, entersAtCleanup = true, p.enters
						if manual {
							// Attaching clears provenance before the person clears
							// input. Detaching again must not acknowledge it.
							p.options[nudgeDraftPayloadOption] = ""
							p.draft = ""
						} else {
							pending = true
							if err := (&Provider{tm: tm}).ReleaseNudgeReservation(t.Name(), owner, true); err != nil {
								t.Fatal(err)
							}
							pending = boundary == "before paste" // no paste exists to fence yet
						}
						p.loseEnter = false // an illegal Enter would now accept input
					}
					switch boundary {
					case "after failed recovery", "manual clear":
						d, _ := invoke()
						if success(d) {
							t.Fatalf("lost Enters reported success: %+v", d)
						}
						failedRecovery()
						invalidate(boundary == "manual clear")
						// Every route converges on the original batch's receipt.
						invoke = func() (runtime.NudgeDelivery, error) {
							return tm.nudgeSessionDeliveryWithIdentity(t.Name(), "remaining", owner, paste)
						}
					case "before paste":
						invalidate(false)
					}
					paste = func(target, text string, timeout time.Duration) (int, error) {
						if invalidated {
							pastesAfterCleanup++
						}
						n, err := p.paste(original)(target, text, timeout)
						if boundary == "after paste before Enter" {
							invalidate(false)
						}
						return n, err
					}
					guardedAcceptance := false
					tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
						joined := strings.Join(args, " ")
						isSubmit := strings.Contains(joined, "send-keys") && strings.Contains(joined, " Enter")
						if isSubmit && boundary == "after paste before Enter" {
							invalidate(false) // race after Go's last read, inside tmux
						}
						out, err := p.exec(args)
						if slices.Contains(args, "if-shell") && strings.Contains(joined, "capture-pane") &&
							out != "draft-ownership-changed" && p.draft == "" && len(p.submitted) > 0 {
							guardedAcceptance = true
						}
						if isSubmit && boundary == "between Enter resends" {
							invalidate(false)
						}
						return out, err
					}}
					d, err := invoke()
					if !invalidated {
						t.Fatal("cleanup boundary was not exercised")
					}
					if p.enters != entersAtCleanup || pastesAfterCleanup != 0 {
						t.Errorf("input after cleanup: Enters=%d pastes=%d", p.enters-entersAtCleanup, pastesAfterCleanup)
					}
					if success(d) && !guardedAcceptance {
						t.Errorf("acknowledged without guarded acceptance: delivery=%+v err=%v", d, err)
					}
					if boundary == "manual clear" && (err != nil || d.Submit != runtime.NudgeSubmitOwnershipLost) {
						t.Errorf("cleared pending receipt: delivery=%+v err=%v", d, err)
					}
					if boundary != "manual clear" && boundary != "before paste" && p.draft != original {
						t.Errorf("withdrawn draft not preserved: %q", p.draft)
					}
				})
			})
		}
	}
}

func TestNudgeWrappedOneLineRecovery(t *testing.T) {
	for _, scenario := range []string{"recover", "resize", "human draft"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.width, p.loseEnter = 80, true
				message := strings.Repeat("a", p.width+60)
				rendering := message[:78] + "\n" + message[78:]
				if scenario == "human draft" {
					p.draft = "a human's unfinished instruction"
				} else {
					d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(rendering))
					if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted {
						t.Fatalf("lost Enter: delivery=%+v err=%v", d, err)
					}
					shape := strings.Split(p.options[nudgeDraftShapeOption], ":")
					if len(shape) != 5 || shape[4] != runtime.NudgePayloadDigest(rendering) {
						t.Errorf("observed wrapping not recorded: %q", shape)
					}
					p.agePaste(t, 11*time.Minute)
					if scenario == "resize" {
						p.width = 100
						p.draft = message[:98] + "\n" + message[98:]
					}
				}
				before := p.draft
				p.loseEnter, p.enters = false, 0
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next nudge", "next-owner", p.paste(""))
				if scenario == "recover" {
					if err != nil || !d.Landed() || !slices.Equal(p.submitted, []string{rendering, "next nudge"}) {
						t.Fatalf("wrapped paste not recovered: delivery=%+v err=%v submitted=%q", d, err, p.submitted)
					}
				} else if !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() || p.enters != 0 || p.draft != before {
					t.Fatalf("unproven input changed: delivery=%+v err=%v Enters=%d draft=%q", d, err, p.enters, p.draft)
				}
			})
		})
	}
}

func TestNudgeReservationExpiresAfterAbandonedHandoff(t *testing.T) {
	for _, pause := range []string{"before snapshot", "before mutation"} {
		t.Run("duplicate cleanup "+pause, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.loseEnter = true
				message := "one\ntwo"
				if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste("[Pasted text #12 +1 lines]")); err != nil {
					t.Fatal(err)
				}
				pending := true
				tm.cfg.NudgeReservationInvalidated = func(string, string) (bool, error) { return pending, nil }
				provider := &Provider{tm: tm}
				renewed := false
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					boundary := slices.Contains(args, "list-panes")
					if pause == "before mutation" {
						boundary = slices.Contains(args, "if-shell") && strings.Contains(strings.Join(args, " "), nudgeDraftIdentityOption)
					}
					if !renewed && boundary {
						renewed = true
						// A second processor completes the same request while the
						// first is paused. The operator then clears the old input.
						if err := provider.ReleaseNudgeReservation(t.Name(), "owner", true); err != nil {
							t.Fatal(err)
						}
						pending = false
						p.draft, p.busy = "", false
						// Deliberately reuse both payload and retry identity: only
						// the paste generation distinguishes the renewed input.
						d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste("[Pasted text #13 +1 lines]"))
						if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted {
							t.Fatalf("renewed paste=%+v err=%v", d, err)
						}
					}
					return p.exec(args)
				}}
				if err := provider.ReleaseNudgeReservation(t.Name(), "owner", true); err != nil {
					t.Fatal(err)
				}
				if !renewed || p.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(message) {
					t.Fatal("stale cleanup invalidated the surviving owner's fresh paste")
				}
				p.loseEnter = false
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", func(string, string, time.Duration) (int, error) {
					t.Fatal("fresh owned draft was pasted again")
					return 0, nil
				})
				if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || len(p.submitted) != 1 {
					t.Fatalf("survivor retry=%+v err=%v submitted=%v", d, err, p.submitted)
				}
			})
		})
	}
	t.Run("fresh paste waits for cancellation cleanup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, _ := newRecoveryPane(t)
			tm.cfg.NudgeReservationInvalidated = func(string, string) (bool, error) { return true, nil }
			pastes := 0
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "fresh reminder", "owner", func(_, text string, _ time.Duration) (int, error) {
				pastes++
				return len(text), nil
			})
			if pastes != 0 || d.Delivered || !errors.Is(err, ErrNudgeDraftDeferred) || errors.Is(err, runtime.ErrNudgeDraftUnowned) {
				t.Fatalf("pending cleanup allowed fresh paste or terminalized survivor: pastes=%d delivery=%+v err=%v", pastes, d, err)
			}
		})
	})
	t.Run("fresh retry paste requires a new generation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			writeErr := errors.New("paste generation unavailable")
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if slices.Contains(args, "set-option") && slices.Contains(args, nudgeDraftGenerationOption) {
					return "", writeErr
				}
				return p.exec(args)
			}}
			pastes := 0
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "fresh reminder", "owner", func(_, text string, _ time.Duration) (int, error) {
				pastes++
				return len(text), nil
			})
			if pastes != 0 || d.Delivered || !errors.Is(err, writeErr) {
				t.Fatalf("unfenced retry pasted: pastes=%d delivery=%+v err=%v", pastes, d, err)
			}
		})
	})
	t.Run("full cancellation retires receipt without enabling recovery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.loseEnter = true
			message := "one\ntwo"
			original := "[Pasted text #12 +1 lines]"
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(original)); err != nil {
				t.Fatal(err)
			}
			p.options[recoveredNudgeOption("owner")] = "pending:" + runtime.NudgePayloadDigest(message)
			provider := &Provider{tm: tm}
			if err := provider.ReleaseNudgeReservation(t.Name(), "owner", true); err != nil {
				t.Fatal(err)
			}
			if err := provider.ReleaseNudgeReservation(t.Name(), "owner", false); err != nil {
				t.Fatal(err)
			}
			if p.options[recoveredNudgeOption("owner")] != "" {
				t.Fatal("terminal receipt not retired")
			}
			p.agePaste(t, 11*time.Minute)
			p.loseEnter, p.enters = false, 0
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next", "", p.paste(""))
			if !errors.Is(err, runtime.ErrNudgeDraftUnowned) || d.Held == nil || p.enters != 0 || p.draft != original {
				t.Fatalf("full cancellation recovered: delivery=%+v err=%v enters=%d", d, err, p.enters)
			}
		})
	})
	t.Run("ambiguous pane cannot acknowledge cleanup", func(t *testing.T) {
		tm, p := newRecoveryPane(t)
		lookups := 0
		tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
			if slices.Contains(args, "list-panes") {
				lookups++
				if lookups == 1 {
					return "%shell", nil
				}
				return "%shell\n%agent", nil
			}
			return p.exec(args)
		}}
		if err := (&Provider{tm: tm}).ReleaseNudgeReservation(t.Name(), "owner", true); err == nil {
			t.Fatal("ambiguous pane acknowledged cleanup")
		}
	})
	t.Run("cleanup normalizes definitive absence", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			err    error
			absent bool
		}{
			{"session gone", ErrSessionNotFound, true},
			{"server gone", ErrNoServer, true},
			{"executable missing", errors.New("tmux executable not found"), false},
		} {
			for _, failAt := range []int{1, 2} {
				t.Run(fmt.Sprintf("%s lookup %d", tc.name, failAt), func(t *testing.T) {
					tm, _ := newRecoveryPane(t)
					lookups := 0
					tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
						if !slices.Contains(args, "list-panes") {
							t.Fatalf("cleanup continued after failed pane discovery: %v", args)
						}
						lookups++
						if lookups == failAt {
							return "", fmt.Errorf("lookup: %w", tc.err)
						}
						return "%agent", nil
					}}
					err := (&Provider{tm: tm}).ReleaseNudgeReservation(t.Name(), "owner", true)
					if errors.Is(err, runtime.ErrSessionNotFound) != tc.absent || !errors.Is(err, tc.err) {
						t.Fatalf("cleanup error=%v, want runtime absence=%t with original cause", err, tc.absent)
					}
				})
			}
		}
	})
	t.Run("failed pane discovery cannot acknowledge cleanup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.loseEnter = true
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "one\ntwo", "owner", p.paste("[Pasted text #12 +1 lines]")); err != nil {
				t.Fatal(err)
			}
			before := p.options[nudgeDraftPayloadOption]
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if slices.Contains(args, "list-panes") {
					return "", errors.New("pane lookup unavailable")
				}
				if slices.Contains(args, "show-options") && slices.Contains(args, exactPaneTarget(t.Name())) {
					return "", nil
				}
				return p.exec(args)
			}}
			provider := &Provider{tm: tm}
			if err := provider.ReleaseNudgeReservation(t.Name(), "owner", true); err == nil {
				t.Fatal("failed lookup was acknowledged as successful cleanup")
			}
			if p.options[nudgeDraftPayloadOption] != before {
				t.Fatal("failed lookup changed agent provenance")
			}
		})
	})
	t.Run("pending recovery resumes unchanged draft", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.loseEnter = true
			message := "one\ntwo"
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste("[Pasted text #12 +1 lines]")); err != nil {
				t.Fatal(err)
			}
			p.options[recoveredNudgeOption("owner")] = "pending:" + runtime.NudgePayloadDigest(message)
			p.agePaste(t, 11*time.Minute)
			p.loseEnter = false
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(""))
			if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed || len(p.submitted) != 1 {
				t.Fatalf("pending recovery stranded intact paste: delivery=%+v err=%v submitted=%q", d, err, p.submitted)
			}
		})
	})
	t.Run("pending recovery write failure sends no Enter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.loseEnter = true
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "one\ntwo", "owner", p.paste("[Pasted text #12 +1 lines]")); err != nil {
				t.Fatal(err)
			}
			p.agePaste(t, 11*time.Minute)
			p.loseEnter, p.enters = false, 0
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if slices.Contains(args, "set-option") && args[len(args)-2] == recoveredNudgeOption("owner") {
					return "", errors.New("pending receipt unavailable")
				}
				return p.exec(args)
			}}
			_, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next", "", p.paste(""))
			if err == nil || p.enters != 0 || p.draft != "[Pasted text #12 +1 lines]" {
				t.Fatalf("sent before durable intent: err=%v enters=%d draft=%q", err, p.enters, p.draft)
			}
		})
	})
	t.Run("recovery receipt finalization failure prevents replay", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.loseEnter = true
			message := "one\ntwo"
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste("[Pasted text #12 +1 lines]")); err != nil {
				t.Fatal(err)
			}
			p.agePaste(t, 11*time.Minute)
			p.loseEnter = false
			failed := false
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if slices.Contains(args, "set-option") && args[len(args)-2] == recoveredNudgeOption("owner") && len(p.submitted) > 0 && !failed {
					failed = true
					return "", errors.New("receipt write unavailable")
				}
				return p.exec(args)
			}}
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next", "", p.paste("")); err == nil || !failed || len(p.submitted) != 1 {
				t.Fatalf("receipt failure not exercised: err=%v failed=%v submitted=%q", err, failed, p.submitted)
			}
			p.busy = false
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(""))
			if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitUnverified || len(p.submitted) != 1 || p.draft != "" {
				t.Fatalf("uncertain recovery replayed: delivery=%+v err=%v submitted=%q draft=%q", d, err, p.submitted, p.draft)
			}
		})
	})
	t.Run("late original submit survives failed recovery receipt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.loseEnter = true
			message := "one\ntwo"
			original := "[Pasted text #12 +1 lines]"
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(original)); err != nil {
				t.Fatal(err)
			}
			p.agePaste(t, 11*time.Minute)
			p.loseEnter = false
			consumed := false
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if slices.Contains(args, "if-shell") && strings.Contains(strings.Join(args, " "), "capture-pane") && !consumed {
					consumed = true
					p.submitted = append(p.submitted, original)
					p.draft, p.busy = "", true
				}
				if slices.Contains(args, "set-option") && args[len(args)-2] == recoveredNudgeOption("owner") && consumed {
					return "", errors.New("receipt write unavailable")
				}
				return p.exec(args)
			}}
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next", "", p.paste("")); err == nil || !consumed {
				t.Fatalf("late consumption not exercised: err=%v consumed=%v", err, consumed)
			}
			tm.exec = &fakeExecutor{fn: p.exec}
			p.busy = false
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(""))
			if err != nil || d.Submit != runtime.NudgeSubmitUnverified || len(p.submitted) != 1 {
				t.Fatalf("late original submit replayed: delivery=%+v err=%v submitted=%q", d, err, p.submitted)
			}
		})
	})
	for _, next := range []string{"first\nremaining", "remaining", "unrelated"} {
		for _, failure := range []string{"pending", "unreadable", "before-enter"} {
			t.Run(fmt.Sprintf("durable invalidation %q %s", next, failure), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tm, p := newRecoveryPane(t)
					p.loseEnter = true
					original := "[Pasted text #12 +1 lines]"
					if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "first\nremaining", "batch-owner", p.paste(original)); err != nil {
						t.Fatal(err)
					}
					checks := 0
					tm.cfg.NudgeReservationInvalidated = func(session, id string) (bool, error) {
						if session != t.Name() || id != "batch-owner" {
							t.Fatalf("checked wrong owner: %q %q", session, id)
						}
						checks++
						if failure == "before-enter" && checks == 1 {
							return false, nil
						}
						if failure == "unreadable" {
							return false, errors.New("queue unreadable")
						}
						return true, nil
					}
					p.agePaste(t, 11*time.Minute)
					p.loseEnter, p.enters = false, 0
					d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), next, "batch-owner", p.paste(""))
					if !errors.Is(err, runtime.ErrNudgeDraftUnowned) || p.enters != 0 || p.draft != original || d.Held == nil || d.Held.State != "unowned_draft" {
						t.Fatalf("durably canceled paste recovered: delivery=%+v err=%v enters=%d draft=%q", d, err, p.enters, p.draft)
					}
				})
			})
		}
	}
	t.Run("partial batch invalidates automatic recovery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.loseEnter = true
			original := "[Pasted text #12 +1 lines]"
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "withdrawn\nremaining", "batch-owner", p.paste(original)); err != nil {
				t.Fatal(err)
			}
			provider := &Provider{tm: tm}
			if err := provider.ReleaseNudgeReservation(t.Name(), "batch-owner", true); err != nil {
				t.Fatal(err)
			}
			p.agePaste(t, 11*time.Minute)
			p.loseEnter, p.enters = false, 0
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "remaining", "batch-owner", p.paste(""))
			if !errors.Is(err, ErrNudgeDraftDeferred) || p.enters != 0 || p.draft != original || d.Held == nil || d.Held.State != "unowned_draft" {
				t.Fatalf("partial batch resubmitted: delivery=%+v err=%v enters=%d draft=%q", d, err, p.enters, p.draft)
			}
		})
	})
	t.Run("survivor reports invalidation after unsuccessful recovery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.loseEnter = true
			original := "[Pasted text #12 +1 lines]"
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "first\nremaining", "batch-owner", p.paste(original)); err != nil {
				t.Fatal(err)
			}
			p.agePaste(t, 11*time.Minute)
			_, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "remaining", "batch-owner", p.paste(""))
			if !errors.Is(err, ErrNudgeDraftDeferred) || len(p.submitted) != 0 || !strings.HasPrefix(p.options[recoveredNudgeOption("batch-owner")], "pending:") {
				t.Fatalf("failed recovery did not leave pending input: err=%v submitted=%v options=%v", err, p.submitted, p.options)
			}
			if err := (&Provider{tm: tm}).ReleaseNudgeReservation(t.Name(), "batch-owner", true); err != nil {
				t.Fatal(err)
			}
			p.loseEnter, p.enters = false, 0
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "remaining", "batch-owner", func(string, string, time.Duration) (int, error) {
				t.Fatal("invalidated survivor was pasted again")
				return 0, nil
			})
			if err != nil || d.Submit != runtime.NudgeSubmitOwnershipLost || p.enters != 0 || p.draft != original || len(p.submitted) != 0 {
				t.Fatalf("unsubmitted survivor appeared delivered: delivery=%+v err=%v enters=%d draft=%q", d, err, p.enters, p.draft)
			}
		})
	})
	t.Run("survivor acknowledges recovery already in progress", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.loseEnter = true
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "first\nremaining", "batch-owner", p.paste("[Pasted text #12 +1 lines]")); err != nil {
				t.Fatal(err)
			}
			p.agePaste(t, 11*time.Minute)
			p.loseEnter = false
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "remaining", "batch-owner", p.paste(""))
			if err != nil || !d.Landed() || len(p.submitted) != 1 {
				t.Fatalf("survivor duplicated after recovery: delivery=%+v err=%v submitted=%q", d, err, p.submitted)
			}
			provider := &Provider{tm: tm}
			if err := provider.ReleaseNudgeReservation(t.Name(), "batch-owner", true); err != nil {
				t.Fatal(err)
			}
			d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), "remaining", "batch-owner", p.paste(""))
			if err != nil || !d.Landed() || len(p.submitted) != 1 {
				t.Fatalf("invalidation erased prior acknowledgement: delivery=%+v err=%v submitted=%q", d, err, p.submitted)
			}
		})
	})
	t.Run("inline whitespace edit is not owned", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.loseEnter = true
			if _, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), `print("a b")`, "", p.paste("")); err != nil {
				t.Fatal(err)
			}
			p.agePaste(t, 11*time.Minute)
			p.loseEnter, p.enters, p.draft = false, 0, `print("ab")`
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next nudge", "", p.paste(""))
			if !errors.Is(err, ErrNudgeDraftDeferred) || p.enters != 0 || d.Held == nil || d.Held.State != "unowned_draft" {
				t.Fatalf("edited inline input submitted: delivery=%+v err=%v enters=%d", d, err, p.enters)
			}
		})
	})
	synctest.Test(t, func(t *testing.T) {
		tm, p := newRecoveryPane(t)
		p.loseEnter = true
		_, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "one\ntwo\nthree", "lost-process", p.paste("[Pasted text #12 +2 lines]"))
		if err != nil {
			t.Fatal(err)
		}
		p.loseEnter, p.enters = false, 0
		p.agePaste(t, time.Minute)
		d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next nudge", "", p.paste(""))
		if !errors.Is(err, ErrNudgeDraftDeferred) || d.Held == nil || d.Held.State != "own_paste" || p.enters != 0 {
			t.Fatalf("reservation not respected: delivery=%+v err=%v enters=%d", d, err, p.enters)
		}
		p.agePaste(t, 11*time.Minute)
		d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next nudge", "", p.paste(""))
		if err != nil || !d.Landed() || len(p.submitted) != 2 {
			t.Fatalf("abandoned reservation stranded delivery: delivery=%+v err=%v submitted=%q", d, err, p.submitted)
		}
		p.busy = false
		d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), "remaining subset", "lost-process", p.paste(""))
		if err != nil || !d.Landed() || len(p.submitted) != 2 {
			t.Fatalf("late owner duplicated recovered input: delivery=%+v err=%v submitted=%q", d, err, p.submitted)
		}
		p.draft = "preserved input"
		p.options[nudgeDraftIdentityOption] = "other-digest:other-owner"
		provider := &Provider{tm: tm}
		if err := provider.ReleaseNudgeReservation(t.Name(), "lost-process", false); err != nil {
			t.Fatal(err)
		}
		if p.options[recoveredNudgeOption("lost-process")] != "" || p.options[nudgeDraftIdentityOption] != "other-digest:other-owner" {
			t.Fatalf("release erased a different owner or retained recovered receipt: %v", p.options)
		}
		if err := provider.ReleaseNudgeReservation(t.Name(), "other-owner", false); err != nil {
			t.Fatal(err)
		}
		if p.options[nudgeDraftIdentityOption] != "other-digest:" || p.draft != "preserved input" || len(p.submitted) != 2 {
			t.Fatalf("reservation release modified input: options=%v draft=%q submitted=%q", p.options, p.draft, p.submitted)
		}
	})
}

func TestNudgeStartupFailureAllowsLaterRecovery(t *testing.T) {
	for _, failure := range []string{"cancellation", "hard error"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.loseEnter = true
				p.onPaste = func() { p.draft = "[Pasted text #12 +2 lines]" }
				startup := newTmuxStartOps(tm, "", 0, runtime.Config{}, false)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ops := &fakeStartOps{hasSessionResult: true}
				hardErr := errors.New("startup transport failed")
				sends := 0
				ops.sendKeysHook = func() {
					sends++
					if sends > 1 {
						ops.sendKeysErr = hardErr
						return
					}
					ops.sendKeysErr = startup.sendKeys(t.Name(), "one\ntwo\nthree")
					if failure == "cancellation" {
						cancel()
					}
				}
				ops.releaseNudgeHook = startup.releaseNudge
				wantErr := hardErr
				if failure == "cancellation" {
					wantErr = context.Canceled
				}
				if err := launchOrchestration(ctx, ops, t.Name(), runtime.Config{Nudge: "one\ntwo\nthree"}, time.Second); !errors.Is(err, wantErr) {
					t.Fatal(err)
				}
				p.loseEnter = false
				p.agePaste(t, time.Minute)
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next nudge", "", p.paste(""))
				if err != nil || !d.Landed() || len(p.submitted) != 2 {
					t.Fatalf("delivery=%+v err=%v submitted=%q", d, err, p.submitted)
				}
			})
		})
	}
}

func TestNudgeCompletionPreservesConcurrentPaste(t *testing.T) {
	for _, timing := range []string{"before observation", "after observation"} {
		t.Run(timing, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first, p := newRecoveryPane(t)
				second := NewTmux()
				second.exec = &fakeExecutor{fn: p.exec}
				secondSession := t.Name() + "/other-process"
				t.Cleanup(func() { sessionNudgeLocks.Delete(secondSession) })
				replaced := false
				replace := func() {
					replaced = true
					p.afterEnter = nil
					p.loseEnter = true
					d, err := second.nudgeSessionDeliveryWithIdentity(secondSession, "later paste", "", p.paste(""))
					if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted {
						t.Fatalf("second delivery=%+v err=%v", d, err)
					}
				}
				want := runtime.NudgeSubmitOwnershipLost
				if timing == "before observation" {
					p.afterEnter = replace
				} else {
					want = runtime.NudgeSubmitConfirmed
					first.exec = &fakeExecutor{fn: func(args []string) (string, error) {
						out, err := p.exec(args)
						if !replaced && slices.Contains(args, "if-shell") && strings.Contains(strings.Join(args, " "), "capture-pane") && len(p.submitted) > 0 {
							replace()
						}
						return out, err
					}}
				}
				d, err := first.nudgeSessionDeliveryWithIdentity(t.Name(), "first paste", "", p.paste(""))
				if err != nil || d.Submit != want || !replaced {
					t.Fatalf("first delivery=%+v err=%v replaced=%v; want %s", d, err, replaced, want)
				}
				if p.draft != "later paste" || p.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest("later paste") {
					t.Fatalf("first sender erased second sender's provenance: draft=%q options=%v", p.draft, p.options)
				}
			})
		})
	}
}

func TestNudgeUnverifiedClearsConsumedPasteProvenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, p := newRecoveryPane(t)
		p.busy = true
		d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "one\ntwo\nthree", "", p.paste("[Pasted text #12 +2 lines]"))
		if err != nil || d.Submit != runtime.NudgeSubmitUnverified {
			t.Fatalf("delivery=%+v err=%v", d, err)
		}
		if p.options[nudgeDraftPayloadOption] != "" {
			t.Fatalf("consumed paste retained provenance: %v", p.options)
		}
	})
}

func TestNudgeWaitsForPasteRendering(t *testing.T) {
	t.Run("busy startup cannot confirm an unseen paste", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newRecoveryPane(t)
			pane.busy = true
			err := sendStartupNudgeWithRetry(t.Context(), func() error {
				return tm.nudgeStartupSession(t.Name(), "startup prompt", "startup")
			}, time.Sleep, func() (bool, error) { return pane.busy, nil })
			if !errors.Is(err, ErrNudgeDraftDeferred) || pane.enters != 0 {
				t.Fatalf("unseen startup paste: err=%v Enters=%d", err, pane.enters)
			}
		})
	})
	t.Run("inline whitespace survives composer extraction", func(t *testing.T) {
		for _, tc := range []struct {
			name, message, rendered string
			boxed                   bool
		}{
			{"trailing spaces on prompt and continuation", "one  \ntwo  \nthree", "", false},
			{"nonbreaking space after prompt", "one\u00a0copy", "", false},
			{"indented boxed continuation", "one\n    two", "", true},
			{"terminal tab stop", "one\tcopy", "one   copy", false},
			{"terminal line padding", "one  \ntwo", "one     \ntwo", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tm, pane := newRecoveryPane(t)
					tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
						if slices.Contains(args, "show-environment") && args[len(args)-1] == sessionReadyPromptEnvKey {
							return "GC_READY_PROMPT_PREFIX=❯", nil
						}
						if tc.boxed && slices.Contains(args, "capture-pane") && pane.draft != "" {
							return "╭────╮\n│ ❯ " + strings.ReplaceAll(pane.draft, "\n", " │\n│   ") + " │\n╰────╯", nil
						}
						return pane.exec(args)
					}}
					d, err := tm.nudgeSessionDeliveryWith(t.Name(), tc.message, pane.paste(tc.rendered))
					want := tc.rendered
					if want == "" {
						want = tc.message
					}
					if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || !slices.Equal(pane.submitted, []string{want}) {
						t.Fatalf("delivery=%+v err=%v submitted=%q", d, err, pane.submitted)
					}
				})
			})
		}
	})
	for _, sample := range []struct {
		name, message string
		missingFooter bool
	}{
		{"single line", "hello", false},
		{"interior blank row", "one\n\ntwo", false},
		{"last input row resembles footer", "one\n\n────", false},
		{"missing boundary", "one\n\n────", true},
	} {
		t.Run("claude/"+sample.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newRecoveryPane(t)
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					result, err := pane.exec(args)
					if result == pane.render() {
						input := strings.ReplaceAll(pane.draft, "\n", "\n  ")
						if input == "" {
							input = "\x1b[2mExplain this codebase\x1b[22m"
						}
						result = "────\n❯ " + input
						if pane.draft == "" || !sample.missingFooter {
							result += "\n────"
						}
						if pane.busy {
							result = "esc to interrupt\n" + result
						}
						result = captureAtPrompt(args, result)
					}
					return result, err
				}}
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), sample.message, pane.paste(""))
				if sample.missingFooter {
					if err != nil || d.Submit != runtime.NudgeSubmitUnconfirmed || pane.enters != 0 ||
						pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(sample.message) {
						t.Fatalf("missing boundary: delivery=%+v err=%v enters=%d", d, err, pane.enters)
					}
					return
				}
				if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || !slices.Equal(pane.submitted, []string{sample.message}) {
					t.Fatalf("delivery=%+v err=%v submitted=%q", d, err, pane.submitted)
				}
			})
		})
	}
	const message = "one\ntwo\nthree"
	const placeholder = "[Pasted text #1 +2 lines]"
	for _, tt := range []struct {
		name        string
		delay       time.Duration
		rendered    string
		busyOnEnter bool
	}{
		{"empty until timeout", 0, "", false},
		{"late collapsed paste", 3 * time.Second, placeholder, true},
		{"inline paste drains without busy", 0, message, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newRecoveryPane(t)
				const lockTimeout = 10 * time.Second
				tm.cfg.NudgeLockTimeout = lockTimeout
				var pasted time.Time
				visible := false
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					if !pasted.IsZero() && !visible && tt.rendered != "" && time.Since(pasted) >= tt.delay {
						pane.draft, visible = tt.rendered, true
					}
					before := pane.enters
					output, err := pane.exec(args)
					if pane.enters != before && !visible {
						t.Fatalf("Enter before the paste rendered, %s after paste", time.Since(pasted))
					}
					return output, err
				}}
				pane.afterEnter = func() { pane.busy = tt.busyOnEnter }
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", func(_, text string, _ time.Duration) (int, error) {
					pasted = time.Now()
					return len(text), nil
				})
				if !d.Delivered || d.Bytes != len(message) {
					t.Fatalf("paste receipt = %+v, err = %v", d, err)
				}
				if tt.rendered == "" {
					if err != nil || d.Submit != runtime.NudgeSubmitUnconfirmed || pane.enters != 0 ||
						pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(message) || time.Since(pasted) >= lockTimeout {
						t.Fatalf("unseen paste: %+v err=%v Enters=%d options=%v elapsed=%v", d, err, pane.enters, pane.options, time.Since(pasted))
					}
					return
				}
				if d.Submit != runtime.NudgeSubmitConfirmed || !slices.Equal(pane.submitted, []string{tt.rendered}) || pane.options[nudgeDraftPayloadOption] != "" {
					t.Fatalf("rendered paste: %+v err=%v submitted=%q options=%v", d, err, pane.submitted, pane.options)
				}
				if (tt.busyOnEnter && err != nil) || (!tt.busyOnEnter && !errors.Is(err, ErrNudgeSubmitDeliveredUnobserved)) {
					t.Fatalf("busy on Enter=%v, err=%v", tt.busyOnEnter, err)
				}
			})
		})
	}

	// A hint stays in the empty box until the TUI draws the paste, which a slow
	// machine can put off for seconds. Like an empty box, it is no rendering of
	// the paste, so the wait for one goes on.
	for _, hint := range []struct{ name, text string }{
		{"none", ""},
		{"faint placeholder", "\x1b[2mTry \"fix lint\"\x1b[22m"},
		{"grey suggestion", "\x1b[38;5;240myes check status\x1b[39m"},
	} {
		for _, delay := range []time.Duration{0, time.Second, 2 * time.Second, 3 * time.Second, 5 * time.Second} {
			t.Run("hint until the paste shows/"+hint.name+"/"+delay.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const message = "hello there"
					tm, pane := newRecoveryPane(t)
					pane.hint = hint.text
					tm.cfg.NudgeLockTimeout = 30 * time.Second
					var pasted time.Time
					drawn := false
					tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
						if !pasted.IsZero() && !drawn && time.Since(pasted) >= delay {
							pane.draft, drawn = message, true
						}
						return pane.exec(args)
					}}
					d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, func(_, text string, _ time.Duration) (int, error) {
						pasted = time.Now()
						return len(text), nil
					})
					if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || !slices.Equal(pane.submitted, []string{message}) {
						t.Fatalf("delivery = %+v, %v, submitted = %q, want the message submitted once", d, err, pane.submitted)
					}
				})
			})
		}
	}
}

func TestNudgeCodexCapturedComposers(t *testing.T) {
	// The first two frames are from Codex CLI 0.170.0. Text is width-preserving filler.
	// The private pane also supplied its populated frame. The running pane
	// was captured read-only, so only its prompt text is replaced on paste.
	const suggestion = "\x1b[1m›\x1b[0m \x1b[2mxxx xxxxx xx xx xxxxxxxx"
	const privateFooter = "  xxxxxxxxxxxxx xxxxx · xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx  "
	privateIdle := suggestion + "\n\x1b[0m                          \n" + privateFooter +
		"\n  \x1b[1m←\x1b[0m xxx xxxxxx · \x1b[1mx\x1b[0m xxx xxxxxxxxx                       ⚠ x xxxxxxx · \x1b[1mxx\x1b[0m xx xxxx"
	privateDraft := "\x1b[1m›\x1b[0m example input           \n                          \n" + privateFooter +
		"\n                                                       ⚠ x xxxxxxx · \x1b[1mxx\x1b[0m xx xxxx"
	liveFooter := "\n\x1b[0m \n  \x1b[38;2;246;226;183mxxxxxxxxxxxxx xxxxx\x1b[39m · \x1b[38;2;171;223;167mxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\x1b[39m  " +
		"\n  \x1b[38;2;171;223;167mxxxxxxxxxxxxxxx\x1b[39m · \x1b[38;2;137;180;250mxxx xx xxxxxxx xxxxx\x1b[39m                                        " +
		"\n  \x1b[1m←\x1b[0m xxx xxxxxx · \x1b[1mx\x1b[0m xxx xxxxxxxxx                      ⚠ \x1b[38;2;196;167;103mx xxxxxxxx\x1b[39m · \x1b[1mxx\x1b[0m xx xxxx"
	// Codex CLI 0.177.4 draws a frame around the input, and no blank row or
	// footer need follow it.
	border := "\x1b[38;5;244m" + strings.Repeat("─", 90) + "\x1b[39m"
	framedIdle := border + "\n\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m      \n" + border
	framedDraft := border + "\n\x1b[1m›\x1b[0m example input                 \n" + border
	for _, tc := range []struct{ name, idle, draft string }{
		{"private", privateIdle, privateDraft},
		{"running", suggestion + liveFooter, "\x1b[1m›\x1b[0m example input" + liveFooter},
		{"framed", framedIdle, framedDraft},
		{"framed with footer", framedIdle + "\n  \x1b[1m?\x1b[0m for shortcuts", framedDraft},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newRecoveryPane(t)
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					if slices.Contains(args, "show-environment") && args[len(args)-1] == "GC_PROVIDER" {
						return "GC_PROVIDER=codex", nil
					}
					out, err := pane.exec(args)
					if out == pane.render() {
						out = tc.idle
						if pane.draft != "" {
							out = tc.draft
						}
						if pane.busy {
							out = "• Working (0s • esc to interrupt)\n" + out
						}
						out = captureAtPrompt(args, out)
					}
					return out, err
				}}
				const message = "example input"
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, pane.paste(""))
				if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || pane.enters != 1 ||
					!slices.Equal(pane.submitted, []string{message}) {
					t.Fatalf("delivery=%+v err=%v Enters=%d submissions=%q", d, err, pane.enters, pane.submitted)
				}
			})
		})
	}
}

func checkQueuedPasteRedraw(t *testing.T) {
	const message = "<system-reminder>\nDeferred reminder\n\n- [mail] New notice\n\nAfter this turn.\n</system-reminder>\n"
	const paste = "[Pasted text #1 +7 lines]"
	for _, scenario := range []string{"lost Enter", "late Enter", "still obscured"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.loseEnter = true
				var redraw time.Time
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					out, err := p.exec(args)
					if p.enters == 1 && redraw.IsZero() {
						redraw = time.Now()
						p.loseEnter = false
					}
					if !redraw.IsZero() && out == p.render() {
						// A busy indicator replaces the whole composer for one redraw.
						if scenario == "still obscured" || time.Since(redraw) < 450*time.Millisecond {
							return "esc to interrupt", nil
						}
						if scenario == "late Enter" && p.draft == paste {
							p.submitted, p.draft = []string{paste}, ""
							return p.render(), nil
						}
					}
					return out, err
				}}
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(paste))
				if scenario == "still obscured" {
					if d.Submit != runtime.NudgeSubmitUnconfirmed || p.enters != 1 || p.draft != paste {
						t.Fatalf("obscured: delivery=%+v err=%v keys=%d draft=%q", d, err, p.enters, p.draft)
					}
					tm.exec = &fakeExecutor{fn: p.exec}
					d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", func(string, string, time.Duration) (int, error) {
						t.Fatal("retry pasted the reminder again")
						return 0, nil
					})
				}
				if err != nil || d.UnconfirmedSubmitError(t.Name()) != nil || !slices.Equal(p.submitted, []string{paste}) || (scenario == "late Enter" && p.enters != 1) {
					t.Fatalf("delivery=%+v err=%v keys=%d submitted=%q draft=%q", d, err, p.enters, p.submitted, p.draft)
				}
				if _, err := tm.nudgeSessionDeliveryWith(t.Name(), "next", p.paste("")); err != nil || !slices.Equal(p.submitted, []string{paste, "next"}) {
					t.Fatalf("following delivery: err=%v submitted=%q", err, p.submitted)
				}
			})
		})
	}
}

func checkRetainedPasteNoLaterCaller(t *testing.T) {
	for _, scenario := range []string{"idle", "late Enter", "edited", "attached"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.busy, p.loseEnter = true, true
				start := time.Now()
				changed := false
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					if !changed && time.Since(start) >= 5*time.Second {
						changed = true
						p.busy, p.loseEnter = false, false
						switch scenario {
						case "late Enter":
							p.submitted, p.draft = []string{p.draft}, ""
						case "edited":
							p.draft = "typed text"
						case "attached":
							p.attached = true
						}
					}
					return p.exec(args)
				}}
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), "plain reminder", p.paste(""))
				t.Logf("elapsed=%v verdict=%v keys=%d", time.Since(start), d.Submit, p.enters)
				if !changed || err != nil || time.Since(start) > 7*time.Second {
					t.Fatalf("recheck=%v delivery=%+v err=%v", changed, d, err)
				}
				if scenario == "idle" || scenario == "late Enter" {
					if !slices.Equal(p.submitted, []string{"plain reminder"}) || d.UnconfirmedSubmitError(t.Name()) != nil {
						t.Fatalf("delivery=%+v submitted=%q", d, p.submitted)
					}
				} else if len(p.submitted) != 0 || d.Submit != runtime.NudgeSubmitNotSubmitted || (scenario == "edited" && p.draft != "typed text") {
					t.Fatalf("delivery=%+v submitted=%q draft=%q", d, p.submitted, p.draft)
				}
				if scenario != "idle" && p.enters != 2 {
					t.Fatalf("unexpected retry after input changed: %d keys", p.enters)
				}
			})
		})
	}
}

func checkRetainedPasteTiming(t *testing.T) {
	for _, tc := range []struct{ name, id, text, rendered string }{
		{"inbound", "", "incoming\nmessage\nbody", "[Pasted text #1 +2 lines]"},
		{"plain", "", "plain reminder", ""},
		{"queued", "queue-a", "queued reminder", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.busy, p.loseEnter = true, true
				start := time.Now()
				first, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), tc.text, tc.id, p.paste(tc.rendered))
				if err != nil || first.Submit != runtime.NudgeSubmitNotSubmitted || p.draft == "" {
					t.Fatalf("staging delivery=%+v err=%v draft=%q", first, err, p.draft)
				}
				proved := time.Now()
				prior := p.draft
				p.busy, p.loseEnter = false, false
				t.Logf("proof=%v keys=%d reservation=%v own=%v", proved.Sub(start), p.enters, tm.cfg.NudgeReservationAge, tm.cfg.NudgeOwnPasteAge)
				var recovered time.Time
				p.afterEnter = func() {
					if len(p.submitted) == 1 {
						recovered = time.Now()
					}
				}
				next, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next", "queue-b", p.paste(""))
				if err != nil || !next.Landed() {
					t.Fatalf("next delivery=%+v err=%v submissions=%q", next, err, p.submitted)
				}
				t.Logf("first submit since paste=%v since proof=%v order=%q", recovered.Sub(start), recovered.Sub(proved), p.submitted)
				if !slices.Equal(p.submitted, []string{prior, "next"}) || recovered.Sub(proved) > 5*time.Second {
					t.Errorf("held paste did not resume promptly in order")
				}
				if tc.id != "" {
					retry, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), tc.text, tc.id, func(string, string, time.Duration) (int, error) {
						t.Fatal("late owner pasted its recovered message again")
						return 0, nil
					})
					if err != nil || retry.Submit != runtime.NudgeSubmitConfirmed || len(p.submitted) != 2 {
						t.Fatalf("late owner delivery=%+v err=%v submitted=%q", retry, err, p.submitted)
					}
				}
			})
		})
	}
}

func checkRetainedPasteReset(t *testing.T) {
	const message = "queued reminder"
	t.Run("interrupt during recheck", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.busy, p.loseEnter = true, true
			interrupted := false
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := p.exec(args)
				if !interrupted && p.options[retainedNudgeOption("owner")] != "" {
					interrupted = true
					if err := (&Provider{tm: tm}).Interrupt(t.Name()); err != nil {
						t.Fatal(err)
					}
				}
				return out, err
			}}
			first, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(""))
			if !interrupted || err != nil || first.Submit != runtime.NudgeSubmitNotSubmitted || p.draft != "" {
				t.Fatalf("interrupted=%v submit=%s err=%v draft=%q", interrupted, first.Submit, err, p.draft)
			}
			p.loseEnter = false
			retry, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(""))
			if err != nil || !retry.Landed() || !slices.Equal(p.submitted, []string{message}) {
				t.Fatalf("retry=%s err=%v submitted=%q", retry.Submit, err, p.submitted)
			}
		})
	})
	for _, tc := range []struct {
		name                                     string
		interrupt, nextFirst, lateEnter, pending bool
		midTurn, retype                          bool
		resetAfterRead                           string
	}{
		{name: "relaunch"},
		{name: "relaunch before another delivery", nextFirst: true},
		{name: "relaunch during pending recovery", pending: true},
		{name: "interrupt", interrupt: true},
		{name: "interrupt mid turn", interrupt: true, midTurn: true},
		{name: "interrupt then retype same text", interrupt: true, retype: true},
		{name: "interrupt before another delivery", interrupt: true, nextFirst: true},
		{name: "late Enter before relaunch", lateEnter: true},
		{name: "late Enter before interrupt", interrupt: true, lateEnter: true},
		{name: "relaunch while reading receipt", resetAfterRead: retainedNudgeOption("owner")},
		{name: "relaunch after reading draft", resetAfterRead: nudgeDraftShapeOption},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.busy, p.loseEnter = true, true
				first, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(""))
				if err != nil || first.Submit != runtime.NudgeSubmitNotSubmitted || p.draft != message {
					t.Fatalf("staging delivery=%+v err=%v draft=%q", first, err, p.draft)
				}
				p.loseEnter = false
				wantPastes := 1
				wantDraft := ""
				if tc.midTurn {
					p.keepOnInterrupt = true
					wantDraft, wantPastes = message, 0
				}
				if tc.pending {
					p.options[recoveredNudgeOption("owner")] = "pending:" + runtime.NudgePayloadDigest(message)
				}
				if tc.lateEnter {
					p.enter()
					wantPastes = 0
				}
				switch {
				case tc.resetAfterRead != "":
					tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
						out, err := p.exec(args)
						if slices.Contains(args, "show-options") && args[len(args)-1] == tc.resetAfterRead {
							tm.exec = &fakeExecutor{fn: p.exec}
							if err := tm.RespawnPane(t.Name(), "agent"); err != nil {
								t.Fatal(err)
							}
						}
						return out, err
					}}
				case tc.interrupt:
					p.busy = tc.midTurn
					err = (&Provider{tm: tm}).Interrupt(t.Name())
				default:
					err = tm.RespawnPaneWithWorkDir(t.Name(), "/work", "agent")
				}
				if err != nil || (tc.resetAfterRead == "" && (p.draft != wantDraft || p.busy)) {
					t.Fatalf("reset err=%v draft=%q", err, p.draft)
				}
				if tc.retype {
					p.draft = message
					keys := p.enters
					_, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(""))
					if !errors.Is(err, ErrNudgeDraftDeferred) || p.enters != keys || p.draft != message || len(p.submitted) != 0 {
						t.Fatalf("retry on retyped input err=%v enters=%d draft=%q submitted=%q", err, p.enters-keys, p.draft, p.submitted)
					}
					return
				}
				want := []string{message}
				if tc.nextFirst {
					next, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next", "other", p.paste(""))
					if err != nil || !next.Landed() || !slices.Equal(p.submitted, []string{"next"}) {
						t.Fatalf("next delivery=%+v err=%v submitted=%q", next, err, p.submitted)
					}
					want = []string{"next", message}
				}
				pastes := 0
				retry, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", func(target, text string, delay time.Duration) (int, error) {
					pastes++
					return p.paste("")(target, text, delay)
				})
				if err != nil || !retry.Landed() || retry.UnconfirmedSubmitError(t.Name()) != nil || pastes != wantPastes || !slices.Equal(p.submitted, want) {
					t.Fatalf("retry=%s err=%v pastes=%d want=%d submitted=%q want=%q", retry.Submit, err, pastes, wantPastes, p.submitted, want)
				}
				if tc.midTurn {
					p.busy = false
					next, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next", "other", p.paste(""))
					if err != nil || !next.Landed() || !slices.Equal(p.submitted, []string{message, "next"}) {
						t.Fatalf("next delivery=%+v err=%v submitted=%q", next, err, p.submitted)
					}
				}
			})
		})
	}
}

func checkRetainedPasteInput(t *testing.T) {
	for _, scenario := range []string{"late Enter", "late Enter during owner retry", "edited", "attached", "busy"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.busy, p.loseEnter = true, true
				const message = "queued reminder"
				d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(""))
				if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted {
					t.Fatalf("staging delivery=%+v err=%v", d, err)
				}
				keys := p.enters
				p.loseEnter, p.busy = false, scenario == "busy"
				noPaste := func(string, string, time.Duration) (int, error) {
					t.Fatal("unexpected second paste")
					return 0, nil
				}
				switch scenario {
				case "late Enter", "late Enter during owner retry":
					land := func() {
						p.submitted = append(p.submitted, p.draft)
						p.draft = ""
					}
					if scenario == "late Enter" {
						land()
					} else {
						tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
							out, err := p.exec(args)
							if slices.Contains(args, "capture-pane") && p.draft != "" {
								land()
							}
							return out, err
						}}
					}
					d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", noPaste)
					if err != nil || !d.Landed() || p.enters != keys || !slices.Equal(p.submitted, []string{message}) {
						t.Fatalf("late submit delivery=%+v err=%v keys=%d submitted=%q", d, err, p.enters, p.submitted)
					}
					return
				case "edited":
					p.draft += " plus typed text"
				case "attached":
					p.attached = true
				}
				draft := p.draft
				d, err = tm.nudgeSessionDeliveryWith(t.Name(), "next", noPaste)
				if !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() || p.enters != keys || p.draft != draft {
					t.Fatalf("delivery=%+v err=%v keys=%d draft=%q", d, err, p.enters, p.draft)
				}
			})
		})
	}
}

func TestNudgeKeepsWrappedPasteWhenEnterIsLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, p := newRecoveryPane(t)
		p.loseEnter, p.width = true, 30
		message := strings.Repeat("a", 28) + strings.Repeat("b", 28)
		rendered := message[:28] + "\n" + message[28:]
		d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(rendered))
		if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted || p.enters == 0 || p.options[nudgeDraftPayloadOption] == "" {
			t.Fatalf("delivery=%+v err=%v Enters=%d options=%v", d, err, p.enters, p.options)
		}
	})
}
