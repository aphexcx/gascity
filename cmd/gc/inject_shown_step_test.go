package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
)

func shownStepRecordPathForTest(cityPath, sessionKey string) string {
	sum := sha256.Sum256([]byte(sessionKey))
	return filepath.Join(cityPath, ".gc", "inject", "shown", hex.EncodeToString(sum[:12])+".step.json")
}

func (f *injectShownFixture) createActiveStep(t *testing.T, title, desc string) (beads.Bead, beads.Bead) {
	t.Helper()
	mol := mustCreateInProgressStore(t, f.store, beads.Bead{
		Title:    "Formula: mol-worker",
		Type:     "molecule",
		Assignee: "worker",
	})
	step := mustCreateInProgressStore(t, f.store, beads.Bead{
		Title:       title,
		Description: desc,
		Type:        "step",
		Assignee:    "worker",
		ParentID:    mol.ID,
	})
	return mol, step
}

func (f *injectShownFixture) runNudgeDrain(t *testing.T, hookFormat, hookSessionID, transcriptPath string) string {
	t.Helper()
	var stdout bytes.Buffer
	f.runNudgeDrainTo(t, hookFormat, hookSessionID, transcriptPath, &stdout)
	return stdout.String()
}

func (f *injectShownFixture) runNudgeDrainTo(t *testing.T, hookFormat, hookSessionID, transcriptPath string, stdout io.Writer) {
	t.Helper()
	runNudgeDrainArgsTo(t, []string{f.sessionBead.ID}, hookFormat, hookSessionID, transcriptPath, stdout)
}

// runNudgeDrainArgsTo runs gc nudge drain --inject with the given session
// arguments; none is how a provider's prompt hook runs it.
func runNudgeDrainArgsTo(t *testing.T, args []string, hookFormat, hookSessionID, transcriptPath string, stdout io.Writer) {
	t.Helper()
	payload, err := json.Marshal(struct {
		SessionID      string `json:"session_id,omitempty"`
		TranscriptPath string `json:"transcript_path,omitempty"`
	}{
		SessionID:      hookSessionID,
		TranscriptPath: transcriptPath,
	})
	if err != nil {
		t.Fatalf("marshal hook stdin: %v", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	if _, err := w.Write(payload); err != nil {
		_ = r.Close()
		_ = w.Close()
		t.Fatalf("write pipe: %v", err)
	}
	_ = w.Close()

	prevStdin := os.Stdin
	os.Stdin = r
	defer func() {
		os.Stdin = prevStdin
		_ = r.Close()
	}()

	var stderr bytes.Buffer
	code := cmdNudgeDrainWithFormat(args, true, hookFormat, stdout, &stderr)
	if code != 0 {
		t.Fatalf("cmdNudgeDrainWithFormat = %d, want 0; stderr=%s", code, stderr.String())
	}
}

type nudgeAckSnapshot struct {
	ID             string
	Status         string
	State          string
	CommitBoundary string
	TerminalReason string
	CloseReason    string
}

func snapshotNudgeDrainState(t *testing.T, city string, store beads.Store, dueIDs []string) (pendingIDs, inFlightIDs, deadIDs []string, acks []nudgeAckSnapshot) {
	t.Helper()
	if err := withNudgeQueueState(city, func(state *nudgeQueueState) error {
		for _, item := range state.Pending {
			pendingIDs = append(pendingIDs, item.ID)
		}
		for _, item := range state.InFlight {
			inFlightIDs = append(inFlightIDs, item.ID)
		}
		for _, item := range state.Dead {
			deadIDs = append(deadIDs, item.ID)
		}
		return nil
	}); err != nil {
		t.Fatalf("withNudgeQueueState: %v", err)
	}
	all, err := store.List(beads.ListQuery{
		Label:         nudgeBeadLabel,
		IncludeClosed: true,
		TierMode:      beads.TierBoth,
		Limit:         50,
	})
	if err != nil {
		t.Fatalf("list nudge beads: %v", err)
	}
	for _, id := range dueIDs {
		var found *beads.Bead
		for i := range all {
			if all[i].Metadata["nudge_id"] == id {
				found = &all[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("nudge bead for %s not found (listed %d beads)", id, len(all))
		}
		acks = append(acks, nudgeAckSnapshot{
			ID:             id,
			Status:         found.Status,
			State:          found.Metadata["state"],
			CommitBoundary: found.Metadata["commit_boundary"],
			TerminalReason: found.Metadata["terminal_reason"],
			CloseReason:    found.Metadata["close_reason"],
		})
	}
	return pendingIDs, inFlightIDs, deadIDs, acks
}

// TestInjectShownStepRule2NudgeDrainEqualityAcrossRecordStates verifies Rule 2:
// the drained nudge items and their acks are identical with hook_text="new" (ON)
// as with hook_text absent (OFF), in every state of the step record (none, sent,
// confirmed, stale, dropped).
func TestInjectShownStepRule2NudgeDrainEqualityAcrossRecordStates(t *testing.T) {
	states := []string{"none", "sent", "confirmed", "stale", "dropped"}
	for _, stateName := range states {
		t.Run(stateName, func(t *testing.T) {
			baseNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

			runSide := func(hookText string) (string, []string, []string, []string, []nudgeAckSnapshot, []queuedNudge, beads.Bead) {
				now := baseNow
				prevNow := injectShownNow
				injectShownNow = func() time.Time { return now }
				defer func() { injectShownNow = prevNow }()

				f := seedInjectShownCity(t, hookText, "claude")
				_, step := f.createActiveStep(t, "Step 1: build feature", "Full instructions for step 1.")
				appendTranscriptUsageRow(t, f.transcriptPath, 50_000)

				conv := "conv-rule2-" + stateName
				switch stateName {
				case "none":
					// Fresh session: no prior prompt, no .step.json.
				case "sent":
					// Prompt 1 emitted full text; tag has not reached transcript yet.
					out1 := f.runNudgeDrain(t, "", conv, f.transcriptPath)
					if hookText == "new" && extractTrailingHookTag(out1) == "" {
						t.Fatalf("state=%s hook_text=new: prompt 1 missing trailing hook tag:\n%s", stateName, out1)
					}
				case "confirmed":
					// Prompt 1 emitted full text and reached transcript.
					out1 := f.runNudgeDrain(t, "", conv, f.transcriptPath)
					appendTranscriptHookAttachment(t, f.transcriptPath, out1)
				case "stale":
					// Confirmed, then confirmation TTL (> 2h) expires.
					out1 := f.runNudgeDrain(t, "", conv, f.transcriptPath)
					appendTranscriptHookAttachment(t, f.transcriptPath, out1)
					_ = f.runNudgeDrain(t, "", conv, f.transcriptPath)
					now = now.Add(2*time.Hour + 5*time.Minute)
				case "dropped":
					// Confirmed, then compaction drops the record.
					out1 := f.runNudgeDrain(t, "", conv, f.transcriptPath)
					appendTranscriptHookAttachment(t, f.transcriptPath, out1)
					_ = f.runNudgeDrain(t, "", conv, f.transcriptPath)
					appendTranscriptCompactBoundary(t, f.transcriptPath)
				}

				due1 := newQueuedNudgeWithOptions("worker", "nudge-alpha-payload", "session", time.Now().Add(-2*time.Minute), queuedNudgeOptions{
					ID:                "nudge-due-1",
					SessionID:         f.sessionBead.ID,
					SessionName:       "worker-session",
					ContinuationEpoch: "1",
				})
				due2 := newQueuedNudgeWithOptions("worker", "nudge-beta-payload", "mail", time.Now().Add(-time.Minute), queuedNudgeOptions{
					ID:                "nudge-due-2",
					SessionID:         f.sessionBead.ID,
					SessionName:       "worker-session",
					ContinuationEpoch: "1",
				})
				future := newQueuedNudgeWithOptions("worker", "nudge-future-payload", "session", time.Now().Add(10*time.Minute), queuedNudgeOptions{
					ID:                "nudge-future-3",
					SessionID:         f.sessionBead.ID,
					SessionName:       "worker-session",
					ContinuationEpoch: "1",
				})
				future.DeliverAfter = time.Now().Add(10 * time.Minute).UTC()

				for _, item := range []queuedNudge{due1, due2, future} {
					if err := enqueueQueuedNudgeWithStore(f.city, beads.NudgesStore{Store: f.store}, item); err != nil {
						t.Fatalf("enqueue %s: %v", item.ID, err)
					}
				}

				out := f.runNudgeDrain(t, "", conv, f.transcriptPath)
				pending, inFlight, dead, acks := snapshotNudgeDrainState(t, f.city, f.store, []string{due1.ID, due2.ID})
				return out, pending, inFlight, dead, acks, []queuedNudge{due1, due2}, step
			}

			offOut, offPending, offInFlight, offDead, offAcks, dueItems, _ := runSide("")
			onOut, onPending, onInFlight, onDead, onAcks, _, onStep := runSide("new")

			wantNudgeBlock := formatNudgeInjectOutput(dueItems)
			if !strings.Contains(offOut, wantNudgeBlock) {
				t.Fatalf("OFF output missing formatted nudge block:\ngot:\n%s\nwant substring:\n%s", offOut, wantNudgeBlock)
			}
			if !strings.Contains(onOut, wantNudgeBlock) {
				t.Fatalf("ON output missing formatted nudge block:\ngot:\n%s\nwant substring:\n%s", onOut, wantNudgeBlock)
			}

			if strings.Join(onPending, ",") != strings.Join(offPending, ",") || strings.Join(onPending, ",") != "nudge-future-3" {
				t.Fatalf("state=%s pending mismatch: ON=%v OFF=%v", stateName, onPending, offPending)
			}
			if len(onInFlight) != 0 || len(offInFlight) != 0 {
				t.Fatalf("state=%s in_flight mismatch: ON=%v OFF=%v", stateName, onInFlight, offInFlight)
			}
			if len(onDead) != 0 || len(offDead) != 0 {
				t.Fatalf("state=%s dead mismatch: ON=%v OFF=%v", stateName, onDead, offDead)
			}
			if len(onAcks) != len(offAcks) {
				t.Fatalf("state=%s ack count mismatch: ON=%d OFF=%d", stateName, len(onAcks), len(offAcks))
			}
			for i := range onAcks {
				if onAcks[i] != offAcks[i] {
					t.Fatalf("state=%s ack[%d] mismatch:\nON:  %+v\nOFF: %+v", stateName, i, onAcks[i], offAcks[i])
				}
				if onAcks[i].Status != "closed" || onAcks[i].State != "accepted_for_injection" || onAcks[i].CommitBoundary != "hook-transport-accepted" {
					t.Fatalf("state=%s unexpected ack[%d]: %+v", stateName, i, onAcks[i])
				}
			}

			// Verify ON actually applied the step-record semantics for this state.
			onStepPart := strings.TrimPrefix(onOut, wantNudgeBlock)
			switch stateName {
			case "none", "stale", "dropped":
				if !strings.Contains(onStepPart, onStep.Description) || extractTrailingHookTag(onStepPart) == "" {
					t.Fatalf("state=%s ON should emit full step with trailing tag after nudge block, got:\n%s", stateName, onStepPart)
				}
			case "sent":
				if onStepPart != formatWispStepPointer(&onStep) {
					t.Fatalf("state=%s ON should emit pointer while unconfirmed, got:\n%q\nwant:\n%q", stateName, onStepPart, formatWispStepPointer(&onStep))
				}
			case "confirmed":
				if onStepPart != "" {
					t.Fatalf("state=%s ON should omit step text once confirmed, got:\n%q", stateName, onStepPart)
				}
			}
		})
	}
}

// TestInjectShownStepLifecycleAndContextLoss covers Rule 4, Rule 5, and T1's
// Rule 5 context-loss triggers for the held ticket's text.
func TestInjectShownStepLifecycleAndContextLoss(t *testing.T) {
	t.Run("full_pointer_confirmed_and_ticket_changes", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		mol, step1 := f.createActiveStep(t, "Step 1: initial title", "Initial step description body.")
		appendTranscriptUsageRow(t, f.transcriptPath, 40_000)

		// Prompt 1: full text + trailing tag; record holds hash only.
		p1 := f.runNudgeDrain(t, "", "conv-life", f.transcriptPath)
		if !strings.Contains(p1, step1.Description) || !strings.Contains(p1, step1.Title) {
			t.Fatalf("prompt 1 missing full step text:\n%s", p1)
		}
		tag1 := extractTrailingHookTag(p1)
		if tag1 == "" {
			t.Fatalf("prompt 1 missing trailing hook tag:\n%s", p1)
		}
		rawRec, err := os.ReadFile(shownStepRecordPathForTest(f.city, f.sessionBead.ID))
		if err != nil {
			t.Fatalf("expected .step.json record file: %v", err)
		}
		if strings.Contains(string(rawRec), tag1) {
			t.Fatalf(".step.json must store only tag hash, never raw tag %q:\n%s", tag1, string(rawRec))
		}
		if strings.Contains(string(rawRec), step1.Description) {
			t.Fatalf(".step.json must not store step description text:\n%s", string(rawRec))
		}

		// Prompt 2 (unconfirmed): today's pointer, no tag, no full description.
		p2 := f.runNudgeDrain(t, "", "conv-life", f.transcriptPath)
		if p2 != formatWispStepPointer(&step1) {
			t.Fatalf("prompt 2 while unconfirmed:\ngot:\n%q\nwant:\n%q", p2, formatWispStepPointer(&step1))
		}

		// Tag lands in transcript -> Prompt 3 emits nothing.
		appendTranscriptHookAttachment(t, f.transcriptPath, p1)
		p3 := f.runNudgeDrain(t, "", "conv-life", f.transcriptPath)
		if p3 != "" {
			t.Fatalf("prompt 3 after confirmation should be empty, got:\n%q", p3)
		}

		// Changed title -> full text again with fresh tag.
		newTitle := "Step 1: revised title"
		if err := f.store.Update(step1.ID, beads.UpdateOpts{Title: &newTitle}); err != nil {
			t.Fatalf("update title: %v", err)
		}
		step1.Title = newTitle
		p4 := f.runNudgeDrain(t, "", "conv-life", f.transcriptPath)
		if !strings.Contains(p4, newTitle) || !strings.Contains(p4, step1.Description) {
			t.Fatalf("changed title must re-emit full step text:\n%s", p4)
		}
		tag4 := extractTrailingHookTag(p4)
		if tag4 == "" || tag4 == tag1 {
			t.Fatalf("changed title must carry a fresh trailing tag (got %q, prev %q)", tag4, tag1)
		}
		// Unconfirmed -> pointer with new title; confirmed -> empty.
		if ptr := f.runNudgeDrain(t, "", "conv-life", f.transcriptPath); ptr != formatWispStepPointer(&step1) {
			t.Fatalf("unconfirmed revised title should emit pointer, got:\n%q", ptr)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, p4)
		if silent := f.runNudgeDrain(t, "", "conv-life", f.transcriptPath); silent != "" {
			t.Fatalf("confirmed revised title should be empty, got:\n%q", silent)
		}

		// Changed description text -> full text again.
		newDesc := "Updated step instructions with new acceptance criteria."
		if err := f.store.Update(step1.ID, beads.UpdateOpts{Description: &newDesc}); err != nil {
			t.Fatalf("update description: %v", err)
		}
		step1.Description = newDesc
		p5 := f.runNudgeDrain(t, "", "conv-life", f.transcriptPath)
		if !strings.Contains(p5, newDesc) || extractTrailingHookTag(p5) == "" {
			t.Fatalf("changed description must re-emit full step text with tag:\n%s", p5)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, p5)
		if silent := f.runNudgeDrain(t, "", "conv-life", f.transcriptPath); silent != "" {
			t.Fatalf("confirmed revised description should be empty, got:\n%q", silent)
		}

		// New active step bead -> full text again.
		closed := "closed"
		if err := f.store.Update(step1.ID, beads.UpdateOpts{Status: &closed}); err != nil {
			t.Fatalf("close step1: %v", err)
		}
		step2 := mustCreateInProgressStore(t, f.store, beads.Bead{
			Title:       "Step 2: verify release",
			Description: "Run release checks for step 2.",
			Type:        "step",
			Assignee:    "worker",
			ParentID:    mol.ID,
		})
		p6 := f.runNudgeDrain(t, "", "conv-life", f.transcriptPath)
		if !strings.Contains(p6, step2.Description) || extractTrailingHookTag(p6) == "" {
			t.Fatalf("new step must emit full text with tag:\n%s", p6)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, p6)
		if silent := f.runNudgeDrain(t, "", "conv-life", f.transcriptPath); silent != "" {
			t.Fatalf("confirmed step 2 should be empty, got:\n%q", silent)
		}
	})

	t.Run("context_loss_triggers_resend_full", func(t *testing.T) {
		confirmStep := func(t *testing.T, f *injectShownFixture, conv string, step beads.Bead) string {
			t.Helper()
			out := f.runNudgeDrain(t, "", conv, f.transcriptPath)
			if !strings.Contains(out, step.Description) || extractTrailingHookTag(out) == "" {
				t.Fatalf("initial emit should be full+tag, got:\n%s", out)
			}
			appendTranscriptHookAttachment(t, f.transcriptPath, out)
			if silent := f.runNudgeDrain(t, "", conv, f.transcriptPath); silent != "" {
				t.Fatalf("expected silence after confirm, got:\n%q", silent)
			}
			return out
		}

		t.Run("compact_boundary", func(t *testing.T) {
			f := seedInjectShownCity(t, "new", "claude")
			_, step := f.createActiveStep(t, "Step C", "Compaction body.")
			appendTranscriptUsageRow(t, f.transcriptPath, 90_000)
			first := confirmStep(t, f, "conv-c", step)
			tagBefore := extractTrailingHookTag(first)

			appendTranscriptCompactBoundary(t, f.transcriptPath)
			resent := f.runNudgeDrain(t, "", "conv-c", f.transcriptPath)
			if !strings.Contains(resent, step.Description) || extractTrailingHookTag(resent) == "" {
				t.Fatalf("compact_boundary must resend full step text:\n%s", resent)
			}
			// Stale pre-compaction tag must not confirm the post-compaction block.
			appendTranscriptHookAttachment(t, f.transcriptPath, tagBefore)
			if ptr := f.runNudgeDrain(t, "", "conv-c", f.transcriptPath); ptr != formatWispStepPointer(&step) {
				t.Fatalf("stale pre-compaction tag must not confirm, want pointer, got:\n%q", ptr)
			}

			// Assistant, sidechain, truncated, and forged tags must not confirm either.
			tagResent := extractTrailingHookTag(resent)
			assistantRow, _ := json.Marshal(struct {
				Type    string `json:"type"`
				Content string `json:"content"`
			}{Type: "assistant", Content: tagResent})
			appendTranscriptRawLine(t, f.transcriptPath, string(assistantRow))
			sidechainRow, _ := json.Marshal(struct {
				Type        string `json:"type"`
				IsSidechain bool   `json:"isSidechain"`
				Content     string `json:"content"`
			}{Type: "attachment", IsSidechain: true, Content: tagResent})
			appendTranscriptRawLine(t, f.transcriptPath, string(sidechainRow))
			appendTranscriptHookAttachment(t, f.transcriptPath, tagResent[:len(tagResent)-2])
			appendTranscriptHookAttachment(t, f.transcriptPath, "[gc-hook-tag:0123456789abcdef0123456789abcdef]")
			if ptr := f.runNudgeDrain(t, "", "conv-c", f.transcriptPath); ptr != formatWispStepPointer(&step) {
				t.Fatalf("assistant/sidechain/truncated/forged tags must not confirm, want pointer, got:\n%q", ptr)
			}

			// Legitimate non-assistant attachment confirms and silences.
			appendTranscriptHookAttachment(t, f.transcriptPath, resent)
			if silent := f.runNudgeDrain(t, "", "conv-c", f.transcriptPath); silent != "" {
				t.Fatalf("expected silence after legitimate post-compaction confirm, got:\n%q", silent)
			}
		})

		t.Run("context_lost_count_raised", func(t *testing.T) {
			f := seedInjectShownCity(t, "new", "claude")
			_, step := f.createActiveStep(t, "Step L", "Context-lost count body.")
			confirmStep(t, f, "conv-l", step)

			bumpInjectContextLostCount(f.city, f.sessionBead.ID)
			resent := f.runNudgeDrain(t, "", "conv-l", f.transcriptPath)
			if !strings.Contains(resent, step.Description) || extractTrailingHookTag(resent) == "" {
				t.Fatalf("raised context-lost count must resend full step text:\n%s", resent)
			}
		})

		t.Run("new_conversation_key_session_id_and_epoch", func(t *testing.T) {
			f := seedInjectShownCity(t, "new", "claude")
			_, step := f.createActiveStep(t, "Step K", "New conversation key body.")
			confirmStep(t, f, "conv-k1", step)

			// New provider session id.
			resent1 := f.runNudgeDrain(t, "", "conv-k2", f.transcriptPath)
			if !strings.Contains(resent1, step.Description) || extractTrailingHookTag(resent1) == "" {
				t.Fatalf("new provider session_id must resend full step text:\n%s", resent1)
			}
			appendTranscriptHookAttachment(t, f.transcriptPath, resent1)
			if silent := f.runNudgeDrain(t, "", "conv-k2", f.transcriptPath); silent != "" {
				t.Fatalf("expected silence after confirming conv-k2, got:\n%q", silent)
			}

			// Bumped continuation epoch.
			if err := f.store.SetMetadata(f.sessionBead.ID, "continuation_epoch", "2"); err != nil {
				t.Fatalf("bump continuation_epoch: %v", err)
			}
			resent2 := f.runNudgeDrain(t, "", "conv-k2", f.transcriptPath)
			if !strings.Contains(resent2, step.Description) || extractTrailingHookTag(resent2) == "" {
				t.Fatalf("bumped continuation_epoch must resend full step text:\n%s", resent2)
			}
		})

		t.Run("context_size_halved", func(t *testing.T) {
			f := seedInjectShownCity(t, "new", "claude")
			_, step := f.createActiveStep(t, "Step H", "Context size halved body.")
			appendTranscriptUsageRow(t, f.transcriptPath, 100_000)
			confirmStep(t, f, "conv-h", step)

			appendTranscriptUsageRow(t, f.transcriptPath, 40_000)
			resent := f.runNudgeDrain(t, "", "conv-h", f.transcriptPath)
			if !strings.Contains(resent, step.Description) || extractTrailingHookTag(resent) == "" {
				t.Fatalf("context size halved must resend full step text:\n%s", resent)
			}
		})

		t.Run("corrupt_record_missing_shorter_over_budget_and_ttl", func(t *testing.T) {
			now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
			prevNow := injectShownNow
			injectShownNow = func() time.Time { return now }
			t.Cleanup(func() { injectShownNow = prevNow })

			f := seedInjectShownCity(t, "new", "claude")
			_, step := f.createActiveStep(t, "Step F", "Fail-open triggers body.")
			confirmStep(t, f, "conv-f", step)

			// Corrupt .step.json.
			if err := os.WriteFile(shownStepRecordPathForTest(f.city, f.sessionBead.ID), []byte("{corrupt"), 0o644); err != nil {
				t.Fatalf("corrupt .step.json: %v", err)
			}
			if got := confirmStep(t, f, "conv-f", step); !strings.Contains(got, step.Description) {
				t.Fatalf("corrupt record must resend full step text")
			}

			// Shorter transcript (truncated).
			if err := os.Truncate(f.transcriptPath, 0); err != nil {
				t.Fatalf("truncate transcript: %v", err)
			}
			if got := confirmStep(t, f, "conv-f", step); !strings.Contains(got, step.Description) {
				t.Fatalf("shorter transcript must resend full step text")
			}

			// Missing transcript file.
			missingPath := filepath.Join(f.city, "missing.jsonl")
			resentMissing := f.runNudgeDrain(t, "", "conv-f", missingPath)
			if !strings.Contains(resentMissing, step.Description) || extractTrailingHookTag(resentMissing) == "" {
				t.Fatalf("missing transcript must resend full step text:\n%s", resentMissing)
			}

			// Re-confirm on real transcript, then exceed 2h TTL.
			_ = confirmStep(t, f, "conv-f", step)
			now = now.Add(2*time.Hour + time.Minute)
			resentTTL := f.runNudgeDrain(t, "", "conv-f", f.transcriptPath)
			if !strings.Contains(resentTTL, step.Description) || extractTrailingHookTag(resentTTL) == "" {
				t.Fatalf("expired 2h TTL must resend full step text:\n%s", resentTTL)
			}
			appendTranscriptHookAttachment(t, f.transcriptPath, resentTTL)
			if silent := f.runNudgeDrain(t, "", "conv-f", f.transcriptPath); silent != "" {
				t.Fatalf("expected silence after TTL re-confirm, got:\n%q", silent)
			}

			// Over 4 MiB unread transcript budget.
			bigLine := `{"type":"user","content":"` + strings.Repeat("x", injectShownMaxReadBytes+1024) + `"}`
			appendTranscriptRawLine(t, f.transcriptPath, bigLine)
			resentBig := f.runNudgeDrain(t, "", "conv-f", f.transcriptPath)
			if !strings.Contains(resentBig, step.Description) || extractTrailingHookTag(resentBig) == "" {
				t.Fatalf("over-4MiB transcript must resend full step text:\n%s", resentBig)
			}
		})

		t.Run("over_200ms_budget_resends_full", func(t *testing.T) {
			baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
			slow := false
			tick := 0
			prevNow := injectShownNow
			injectShownNow = func() time.Time {
				if !slow {
					return baseTime
				}
				tick++
				return baseTime.Add(time.Duration(tick) * 120 * time.Millisecond)
			}
			t.Cleanup(func() { injectShownNow = prevNow })

			f := seedInjectShownCity(t, "new", "claude")
			_, step := f.createActiveStep(t, "Step T", "Time budget body.")
			confirmStep(t, f, "conv-t", step)

			appendTranscriptRawLine(t, f.transcriptPath, `{"type":"user","content":"next"}`)
			slow = true
			resent := f.runNudgeDrain(t, "", "conv-t", f.transcriptPath)
			if !strings.Contains(resent, step.Description) || extractTrailingHookTag(resent) == "" {
				t.Fatalf("over-200ms transcript scan must resend full step text:\n%s", resent)
			}
		})
	})

	t.Run("prime_session_start_confirmed_and_unconfirmed", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step P", "SessionStart step instructions.")
		// Prior compaction before SessionStart.
		appendTranscriptUsageRow(t, f.transcriptPath, 140_000)
		appendTranscriptCompactBoundary(t, f.transcriptPath)

		// Preview (consumeHandoff=false): tagged text, no afterDelivery, no .step.json written.
		preview := primeHookContextSuffix(f.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-prime-step",
		}, io.Discard, false)
		if !strings.Contains(preview.text, step.Description) || extractTrailingHookTag(preview.text) == "" {
			t.Fatalf("prime preview should carry full step + trailing tag:\n%s", preview.text)
		}
		if preview.afterDelivery != nil {
			t.Fatalf("prime preview (consumeHandoff=false) must not set step afterDelivery")
		}
		if _, err := os.Stat(shownStepRecordPathForTest(f.city, f.sessionBead.ID)); !os.IsNotExist(err) {
			t.Fatalf("prime preview must not write .step.json, stat err=%v", err)
		}

		// Real SessionStart (consumeHandoff=true): seeds .step.json via afterDelivery.
		realPrime := primeHookContextSuffix(f.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-prime-step",
		}, io.Discard, true)
		if !strings.Contains(realPrime.text, step.Description) || extractTrailingHookTag(realPrime.text) == "" {
			t.Fatalf("real prime should carry full step + trailing tag:\n%s", realPrime.text)
		}
		if realPrime.afterDelivery == nil {
			t.Fatalf("real prime must provide afterDelivery to seed .step.json")
		}
		realPrime.afterDelivery()

		// Case A: prime output reaches transcript -> first prompt confirms it and emits nothing!
		appendTranscriptHookAttachment(t, f.transcriptPath, realPrime.text)
		if first := f.runNudgeDrain(t, "", "conv-prime-step", f.transcriptPath); first != "" {
			t.Fatalf("first prompt after confirmed prime step must be empty, got:\n%q", first)
		}

		// Case A2: SessionStart with BOTH held step AND unread mail chains both
		// afterDelivery callbacks so both hooks confirm and go silent on prompt 1.
		fBoth := seedInjectShownCity(t, "new", "claude")
		_, stepBoth := fBoth.createActiveStep(t, "Step Both", "Combined SessionStart step.")
		mBoth := fBoth.sendMail(t, "alice", "subj-both", "mail body both")
		primeBoth := primeHookContextSuffix(fBoth.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-prime-both",
		}, io.Discard, true)
		if !strings.Contains(primeBoth.text, stepBoth.Description) || !strings.Contains(primeBoth.text, "- "+mBoth.ID+" ") {
			t.Fatalf("combined prime missing step or mail:\n%s", primeBoth.text)
		}
		if primeBoth.afterDelivery == nil {
			t.Fatalf("combined prime missing afterDelivery")
		}
		primeBoth.afterDelivery()
		appendTranscriptHookAttachment(t, fBoth.transcriptPath, primeBoth.text)
		if firstStep := fBoth.runNudgeDrain(t, "", "conv-prime-both", fBoth.transcriptPath); firstStep != "" {
			t.Fatalf("combined prime: first nudge drain should confirm step and emit empty, got:\n%q", firstStep)
		}
		if firstMail := fBoth.runMailCheck(t, "", "conv-prime-both", fBoth.transcriptPath); firstMail != injectShownCountLineForTest(1) {
			t.Fatalf("combined prime: first mail check should confirm mail and leave only the unread-count line, got:\n%q", firstMail)
		}

		// Case B: prime output does NOT reach transcript -> first prompt must send full text (never pointer or empty!).
		f2 := seedInjectShownCity(t, "new", "claude")
		_, step2 := f2.createActiveStep(t, "Step P2", "Unconfirmed SessionStart step instructions.")
		prime2 := primeHookContextSuffix(f2.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-prime-miss",
		}, io.Discard, true)
		if prime2.afterDelivery != nil {
			prime2.afterDelivery()
		}
		first2 := f2.runNudgeDrain(t, "", "conv-prime-miss", f2.transcriptPath)
		if !strings.Contains(first2, step2.Description) || extractTrailingHookTag(first2) == "" {
			t.Fatalf("unconfirmed prime must fall back to full step text on first prompt, got:\n%s", first2)
		}
	})

	t.Run("gating_off_non_claude_env_and_empty_transcript", func(t *testing.T) {
		// Switch off: byte-identical untagged full -> pointer, no .step.json.
		fOff := seedInjectShownCity(t, "", "claude")
		_, stepOff := fOff.createActiveStep(t, "Step Off", "Off body.")
		out1 := fOff.runNudgeDrain(t, "", "conv-off", fOff.transcriptPath)
		if out1 != formatWispStepReminder(&stepOff) {
			t.Fatalf("switch off prompt 1 mismatch:\ngot:\n%q\nwant:\n%q", out1, formatWispStepReminder(&stepOff))
		}
		appendTranscriptHookAttachment(t, fOff.transcriptPath, out1)
		out2 := fOff.runNudgeDrain(t, "", "conv-off", fOff.transcriptPath)
		if out2 != formatWispStepPointer(&stepOff) {
			t.Fatalf("switch off prompt 2 must stay pointer:\ngot:\n%q\nwant:\n%q", out2, formatWispStepPointer(&stepOff))
		}
		if _, err := os.Stat(shownStepRecordPathForTest(fOff.city, fOff.sessionBead.ID)); !os.IsNotExist(err) {
			t.Fatalf("switch off must not create .step.json, stat err=%v", err)
		}

		// Non-Claude provider keeps today's untagged full -> pointer.
		fCodex := seedInjectShownCity(t, "new", "codex")
		_, stepCodex := fCodex.createActiveStep(t, "Step Codex", "Codex body.")
		c1 := fCodex.runNudgeDrain(t, "", "conv-codex", fCodex.transcriptPath)
		if c1 != formatWispStepReminder(&stepCodex) {
			t.Fatalf("non-Claude prompt 1 must be untagged:\ngot:\n%q", c1)
		}
		appendTranscriptHookAttachment(t, fCodex.transcriptPath, c1)
		if c2 := fCodex.runNudgeDrain(t, "", "conv-codex", fCodex.transcriptPath); c2 != formatWispStepPointer(&stepCodex) {
			t.Fatalf("non-Claude prompt 2 must stay pointer:\ngot:\n%q", c2)
		}

		// GC_HOOK_TEXT=always forces off.
		fEnv := seedInjectShownCity(t, "new", "claude")
		t.Setenv("GC_HOOK_TEXT", "always")
		_, stepEnv := fEnv.createActiveStep(t, "Step Env", "Env override body.")
		e1 := fEnv.runNudgeDrain(t, "", "conv-env", fEnv.transcriptPath)
		if e1 != formatWispStepReminder(&stepEnv) {
			t.Fatalf("GC_HOOK_TEXT=always prompt 1 must be untagged:\ngot:\n%q", e1)
		}
		appendTranscriptHookAttachment(t, fEnv.transcriptPath, e1)
		if e2 := fEnv.runNudgeDrain(t, "", "conv-env", fEnv.transcriptPath); e2 != formatWispStepPointer(&stepEnv) {
			t.Fatalf("GC_HOOK_TEXT=always prompt 2 must stay pointer:\ngot:\n%q", e2)
		}

		// Non-empty hookFormat (e.g. "codex") keeps untagged JSON hook output.
		fFmt := seedInjectShownCity(t, "new", "claude")
		_, stepFmt := fFmt.createActiveStep(t, "Step Fmt", "Format gate body.")
		fmt1 := fFmt.runNudgeDrain(t, "codex", "conv-fmt", fFmt.transcriptPath)
		if !strings.Contains(fmt1, stepFmt.Description) || strings.Contains(fmt1, injectShownTagPrefix) {
			t.Fatalf("non-empty hookFormat prompt 1 must emit untagged JSON payload:\n%s", fmt1)
		}
		appendTranscriptHookAttachment(t, fFmt.transcriptPath, fmt1)
		fmt2 := fFmt.runNudgeDrain(t, "codex", "conv-fmt", fFmt.transcriptPath)
		if !strings.Contains(fmt2, "Active step:") || strings.Contains(fmt2, injectShownTagPrefix) {
			t.Fatalf("non-empty hookFormat prompt 2 must stay untagged pointer:\n%s", fmt2)
		}

		// Empty transcript_path on stdin keeps today's untagged marker + pointer.
		fNoTr := seedInjectShownCity(t, "new", "claude")
		_, stepNoTr := fNoTr.createActiveStep(t, "Step NoTr", "No transcript body.")
		n1 := fNoTr.runNudgeDrain(t, "", "conv-notr", "")
		if n1 != formatWispStepReminder(&stepNoTr) {
			t.Fatalf("empty transcript_path prompt 1 must be untagged:\ngot:\n%q", n1)
		}
		if n2 := fNoTr.runNudgeDrain(t, "", "conv-notr", ""); n2 != formatWispStepPointer(&stepNoTr) {
			t.Fatalf("empty transcript_path prompt 2 must be pointer:\ngot:\n%q", n2)
		}
	})
}

// TestInjectShownStepSizeLimitCutNotConfirmed verifies Rule 5: the step text's
// tag is the last thing in its block, so a payload cut by a hook-text size limit
// is never confirmed and the step text is sent again (full after cut prime;
// pointer and never silence after cut prompt, then full again once TTL expires).
func TestInjectShownStepSizeLimitCutNotConfirmed(t *testing.T) {
	const hookSizeLimit = 10_000
	largeDesc := strings.Repeat("Detailed step instructions line for size-limit test.\n", 320) // > 16 KiB

	t.Run("prime_cut_not_confirmed_resends_full", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step Large Prime", largeDesc)

		primeInj := primeHookContextSuffix(f.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-size-prime",
		}, io.Discard, true)
		if len(primeInj.text) <= hookSizeLimit {
			t.Fatalf("test fixture too small: len=%d <= %d", len(primeInj.text), hookSizeLimit)
		}
		tag := extractTrailingHookTag(primeInj.text)
		if tag == "" {
			t.Fatalf("prime step block missing trailing tag")
		}
		if !strings.HasSuffix(strings.TrimRight(primeInj.text, "\n"), tag) {
			t.Fatalf("tag must be the very last thing in the step block")
		}
		if primeInj.afterDelivery != nil {
			primeInj.afterDelivery()
		}

		// Simulate hook-text size limit slicing off the tail (including the tag).
		cut := primeInj.text[:hookSizeLimit]
		if strings.Contains(cut, tag) {
			t.Fatalf("cut payload should not contain trailing tag")
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, cut)

		// Prompt 1 must NOT treat the cut prime block as confirmed and must send full text again.
		p1 := f.runNudgeDrain(t, "", "conv-size-prime", f.transcriptPath)
		if !strings.Contains(p1, step.Description) || extractTrailingHookTag(p1) == "" {
			t.Fatalf("after cut prime block, prompt 1 must resend full step text with tag, got len=%d", len(p1))
		}
	})

	t.Run("prompt_cut_not_confirmed_and_nudge_delivered", func(t *testing.T) {
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		prevNow := injectShownNow
		injectShownNow = func() time.Time { return now }
		t.Cleanup(func() { injectShownNow = prevNow })

		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step Large Prompt", largeDesc)

		nudgeItem := newQueuedNudgeWithOptions("worker", "deliver-with-large-step", "session", time.Now().Add(-time.Minute), queuedNudgeOptions{
			ID:                "nudge-large-step",
			SessionID:         f.sessionBead.ID,
			SessionName:       "worker-session",
			ContinuationEpoch: "1",
		})
		if err := enqueueQueuedNudgeWithStore(f.city, beads.NudgesStore{Store: f.store}, nudgeItem); err != nil {
			t.Fatalf("enqueue: %v", err)
		}

		p1 := f.runNudgeDrain(t, "", "conv-size-prompt", f.transcriptPath)
		if !strings.Contains(p1, "deliver-with-large-step") {
			t.Fatalf("combined prompt 1 missing queued nudge")
		}
		tag1 := extractTrailingHookTag(p1)
		if tag1 == "" {
			t.Fatalf("combined prompt 1 missing trailing step tag")
		}
		if !strings.HasSuffix(strings.TrimRight(p1, "\n"), tag1) {
			t.Fatalf("step tag must be the very last thing in the combined payload")
		}

		// Simulate size-limit truncation slicing off the end (including tag1).
		cut := p1[:hookSizeLimit]
		if strings.Contains(cut, tag1) {
			t.Fatalf("cut payload should not contain trailing tag")
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, cut)

		// Prompt 2: cut block is NOT confirmed -> must NOT go silent; sends pointer.
		p2 := f.runNudgeDrain(t, "", "conv-size-prompt", f.transcriptPath)
		if p2 != formatWispStepPointer(&step) {
			t.Fatalf("after cut prompt 1, prompt 2 must not be silent (want pointer), got:\n%q", p2)
		}

		// After 2h pending TTL expires, full text is sent again.
		now = now.Add(2*time.Hour + time.Minute)
		p3 := f.runNudgeDrain(t, "", "conv-size-prompt", f.transcriptPath)
		if !strings.Contains(p3, step.Description) || extractTrailingHookTag(p3) == "" {
			t.Fatalf("after TTL on unconfirmed cut block, full text must be sent again, got len=%d", len(p3))
		}

		// Once an untruncated block lands in the transcript, next prompt confirms and silences it.
		appendTranscriptHookAttachment(t, f.transcriptPath, p3)
		if p4 := f.runNudgeDrain(t, "", "conv-size-prompt", f.transcriptPath); p4 != "" {
			t.Fatalf("after untruncated block confirmed, prompt 4 should be empty, got:\n%q", p4)
		}
	})
}

type spyStepRecordWriter struct {
	recPath          string
	buf              bytes.Buffer
	recordDuringCall []byte
	statErr          error
}

func (w *spyStepRecordWriter) Write(p []byte) (int, error) {
	if w.recordDuringCall == nil && w.statErr == nil {
		w.recordDuringCall, w.statErr = os.ReadFile(w.recPath)
	}
	return w.buf.Write(p)
}

// TestInjectShownStepRecordWrittenBeforeClaimAndWrite verifies Rule 3: with
// hook_text="new" on Claude Code, the step record read and write happen before
// the nudge claim and payload write (nothing new runs between claim and ack).
func TestInjectShownStepRecordWrittenBeforeClaimAndWrite(t *testing.T) {
	f := seedInjectShownCity(t, "new", "claude")
	_, step := f.createActiveStep(t, "Step Rule3", "Before-claim body.")
	recPath := shownStepRecordPathForTest(f.city, f.sessionBead.ID)

	// Sub-check 1: even when stdout write fails, .step.json was ALREADY written
	// before the claim/write attempt (not in a post-write callback).
	f.runNudgeDrainTo(t, "", "conv-rule3", f.transcriptPath, failingHookWriter{})

	raw, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatalf("expected .step.json to be written before claim/write, err=%v", err)
	}
	if !strings.Contains(string(raw), step.ID) {
		t.Fatalf(".step.json missing step ID %s:\n%s", step.ID, string(raw))
	}

	// Because the failed write never placed a tag in the transcript, the step
	// must NOT be confirmed on the next prompt (emits pointer, never silence).
	next := f.runNudgeDrain(t, "", "conv-rule3", f.transcriptPath)
	if next != formatWispStepPointer(&step) {
		t.Fatalf("after failed write (no tag in transcript), next prompt must not go silent (want pointer), got:\n%q", next)
	}

	// Sub-check 2: with a queued nudge and succeeding writer, snapshot .step.json
	// DURING stdout.Write (after claim, before ack) and prove it is already
	// written and byte-identical after cmdNudgeDrainWithFormat returns (zero
	// record writes between claim/write and ack).
	f2 := seedInjectShownCity(t, "new", "claude")
	_, step2 := f2.createActiveStep(t, "Step Rule3 Nudge", "Before-claim with nudge body.")
	recPath2 := shownStepRecordPathForTest(f2.city, f2.sessionBead.ID)
	item := newQueuedNudgeWithOptions("worker", "rule3-nudge-item", "session", time.Now().Add(-time.Minute), queuedNudgeOptions{
		ID:                "nudge-rule3",
		SessionID:         f2.sessionBead.ID,
		SessionName:       "worker-session",
		ContinuationEpoch: "1",
	})
	if err := enqueueQueuedNudgeWithStore(f2.city, beads.NudgesStore{Store: f2.store}, item); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	spy := &spyStepRecordWriter{recPath: recPath2}
	f2.runNudgeDrainTo(t, "", "conv-rule3-nudge", f2.transcriptPath, spy)
	if spy.statErr != nil || len(spy.recordDuringCall) == 0 {
		t.Fatalf("expected .step.json to exist BEFORE stdout.Write (before claim), err=%v", spy.statErr)
	}
	if !strings.Contains(string(spy.recordDuringCall), step2.ID) {
		t.Fatalf(".step.json during write missing step ID %s:\n%s", step2.ID, string(spy.recordDuringCall))
	}
	afterReturn, err := os.ReadFile(recPath2)
	if err != nil {
		t.Fatalf("read .step.json after return: %v", err)
	}
	if !bytes.Equal(spy.recordDuringCall, afterReturn) {
		t.Fatalf(".step.json changed between stdout.Write and ack/return:\nduring:\n%s\nafter:\n%s", string(spy.recordDuringCall), string(afterReturn))
	}
}

// TestInjectShownStepSequenceWithHeldTicketsAndNudges extends T1's random
// sequence test with held tickets (including step changes, title edits, and
// description edits), verifying both invariants:
//  1. Every queued nudge is written exactly once and acked.
//  2. After every loss of context or ticket change, the held ticket's text
//     reaches a kept output (the hook never goes silent without the current
//     ticket's full text already in a kept transcript block since the last loss).
func TestInjectShownStepSequenceWithHeldTicketsAndNudges(t *testing.T) {
	f := seedInjectShownCity(t, "new", "claude")
	rng := rand.New(rand.NewPCG(20261209, 2))

	mol, currentStep := f.createActiveStep(t, "Step 1: initial work", "STEP-BODY-v1")
	stepVersion := 1
	stepSeq := 1

	hookSessionID := "conv-stepseq-1"
	epoch := 1
	contextTokens := 40_000
	appendTranscriptUsageRow(t, f.transcriptPath, contextTokens)

	// Ground truth since the last loss of context (or ticket change for step).
	stepFullInTranscript := false
	stepAnyInTranscript := false
	needFirstKeptFull := true // true when no prompt has fired yet since last loss/change

	mailCoveredSinceLoss := map[string]bool{}
	activeUnread := []string{}
	enqueuedNudges := map[string]int{}
	nudgeCounter := 0
	mailCounter := 0
	stepSuppressedCount := 0
	mailSuppressedCount := 0

	for i := 0; i < 4; i++ {
		mailCounter++
		m := f.sendMail(t, "sender", fmt.Sprintf("init-%d", mailCounter), fmt.Sprintf("body %d", mailCounter))
		activeUnread = append(activeUnread, m.ID)
	}

	resetForLoss := func() {
		stepFullInTranscript = false
		stepAnyInTranscript = false
		needFirstKeptFull = true
		clear(mailCoveredSinceLoss)
	}

	for stepIdx := 0; stepIdx < 80; stepIdx++ {
		action := rng.IntN(100)
		switch {
		case action < 14:
			// New mail arrives.
			mailCounter++
			m := f.sendMail(t, "sender", fmt.Sprintf("mail-%d", mailCounter), fmt.Sprintf("body %d", mailCounter))
			activeUnread = append(activeUnread, m.ID)
		case action < 22 && len(activeUnread) > 0:
			// Existing mail is read.
			idx := rng.IntN(len(activeUnread))
			id := activeUnread[idx]
			if err := f.mp.MarkRead(id); err != nil {
				t.Fatalf("step %d MarkRead(%s): %v", stepIdx, id, err)
			}
			activeUnread = append(activeUnread[:idx], activeUnread[idx+1:]...)
			delete(mailCoveredSinceLoss, id)
		case action < 34:
			// Enqueue a queued nudge.
			nudgeCounter++
			marker := fmt.Sprintf("STEPSEQ-NUDGE-%03d", nudgeCounter)
			enqueuedNudges[marker] = 0
			item := newQueuedNudgeWithOptions("worker", marker, "session", time.Now().Add(-time.Minute), queuedNudgeOptions{
				SessionID:         f.sessionBead.ID,
				SessionName:       "worker-session",
				ContinuationEpoch: fmt.Sprintf("%d", epoch),
			})
			if err := enqueueQueuedNudgeWithStore(f.city, beads.NudgesStore{Store: f.store}, item); err != nil {
				t.Fatalf("step %d enqueue: %v", stepIdx, err)
			}
		case action < 40:
			// Ticket title changes.
			stepVersion++
			newTitle := fmt.Sprintf("Step %d: title v%d", stepSeq, stepVersion)
			if err := f.store.Update(currentStep.ID, beads.UpdateOpts{Title: &newTitle}); err != nil {
				t.Fatalf("step %d update title: %v", stepIdx, err)
			}
			currentStep.Title = newTitle
			stepFullInTranscript = false
			stepAnyInTranscript = false
			needFirstKeptFull = true
		case action < 46:
			// Ticket description changes.
			stepVersion++
			newDesc := fmt.Sprintf("STEP-BODY-v%d", stepVersion)
			if err := f.store.Update(currentStep.ID, beads.UpdateOpts{Description: &newDesc}); err != nil {
				t.Fatalf("step %d update desc: %v", stepIdx, err)
			}
			currentStep.Description = newDesc
			stepFullInTranscript = false
			stepAnyInTranscript = false
			needFirstKeptFull = true
		case action < 51:
			// Advance to a brand new held step bead.
			closed := "closed"
			if err := f.store.Update(currentStep.ID, beads.UpdateOpts{Status: &closed}); err != nil {
				t.Fatalf("step %d close old step: %v", stepIdx, err)
			}
			stepSeq++
			stepVersion++
			currentStep = mustCreateInProgressStore(t, f.store, beads.Bead{
				Title:       fmt.Sprintf("Step %d: title v%d", stepSeq, stepVersion),
				Description: fmt.Sprintf("STEP-BODY-v%d", stepVersion),
				Type:        "step",
				Assignee:    "worker",
				ParentID:    mol.ID,
			})
			stepFullInTranscript = false
			stepAnyInTranscript = false
			needFirstKeptFull = true
		case action < 57:
			// Compaction via compact_boundary row.
			appendTranscriptCompactBoundary(t, f.transcriptPath)
			contextTokens = 20_000
			appendTranscriptUsageRow(t, f.transcriptPath, contextTokens)
			resetForLoss()
		case action < 62:
			// Context-lost count raised (auto-handoff).
			bumpInjectContextLostCount(f.city, f.sessionBead.ID)
			resetForLoss()
		case action < 67:
			// Handoff: bump continuation_epoch + new provider session id + new transcript.
			epoch++
			if err := f.store.SetMetadata(f.sessionBead.ID, "continuation_epoch", fmt.Sprintf("%d", epoch)); err != nil {
				t.Fatalf("step %d bump epoch: %v", stepIdx, err)
			}
			hookSessionID = fmt.Sprintf("conv-stepseq-%d", epoch)
			f.transcriptPath = filepath.Join(f.city, fmt.Sprintf("transcript-stepseq-%d.jsonl", epoch))
			if err := os.WriteFile(f.transcriptPath, nil, 0o644); err != nil {
				t.Fatalf("step %d create transcript: %v", stepIdx, err)
			}
			contextTokens = 30_000
			appendTranscriptUsageRow(t, f.transcriptPath, contextTokens)
			resetForLoss()
		case action < 72:
			// Resume into same conversation.
			contextTokens += 1_000
			appendTranscriptUsageRow(t, f.transcriptPath, contextTokens)
		default:
			// Prompt runs BOTH hooks!
			// Hook 1: nudge drain --inject.
			nudgeText := f.runNudgeDrain(t, "", hookSessionID, f.transcriptPath)
			for marker := range enqueuedNudges {
				if strings.Contains(nudgeText, marker) {
					enqueuedNudges[marker]++
				}
			}

			hasFullStep := strings.Contains(nudgeText, currentStep.Description) && strings.Contains(nudgeText, currentStep.Title)
			hasPointer := strings.Contains(nudgeText, formatWispStepPointer(&currentStep))
			stepLost := rng.IntN(5) == 0 // 20% simulated lost hook output

			if !hasFullStep && !hasPointer {
				// Step text was omitted (suppressed). This is ONLY valid if the full text
				// already reached a kept transcript row since the last loss/change!
				if !stepFullInTranscript {
					t.Fatalf("step %d: hook suppressed step text before full text reached transcript (step=%s title=%q desc=%q out=%q)",
						stepIdx, currentStep.ID, currentStep.Title, currentStep.Description, nudgeText)
				}
				stepSuppressedCount++
			}
			if needFirstKeptFull && !stepLost {
				// The very first prompt after a loss or ticket change was kept: it MUST carry the full text.
				if !hasFullStep {
					t.Fatalf("step %d: first prompt after loss/change was kept but lacked full step text (got %q)", stepIdx, nudgeText)
				}
			}
			needFirstKeptFull = false

			if !stepLost {
				if nudgeText != "" {
					appendTranscriptHookAttachment(t, f.transcriptPath, nudgeText)
				}
				if hasFullStep {
					stepFullInTranscript = true
					stepAnyInTranscript = true
				} else if hasPointer {
					stepAnyInTranscript = true
				}
				if !stepAnyInTranscript {
					t.Fatalf("step %d: after kept prompt, neither full step text nor pointer reached transcript since last loss/change", stepIdx)
				}
			}

			// Hook 2: mail check --inject.
			mailOut := f.runMailCheck(t, "", hookSessionID, f.transcriptPath)
			mailLost := rng.IntN(5) == 0
			if mailOut == "" || isInjectShownCountLine(mailOut) {
				mailSuppressedCount++
			} else if !mailLost {
				appendTranscriptHookAttachment(t, f.transcriptPath, mailOut)
				for _, id := range activeUnread {
					mailCoveredSinceLoss[id] = true
				}
			}
			if !mailLost {
				for _, id := range activeUnread {
					if !mailCoveredSinceLoss[id] {
						t.Fatalf("step %d: unread mail %s not covered in transcript since last loss", stepIdx, id)
					}
				}
			}
		}
	}

	// Final kept drain to flush any trailing queued nudges and confirm final held ticket.
	finalNudge := f.runNudgeDrain(t, "", hookSessionID, f.transcriptPath)
	for marker := range enqueuedNudges {
		if strings.Contains(finalNudge, marker) {
			enqueuedNudges[marker]++
		}
	}
	for marker, count := range enqueuedNudges {
		if count != 1 {
			t.Fatalf("queued nudge %s was written %d time(s), want exactly 1", marker, count)
		}
	}
	if stepSuppressedCount == 0 {
		t.Fatalf("expected hook_text=\"new\" to suppress at least one repeated step block, got 0")
	}
	if mailSuppressedCount == 0 {
		t.Fatalf("expected hook_text=\"new\" to suppress at least one repeated mail block, got 0")
	}
}

// TestInjectShownStepHandoffAutoKeyOnDropsStepRecord verifies Point 1(b) for T2:
// with hook_text="new" on a Claude session and a .step.json record confirmed in
// the transcript (with no .mail.json beside it), gc handoff --auto raises the
// context-lost counter so the next prompt resends the full step text with a
// fresh tag.
func TestInjectShownStepHandoffAutoKeyOnDropsStepRecord(t *testing.T) {
	f := seedInjectShownCity(t, "new", "claude")
	_, step := f.createActiveStep(t, "Step 1: build feature", "Full step instructions for handoff test.")

	first := f.runNudgeDrain(t, "", "conv-step-handoff", f.transcriptPath)
	tag1 := extractTrailingHookTag(first)
	if tag1 == "" || !strings.Contains(first, step.Title) || !strings.Contains(first, step.Description) {
		t.Fatalf("first prompt missing full step text or tag:\n%s", first)
	}
	appendTranscriptHookAttachment(t, f.transcriptPath, first)

	if second := f.runNudgeDrain(t, "", "conv-step-handoff", f.transcriptPath); second != "" {
		t.Fatalf("expected silence after step text confirmed in transcript, got:\n%s", second)
	}

	// Run real PreCompact handoff --auto without mutating the transcript.
	var handoffOut, handoffErr bytes.Buffer
	if code := cmdHandoffWithForce([]string{"context cycle"}, "", true, "", false, &handoffOut, &handoffErr); code != 0 {
		t.Fatalf("cmdHandoffWithForce --auto = %d, want 0; stderr=%s", code, handoffErr.String())
	}

	after := f.runNudgeDrain(t, "", "conv-step-handoff", f.transcriptPath)
	tag2 := extractTrailingHookTag(after)
	if tag2 == "" || tag2 == tag1 {
		t.Fatalf("expected fresh hook tag after handoff --auto (tag1=%q, tag2=%q):\n%s", tag1, tag2, after)
	}
	if !strings.Contains(after, step.Title) || !strings.Contains(after, step.Description) {
		t.Fatalf("post-handoff prompt did not resend full step text (%q / %q):\n%s", step.Title, step.Description, after)
	}

	appendTranscriptHookAttachment(t, f.transcriptPath, after)
	if silent := f.runNudgeDrain(t, "", "conv-step-handoff", f.transcriptPath); silent != "" {
		t.Fatalf("expected silence after post-handoff step text confirmed, got:\n%s", silent)
	}
}

// TestInjectShownStepPersistedOutputAndCompactSummary verifies that on T2's
// step block (>10 KB held ticket), Claude Code's persisted-output preview rows
// (keeping raw stdout beside a 2 KB or start-and-end preview) and compaction
// summary rows (type "user", isCompactSummary: true) never confirm delivery on
// either the prompt or SessionStart prime paths.
func TestInjectShownStepPersistedOutputAndCompactSummary(t *testing.T) {
	appendHookSuccessRow := func(t *testing.T, path, hookEvent, shownContent, rawStdout string) {
		t.Helper()
		row, err := json.Marshal(map[string]any{
			"type": "attachment",
			"attachment": map[string]any{
				"type":      "hook_success",
				"hookEvent": hookEvent,
				"content":   shownContent,
				"stdout":    rawStdout,
			},
		})
		if err != nil {
			t.Fatalf("marshal hook_success row: %v", err)
		}
		appendTranscriptRawLine(t, path, string(row))
	}

	appendCompactSummary := func(t *testing.T, path, summaryText string) {
		t.Helper()
		row, err := json.Marshal(map[string]any{
			"type":             "user",
			"isCompactSummary": true,
			"message": map[string]any{
				"role":    "user",
				"content": summaryText,
			},
		})
		if err != nil {
			t.Fatalf("marshal compact summary row: %v", err)
		}
		appendTranscriptRawLine(t, path, string(row))
	}

	largeDesc := strings.Repeat("Step detail line for oversize preview verification.\n", 500) // ~26 KB

	t.Run("prompt_over_10kb_persisted_output_first_2kb_with_raw_stdout_never_goes_silent", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step 1: oversize held ticket", largeDesc)

		first := f.runNudgeDrain(t, "", "conv-step-2kb", f.transcriptPath)
		if len(first) <= 10*1024 {
			t.Fatalf("step block len = %d, want > 10 KB", len(first))
		}
		if extractTrailingHookTag(first) == "" || !strings.Contains(first, step.Title) {
			t.Fatalf("first prompt missing full step text or tag (len=%d)", len(first))
		}

		preview := "<persisted-output>\nOutput too large (25.0KB). Full output saved to: /tmp/x/hook-stdout.txt\n\nPreview (first 2KB):\n" + first[:2048] + "\n...\n</persisted-output>"
		appendHookSuccessRow(t, f.transcriptPath, "UserPromptSubmit", preview, first)

		second := f.runNudgeDrain(t, "", "conv-step-2kb", f.transcriptPath)
		wantPtr := formatWispStepPointer(&step)
		if second == "" {
			t.Fatalf("over-10KB persisted-output 2KB preview with raw stdout must not confirm step block; got empty output, want pointer %q", wantPtr)
		}
		if second != wantPtr {
			t.Fatalf("second prompt after unconfirmed persisted-output = %q, want pointer %q", second, wantPtr)
		}
		if third := f.runNudgeDrain(t, "", "conv-step-2kb", f.transcriptPath); third != wantPtr {
			t.Fatalf("third prompt while still unconfirmed = %q, want pointer %q", third, wantPtr)
		}

		// Once a full hook_success row carries the entire block in shown content,
		// the next prompt confirms it and emits nothing.
		appendHookSuccessRow(t, f.transcriptPath, "UserPromptSubmit", first, first)
		if silent := f.runNudgeDrain(t, "", "conv-step-2kb", f.transcriptPath); silent != "" {
			t.Fatalf("expected silence after full hook_success shown content confirmed, got:\n%s", silent)
		}
	})

	t.Run("prompt_over_10kb_persisted_output_start_and_end_never_goes_silent", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			includeTailTag bool
		}{
			{name: "tag_outside_preview", includeTailTag: false},
			{name: "tag_in_preview_tail", includeTailTag: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := seedInjectShownCity(t, "new", "claude")
				_, step := f.createActiveStep(t, "Step 1: oversize start-end ticket", largeDesc)

				first := f.runNudgeDrain(t, "", "conv-step-se-"+tc.name, f.transcriptPath)
				if len(first) <= 10*1024 || extractTrailingHookTag(first) == "" {
					t.Fatalf("first prompt missing >10KB step block or tag (len=%d)", len(first))
				}
				tail := "tail excerpt without tag"
				if tc.includeTailTag {
					tail = first[len(first)-512:]
				}
				preview := "<persisted-output>\nOutput too large (25.0KB). Full output saved to: /tmp/x/hook-stdout.txt\n\nPreview (start and end):\n" + first[:2048] + "\n...\n" + tail + "\n</persisted-output>"
				appendHookSuccessRow(t, f.transcriptPath, "UserPromptSubmit", preview, first)

				second := f.runNudgeDrain(t, "", "conv-step-se-"+tc.name, f.transcriptPath)
				wantPtr := formatWispStepPointer(&step)
				if second != wantPtr {
					t.Fatalf("persisted-output start-and-end (%s) must not confirm step block; got %q, want pointer %q", tc.name, second, wantPtr)
				}
			})
		}
	})

	t.Run("prime_over_10kb_persisted_output_first_2kb_with_raw_stdout_resends_full", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step 1: oversize prime ticket", largeDesc)

		primeInj := primeHookContextSuffix(f.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-step-prime-2kb",
		}, io.Discard, true)
		primeTag := extractTrailingHookTag(primeInj.text)
		if len(primeInj.text) <= 10*1024 || primeTag == "" || !strings.Contains(primeInj.text, step.Title) {
			t.Fatalf("prime missing >10KB step block or tag (len=%d)", len(primeInj.text))
		}
		if primeInj.afterDelivery != nil {
			primeInj.afterDelivery()
		}

		preview := "<persisted-output>\nOutput too large (25.0KB). Full output saved to: /tmp/x/hook-stdout.txt\n\nPreview (first 2KB):\n" + primeInj.text[:2048] + "\n...\n</persisted-output>"
		appendHookSuccessRow(t, f.transcriptPath, "SessionStart", preview, primeInj.text)

		firstPrompt := f.runNudgeDrain(t, "", "conv-step-prime-2kb", f.transcriptPath)
		tag2 := extractTrailingHookTag(firstPrompt)
		if firstPrompt == "" || !strings.Contains(firstPrompt, step.Title) || tag2 == "" || tag2 == primeTag {
			t.Fatalf("prime persisted-output preview with raw stdout must not confirm step block; want full resend with fresh tag (primeTag=%q, tag2=%q), got len=%d", primeTag, tag2, len(firstPrompt))
		}
	})

	t.Run("prime_record_no_precompact_bump_compact_summary_quoting_tag_resends_full", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step 1: summary guard ticket", largeDesc)

		primeInj := primeHookContextSuffix(f.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-step-summary-no-bump",
		}, io.Discard, true)
		primeTag := extractTrailingHookTag(primeInj.text)
		if primeTag == "" || !strings.Contains(primeInj.text, step.Title) {
			t.Fatalf("prime missing tagged step block (len=%d)", len(primeInj.text))
		}
		if primeInj.afterDelivery != nil {
			primeInj.afterDelivery()
		}

		// PreCompact bump intentionally NOT made.
		appendTranscriptHookAttachment(t, f.transcriptPath, primeInj.text)
		appendTranscriptCompactBoundary(t, f.transcriptPath)
		appendCompactSummary(t, f.transcriptPath, "Compaction summary quoting "+primeTag)

		after := f.runNudgeDrain(t, "", "conv-step-summary-no-bump", f.transcriptPath)
		tag2 := extractTrailingHookTag(after)
		if after == "" || !strings.Contains(after, step.Title) || tag2 == "" || tag2 == primeTag {
			t.Fatalf("compaction summary quoting prime step tag must not confirm; want full resend with fresh tag (primeTag=%q, tag2=%q), got len=%d", primeTag, tag2, len(after))
		}

		appendHookSuccessRow(t, f.transcriptPath, "UserPromptSubmit", after, after)
		if silent := f.runNudgeDrain(t, "", "conv-step-summary-no-bump", f.transcriptPath); silent != "" {
			t.Fatalf("expected silence after resent step block confirmed, got:\n%s", silent)
		}
	})

	t.Run("prompt_record_compact_summary_quoting_tag_never_confirms", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step 1: prompt summary guard", largeDesc)

		first := f.runNudgeDrain(t, "", "conv-step-prompt-summary", f.transcriptPath)
		tag1 := extractTrailingHookTag(first)
		if tag1 == "" {
			t.Fatalf("first prompt missing tag (len=%d)", len(first))
		}

		appendCompactSummary(t, f.transcriptPath, "Compaction summary quoting "+tag1)

		second := f.runNudgeDrain(t, "", "conv-step-prompt-summary", f.transcriptPath)
		tag2 := extractTrailingHookTag(second)
		if second == "" || !strings.Contains(second, step.Title) || tag2 == "" || tag2 == tag1 {
			t.Fatalf("compaction summary quoting prompt step tag must not confirm; want full resend with fresh tag (tag1=%q, tag2=%q), got len=%d", tag1, tag2, len(second))
		}
	})
}

// shownHookTextForTest is the part of a hook output Claude Code puts before the
// model: all of it up to 10,000 characters, otherwise a preview of the first
// 2,000 that ends at a line end.
func shownHookTextForTest(out string) string {
	if len(out) <= 10_000 {
		return out
	}
	cut := out[:2_000]
	if i := strings.LastIndexByte(cut, '\n'); i > 1_000 {
		cut = cut[:i]
	}
	return cut
}

func (f *injectShownFixture) enqueueNudgeForTest(t *testing.T, id, text string, age time.Duration) {
	t.Helper()
	item := newQueuedNudgeWithOptions("worker", text, "session", time.Now().Add(-age), queuedNudgeOptions{
		ID:                id,
		SessionID:         f.sessionBead.ID,
		SessionName:       "worker-session",
		ContinuationEpoch: "1",
	})
	if err := enqueueQueuedNudgeWithStore(f.city, beads.NudgesStore{Store: f.store}, item); err != nil {
		t.Fatalf("enqueue %s: %v", id, err)
	}
}

// drainShownNudges runs one prompt's drain and holds it to the rule that a
// nudge is acknowledged only when the model was shown it: an acknowledged nudge
// lies whole in the shown text, and any other is pending again and not printed.
// It returns the output and the IDs this drain acknowledged. unshowable names a
// nudge too long for any hook output to show whole.
func (f *injectShownFixture) drainShownNudges(t *testing.T, conv string, nudges map[string]string, done map[string]bool, unshowable string) (string, []string) {
	t.Helper()
	out := f.runNudgeDrain(t, "", conv, f.transcriptPath)
	shown := shownHookTextForTest(out)
	pending, inFlight, dead, acks := snapshotNudgeDrainState(t, f.city, f.store, sortedInjectShownKeys(nudges))
	if len(inFlight) != 0 || len(dead) != 0 {
		t.Fatalf("nudges left in flight %v or dead %v after the drain", inFlight, dead)
	}
	var acked []string
	for _, ack := range acks {
		text := nudges[ack.ID]
		printed := strings.Contains(out, text)
		switch {
		case done[ack.ID]:
			if printed {
				t.Fatalf("nudge %s was handed over a second time", ack.ID)
			}
		case ack.Status == "closed":
			if ack.ID != unshowable && !strings.Contains(shown, text) {
				t.Fatalf("nudge %s acknowledged outside the text the model was shown (output %d bytes, shown %d, nudge ends at byte %d)",
					ack.ID, len(out), len(shown), strings.Index(out, text)+len(text))
			}
			done[ack.ID] = true
			acked = append(acked, ack.ID)
		default:
			if !strings.Contains(","+strings.Join(pending, ",")+",", ","+ack.ID+",") {
				t.Fatalf("nudge %s is neither acknowledged nor pending (pending %v)", ack.ID, pending)
			}
			if printed {
				t.Fatalf("nudge %s was printed and stays pending", ack.ID)
			}
		}
	}
	return out, acked
}

// TestInjectShownStepAcknowledgesOnlyShownNudges: the held step and the queued
// nudges share one hook output, and Claude Code shows only a preview of a long
// one. A nudge, or the auto-handoff mail of a SessionStart, that falls outside
// what is shown must stay queued.
func TestInjectShownStepAcknowledgesOnlyShownNudges(t *testing.T) {
	largeDesc := strings.Repeat("Detailed step instructions, one line of many.\n", 24*1024/46+1)
	long := func(name string) string { return name + "-BEGIN " + strings.Repeat("x", 3*1024) + " " + name + "-END" }
	confirmStep := func(t *testing.T, f *injectShownFixture, conv string) beads.Bead {
		t.Helper()
		_, step := f.createActiveStep(t, "Step 1: short", "Short body.")
		appendTranscriptHookAttachment(t, f.transcriptPath, f.runNudgeDrain(t, "", conv, f.transcriptPath))
		if silent := f.runNudgeDrain(t, "", conv, f.transcriptPath); silent != "" {
			t.Fatalf("expected silence after the step was confirmed, got:\n%q", silent)
		}
		return step
	}
	wantAcked := func(t *testing.T, when string, got []string, want string) {
		t.Helper()
		if strings.Join(got, ",") != want {
			t.Fatalf("%s acknowledged %v, want %s", when, got, want)
		}
	}

	t.Run("edited_step_beside_two_nudges", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		step := confirmStep(t, f, "conv-shown")
		if err := f.store.Update(step.ID, beads.UpdateOpts{Description: &largeDesc}); err != nil {
			t.Fatalf("edit the step: %v", err)
		}
		nudges := map[string]string{"nudge-1": long("FIRST"), "nudge-2": "SECOND look at the build"}
		f.enqueueNudgeForTest(t, "nudge-1", nudges["nudge-1"], 2*time.Minute)
		f.enqueueNudgeForTest(t, "nudge-2", nudges["nudge-2"], time.Minute)

		// The nudges have the first prompt to themselves, beside the pointer. The
		// step's new text comes with the next.
		done := map[string]bool{}
		out, acked := f.drainShownNudges(t, "conv-shown", nudges, done, "")
		wantAcked(t, "first prompt", acked, "nudge-1,nudge-2")
		if !strings.Contains(out, formatWispStepPointer(&step)) {
			t.Fatalf("first prompt does not name the step:\n%.600s", out)
		}
		out, _ = f.drainShownNudges(t, "conv-shown", nudges, done, "")
		if !strings.Contains(out, largeDesc[:200]) || extractTrailingHookTag(out) == "" {
			t.Fatalf("second prompt should carry the step's full text:\n%.600s", out)
		}
	})

	t.Run("nudge_inside_the_preview_goes_with_the_long_step", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		step := confirmStep(t, f, "conv-preview")
		if err := f.store.Update(step.ID, beads.UpdateOpts{Description: &largeDesc}); err != nil {
			t.Fatalf("edit the step: %v", err)
		}
		nudges := map[string]string{"nudge-1": "FIRST look at the build"}
		f.enqueueNudgeForTest(t, "nudge-1", nudges["nudge-1"], time.Minute)
		out, acked := f.drainShownNudges(t, "conv-preview", nudges, map[string]bool{}, "")
		wantAcked(t, "first prompt", acked, "nudge-1")
		if !strings.Contains(out, largeDesc[:200]) || extractTrailingHookTag(out) == "" {
			t.Fatalf("first prompt should carry the step's full text too:\n%.600s", out)
		}
	})

	t.Run("nudges_too_long_together", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		confirmStep(t, f, "conv-many")
		nudges := map[string]string{}
		for i := 1; i <= 5; i++ {
			id := fmt.Sprintf("nudge-%d", i)
			nudges[id] = long(fmt.Sprintf("TEXT%d", i))
			f.enqueueNudgeForTest(t, id, nudges[id], time.Duration(10-i)*time.Minute)
		}
		done := map[string]bool{}
		_, acked := f.drainShownNudges(t, "conv-many", nudges, done, "")
		wantAcked(t, "first prompt", acked, "nudge-1,nudge-2,nudge-3")
		_, acked = f.drainShownNudges(t, "conv-many", nudges, done, "")
		wantAcked(t, "second prompt", acked, "nudge-4,nudge-5")
	})

	t.Run("nudges_too_long_together_while_the_full_text_is_due", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step 1: long", largeDesc)
		nudges, done := map[string]string{}, map[string]bool{}
		for i := 1; i <= 5; i++ {
			id := fmt.Sprintf("nudge-%d", i)
			nudges[id] = long(fmt.Sprintf("TEXT%d", i))
			f.enqueueNudgeForTest(t, id, nudges[id], time.Duration(10-i)*time.Minute)
		}
		for _, want := range []string{"nudge-1,nudge-2,nudge-3", "nudge-4,nudge-5"} {
			out, acked := f.drainShownNudges(t, "conv-many-due", nudges, done, "")
			wantAcked(t, "prompt", acked, want)
			if !strings.Contains(out, formatWispStepPointer(&step)) {
				t.Fatalf("the prompt with %s does not name the step:\n%.600s", want, out)
			}
		}
		out, _ := f.drainShownNudges(t, "conv-many-due", nudges, done, "")
		if !strings.Contains(out, largeDesc[:200]) || extractTrailingHookTag(out) == "" {
			t.Fatalf("the first prompt with room should carry the step's full text:\n%.600s", out)
		}
	})

	t.Run("nudge_too_long_for_any_output_does_not_block_the_queue", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		confirmStep(t, f, "conv-huge")
		nudges := map[string]string{"nudge-1": strings.Repeat("z", 12*1024), "nudge-2": "SECOND look at the build"}
		f.enqueueNudgeForTest(t, "nudge-1", nudges["nudge-1"], 2*time.Minute)
		f.enqueueNudgeForTest(t, "nudge-2", nudges["nudge-2"], time.Minute)
		done := map[string]bool{}
		_, acked := f.drainShownNudges(t, "conv-huge", nudges, done, "nudge-1")
		wantAcked(t, "first prompt", acked, "nudge-1")
		_, acked = f.drainShownNudges(t, "conv-huge", nudges, done, "")
		wantAcked(t, "second prompt", acked, "nudge-2")
	})

	t.Run("pointer_gives_way_to_a_nudge_that_fits_only_alone", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step 1: short", "Short body.")
		f.runNudgeDrain(t, "", "conv-alone", f.transcriptPath)
		if pointer := f.runNudgeDrain(t, "", "conv-alone", f.transcriptPath); pointer != formatWispStepPointer(&step) {
			t.Fatalf("expected the pointer while the step is unconfirmed, got:\n%q", pointer)
		}
		nudges := map[string]string{"nudge-1": strings.Repeat("w", 9_750)}
		f.enqueueNudgeForTest(t, "nudge-1", nudges["nudge-1"], time.Minute)
		_, acked := f.drainShownNudges(t, "conv-alone", nudges, map[string]bool{}, "")
		wantAcked(t, "prompt", acked, "nudge-1")
	})

	// Where gc cannot keep or trust its record, the step's full text is due on
	// every prompt. It must never keep a nudge waiting.
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *injectShownFixture)
	}{
		{name: "recorded_step", setup: func(*testing.T, *injectShownFixture) {}},
		{name: "unreadable_context_lost_count", setup: func(t *testing.T, f *injectShownFixture) {
			if err := os.MkdirAll(injectShownFilePath(f.city, f.sessionBead.ID, injectShownContextLostSuffix), 0o755); err != nil {
				t.Fatalf("block the context-lost count: %v", err)
			}
		}},
		{name: "transcript_that_cannot_be_opened", setup: func(_ *testing.T, f *injectShownFixture) {
			f.transcriptPath = filepath.Join(f.city, "missing.jsonl")
		}},
		{name: "no_transcript_path", setup: func(_ *testing.T, f *injectShownFixture) { f.transcriptPath = "" }},
		{name: "record_folder_not_writable", setup: func(t *testing.T, f *injectShownFixture) {
			dir := filepath.Join(f.city, ".gc", "inject", "shown")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("create the record folder: %v", err)
			}
			if err := os.Chmod(dir, 0o555); err != nil {
				t.Fatalf("lock the record folder: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		}},
	} {
		t.Run("long_step_never_holds_a_nudge/"+tc.name, func(t *testing.T) {
			f := seedInjectShownCity(t, "new", "claude")
			_, step := f.createActiveStep(t, "Step 1: long", largeDesc)
			tc.setup(t, f)
			nudges, done := map[string]string{}, map[string]bool{}
			for prompt := 1; prompt <= 2; prompt++ {
				id := fmt.Sprintf("nudge-%d", prompt)
				nudges[id] = long(fmt.Sprintf("TEXT%d", prompt))
				f.enqueueNudgeForTest(t, id, nudges[id], time.Minute)
				out, acked := f.drainShownNudges(t, "conv-repeat", nudges, done, "")
				wantAcked(t, fmt.Sprintf("prompt %d", prompt), acked, id)
				if !strings.Contains(out, formatWispStepPointer(&step)) {
					t.Fatalf("prompt %d does not name the step:\n%.600s", prompt, out)
				}
			}
			if out, _ := f.drainShownNudges(t, "conv-repeat", nudges, done, ""); !strings.Contains(out, largeDesc[:200]) {
				t.Fatalf("a prompt without nudges should carry the step's full text:\n%.600s", out)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		desc      string
		wantShown bool
	}{
		{name: "session_start_handoff_behind_a_long_step", desc: largeDesc},
		{name: "session_start_handoff_behind_a_short_step", desc: "Short body.", wantShown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedInjectShownCity(t, "new", "claude")
			t.Setenv(managedSessionHookEnv, "1")
			t.Setenv(startupPromptDeliveredEnv, "1")
			f.createActiveStep(t, "Step 1: session start", tc.desc)
			handoff, err := f.store.Create(beads.Bead{
				Title:    "HANDOFF: context cycle",
				Type:     "message",
				Assignee: "worker",
				From:     "worker",
				Labels:   []string{mail.AutoHandoffLabel, mail.ArchiveAfterInjectLabel},
			})
			if err != nil {
				t.Fatalf("create auto handoff: %v", err)
			}
			archived := func() bool {
				t.Helper()
				b, err := f.store.Get(handoff.ID)
				if err != nil {
					t.Fatalf("Get(%s): %v", handoff.ID, err)
				}
				return b.Status == "closed"
			}
			var hook struct {
				Output struct {
					Context string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}
			if err := json.Unmarshal([]byte(runPrimeHookForTest(t, "conv-start")), &hook); err != nil {
				t.Fatalf("SessionStart output is not one JSON document: %v", err)
			}
			line := "- " + handoff.ID + " "
			if !strings.Contains(hook.Output.Context, line) {
				t.Fatalf("SessionStart output has no handoff %s:\n%.600s", handoff.ID, hook.Output.Context)
			}
			shown := strings.Contains(shownHookTextForTest(hook.Output.Context), line)
			if shown != tc.wantShown {
				t.Fatalf("handoff shown = %v, want %v (output %d bytes)", shown, tc.wantShown, len(hook.Output.Context))
			}
			if archived() != shown {
				t.Fatalf("handoff mail archived = %v although shown = %v (output %d bytes)", archived(), shown, len(hook.Output.Context))
			}
			if shown {
				return
			}
			// The mail is still unread, so the first prompt shows and archives it.
			if out := f.runMailCheck(t, "", "conv-start", f.transcriptPath); !strings.Contains(out, line) || !archived() {
				t.Fatalf("first prompt should show and archive the handoff, archived = %v:\n%s", archived(), out)
			}
		})
	}
}

// wispRefusingStore refuses, as bd does, to list a type it does not register.
type wispRefusingStore struct{ beads.Store }

func (s wispRefusingStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if query.Type == "wisp" {
		return nil, errors.New(`bd list: exit status 1: Error: invalid issue type "wisp"`)
	}
	return s.Store.List(query)
}

// TestSessionStartArchivesOnlyAShownHandoff: a start with hook_text absent marks
// an automatic handoff read and closes it when the model was shown it, and
// otherwise leaves it unread and open for a later prompt. A long ticket makes
// room for the mail behind it. Ordinary mail stays unread and open. The handoff's
// line stands whole and once where it belongs, and no line has its ID elsewhere.
func TestSessionStartArchivesOnlyAShownHandoff(t *testing.T) {
	longTask := strings.Repeat("One line of a long plain ticket.\n", 500)[:14_000]
	longPrompt := strings.Repeat("One line of the startup prompt.\n", 500)
	// 6,000 characters, 11,000 bytes: the provider counts characters.
	twoByteText := strings.Repeat("Строка\n", 6_000/7)
	// Each line is 19 UTF-16 units in 10 code points: the provider counts units.
	// A start with all of the text comes to about 9,500 or 10,700 of them.
	emojiLine := strings.Repeat("🧭", 9) + "\n"
	emoji9000 := strings.Repeat(emojiLine, 9_000/19)
	emoji10200 := strings.Repeat(emojiLine, 10_200/19)
	for _, tc := range []struct {
		name      string
		provider  string
		task      string
		prompt    string // startup prompt in the hook's own output; empty when delivered before
		bodyless  bool   // the handoff is a subject alone, as the PreCompact hook sends it
		unlimited bool   // gc knows no display limit for the provider
		wantShown bool
		wantWhole bool // the ticket's text is in the output, not only its pointer
	}{
		{name: "behind_a_long_task", provider: "claude", task: longTask, wantShown: true},
		{name: "bodyless_behind_a_long_task", provider: "claude", task: longTask, bodyless: true, wantShown: true},
		{name: "behind_a_short_task", provider: "claude", task: "Short body.", wantShown: true, wantWhole: true},
		{name: "behind_a_prompt_and_a_long_task", provider: "claude", task: longTask, prompt: longPrompt[:5_000], wantShown: true},
		{name: "behind_a_long_prompt", provider: "claude", task: longTask, prompt: longPrompt[:12_000], wantWhole: true},
		{name: "bodyless_behind_a_long_prompt", provider: "claude", task: longTask, prompt: longPrompt[:12_000], bodyless: true, wantWhole: true},
		{name: "behind_a_task_of_two_byte_letters", provider: "claude", task: twoByteText, wantShown: true, wantWhole: true},
		{name: "behind_a_prompt_of_two_byte_letters", provider: "claude", task: "Short body.", prompt: twoByteText, wantShown: true, wantWhole: true},
		{name: "behind_a_task_of_emoji_under_the_limit", provider: "claude", task: emoji9000, wantShown: true, wantWhole: true},
		{name: "behind_a_task_of_emoji_over_the_limit", provider: "claude", task: emoji10200, wantShown: true},
		{name: "behind_a_prompt_of_emoji_over_the_limit", provider: "claude", task: "Short body.", prompt: emoji10200, wantWhole: true},
		{name: "behind_a_long_task_of_another_provider", provider: "codex", task: longTask, unlimited: true, wantShown: true, wantWhole: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedInjectShownCity(t, "", tc.provider)
			t.Setenv(managedSessionHookEnv, "1")
			if tc.prompt == "" {
				t.Setenv(startupPromptDeliveredEnv, "1")
			} else {
				writeCatalogFile(t, f.city, "agents/worker/prompt.md", tc.prompt)
			}
			refuseWispTypeForTest(t)

			task := mustCreateInProgressStore(t, f.store, beads.Bead{Title: "The held ticket", Description: tc.task, Type: "task", Assignee: "worker"})
			body, shownAs := "Go on with step 2, the tests.", "from worker [HANDOFF: context cycle]: Go on with step 2, the tests."
			if tc.bodyless {
				body, shownAs = "", bodylessHandoffShownAs
			}
			handoff := f.createAutoHandoff(t, body)
			ordinary := f.sendMail(t, "alice", "lunch", "at noon")
			state := func(id string) string {
				t.Helper()
				b, err := f.store.Get(id)
				if err != nil {
					t.Fatalf("Get(%s): %v", id, err)
				}
				if beadmail.IsRead(b) {
					return "read and " + b.Status
				}
				return "unread and " + b.Status
			}
			hasHandoff := func(where, text string) bool {
				t.Helper()
				return hasMailLineForTest(t, where, text, handoff.ID, shownAs)
			}
			ordinaryLine := "- " + ordinary.ID + " "

			preview := previewSessionStartForTest(t)
			if got := state(handoff.ID); got != "unread and open" {
				t.Errorf("the handoff is %s after a preview", got)
			}
			out := sessionStartContextForTest(t)
			// The line before the hook context carries the time.
			_, wantContext, _ := strings.Cut(out, "<system-reminder>")
			if _, got, _ := strings.Cut(preview, "<system-reminder>"); got != wantContext {
				t.Errorf("the preview differs from the start's output:\n%.300s\nstart:\n%.300s", got, wantContext)
			}
			if !hasHandoff("the start's output", out) || !strings.Contains(out, ordinaryLine) {
				t.Fatalf("SessionStart output lacks the handoff %s %q or the ordinary mail:\n%.600s", handoff.ID, shownAs, out)
			}
			if whole := strings.Contains(out, strings.TrimSpace(tc.task)); whole != tc.wantWhole {
				t.Errorf("the ticket's whole text is in the output = %v, want %v", whole, tc.wantWhole)
			}
			visible := out
			if !tc.unlimited {
				visible = shownHookCharactersForTest(out)
			}
			if tc.wantShown && !strings.Contains(visible, task.ID) {
				t.Errorf("the model is not told which ticket it holds:\n%.600s", visible)
			}
			shown := hasHandoff("what the model sees of the start", visible)
			if shown != tc.wantShown {
				t.Errorf("handoff shown = %v, want %v (output %d bytes)", shown, tc.wantShown, len(out))
			}
			if got := strings.Contains(visible, ordinaryLine); got != tc.wantShown {
				t.Errorf("ordinary mail shown = %v, want %v (output %d bytes)", got, tc.wantShown, len(out))
			}
			want := "unread and open"
			if shown {
				want = "read and closed"
			}
			if got := state(handoff.ID); got != want {
				t.Errorf("the handoff is %s, want %s as shown = %v (output %d bytes)", got, want, shown, len(out))
			}

			prompt := f.runMailCheck(t, "", "conv-start", f.transcriptPath)
			if got := hasHandoff("the first prompt", prompt); got == shown {
				t.Errorf("the first prompt has the handoff = %v although the start showed it = %v:\n%s", got, shown, prompt)
			}
			if got := state(handoff.ID); got != "read and closed" {
				t.Errorf("the handoff is %s after the first prompt", got)
			}
			if got := state(ordinary.ID); got != "unread and open" {
				t.Errorf("the ordinary mail is %s", got)
			}
		})
	}
}

// TestSessionStartWithAnUnreadableConfig: the provider's name alone then says
// that the display limit holds.
func TestSessionStartWithAnUnreadableConfig(t *testing.T) {
	f := seedInjectShownCity(t, "", "claude")
	t.Setenv(managedSessionHookEnv, "1")
	t.Setenv(startupPromptDeliveredEnv, "1")
	task := mustCreateInProgressStore(t, f.store, beads.Bead{Title: "The held ticket", Description: strings.Repeat("One line.\n", 1_500), Type: "task", Assignee: "worker"})
	handoff := f.createAutoHandoff(t, "")
	writeCatalogFile(t, f.city, "city.toml", "[workspace\n")
	out := sessionStartContextForTest(t)
	visible := shownHookCharactersForTest(out)
	if !strings.Contains(visible, formatWispStepPointer(&task)) || !hasMailLineForTest(t, "what the model sees of the start", visible, handoff.ID, bodylessHandoffShownAs) {
		t.Errorf("want the ticket's pointer and the handoff in view (output %d bytes):\n%.600s", len(out), out)
	}
	if b, err := f.store.Get(handoff.ID); err != nil || b.Status != "closed" {
		t.Errorf("the shown handoff is %q (%v), want it closed", b.Status, err)
	}
}

// TestSessionStartWithHookTextNewCountsBytes: a ticket under the limit in
// characters but over it in bytes is not cut, and the mail behind it is not taken
// to be in view.
func TestSessionStartWithHookTextNewCountsBytes(t *testing.T) {
	f := seedInjectShownCity(t, "new", "claude")
	t.Setenv(managedSessionHookEnv, "1")
	t.Setenv(startupPromptDeliveredEnv, "1")
	text := strings.TrimSpace(strings.Repeat("Строка\n", 6_000/7))
	mustCreateInProgressStore(t, f.store, beads.Bead{Title: "The held ticket", Description: text, Type: "task", Assignee: "worker"})
	handoff := f.createAutoHandoff(t, "")
	if out := sessionStartContextForTest(t); !strings.Contains(out, text) || !hasMailLineForTest(t, "the start's output", out, handoff.ID, bodylessHandoffShownAs) {
		t.Errorf("want the ticket's whole text and the handoff (output %d bytes):\n%.600s", len(out), out)
	}
	if b, err := f.store.Get(handoff.ID); err != nil || b.Status != "open" {
		t.Errorf("the handoff is %q (%v), want it left open for a prompt", b.Status, err)
	}
}

// TestSessionStartCutsALongTaskOnlyForMail: with hook_text absent a long ticket
// gives up its text for ordinary mail too, and keeps it when there is no mail.
func TestSessionStartCutsALongTaskOnlyForMail(t *testing.T) {
	for _, withMail := range []bool{true, false} {
		t.Run(fmt.Sprintf("mail_%v", withMail), func(t *testing.T) {
			f := seedInjectShownCity(t, "", "claude")
			t.Setenv(managedSessionHookEnv, "1")
			t.Setenv(startupPromptDeliveredEnv, "1")
			refuseWispTypeForTest(t)
			longTask := strings.Repeat("One line of a long plain ticket.\n", 500)
			task := mustCreateInProgressStore(t, f.store, beads.Bead{Title: "The held ticket", Description: longTask, Type: "task", Assignee: "worker"})
			want := formatWispStepReminder(&task)
			if withMail {
				ordinary := f.sendMail(t, "alice", "lunch", "at noon")
				want = formatWispStepPointer(&task) + formatInjectOutput([]mail.Message{ordinary})
			}
			want = strings.TrimRight(want, "\n") // as the hook's JSON has it
			if out := sessionStartContextForTest(t); !strings.HasSuffix(out, want) || len(out) > len(want)+200 {
				t.Errorf("SessionStart output of %d bytes, want a beacon and these %d:\n%.600s", len(out), len(want), out)
			}
		})
	}
}

// bodylessHandoffShownAs follows the ID in the line that shows a handoff of
// createAutoHandoff without a body.
const bodylessHandoffShownAs = "from worker: HANDOFF: context cycle"

// createAutoHandoff leaves the worker the mail that gc handoff --auto writes. The
// PreCompact hook gives that command a subject alone, so its mail has no body.
func (f *injectShownFixture) createAutoHandoff(t *testing.T, body string) beads.Bead {
	t.Helper()
	handoff, err := f.store.Create(beads.Bead{
		Title:       "HANDOFF: context cycle",
		Description: body,
		Type:        "message",
		Assignee:    "worker",
		From:        "worker",
		Labels:      []string{mail.AutoHandoffLabel, mail.ArchiveAfterInjectLabel},
	})
	if err != nil {
		t.Fatalf("create auto handoff: %v", err)
	}
	return handoff
}

// hasMailLineForTest reports whether text has the line that shows the mail id as
// shownAs. It fails the test when that line is there twice, and when any other
// line has the ID as that one does, for a mail is shown whole and once or not at
// all.
func hasMailLineForTest(t *testing.T, where, text, id, shownAs string) bool {
	t.Helper()
	start := "- " + id
	line := start + " " + shownAs
	var got []string
	for l := range strings.SplitSeq(text, "\n") {
		if strings.Contains(l, start) {
			got = append(got, l)
		}
	}
	if len(got) > 0 && !slices.Equal(got, []string{line}) {
		t.Errorf("%s has these lines of mail %s, want %q once or no part of it:\n%s", where, id, line, strings.Join(got, "\n"))
	}
	return slices.Contains(got, line)
}

// shownHookCharactersForTest is shownHookTextForTest counted in characters as
// Claude Code counts them, UTF-16 units.
func shownHookCharactersForTest(out string) string {
	units := utf16.Encode([]rune(out))
	if len(units) <= 10_000 {
		return out
	}
	cut := units[:2_000]
	for i := len(cut) - 1; i > 1_000; i-- {
		if cut[i] == '\n' {
			return string(utf16.Decode(cut[:i]))
		}
	}
	return string(utf16.Decode(cut))
}

// refuseWispTypeForTest gives gc stores that refuse to list the type wisp.
func refuseWispTypeForTest(t *testing.T) {
	t.Helper()
	open := openScopeStore
	t.Cleanup(func() { openScopeStore = open })
	openScopeStore = func(ctx context.Context, opts beads.StoreOpenOptions) (beads.StoreOpenResult, error) {
		result, err := open(ctx, opts)
		if err == nil {
			result.Store = wispRefusingStore{result.Store}
		}
		return result, err
	}
}

// sessionStartContextForTest runs the managed startup hook and returns the
// context it hands to the model.
func sessionStartContextForTest(t *testing.T) string {
	t.Helper()
	return hookContextForTest(t, runPrimeHookForTest(t, "conv-start"))
}

// previewSessionStartForTest is sessionStartContextForTest for a caller that
// only looks, as gc prime --json does.
func previewSessionStartForTest(t *testing.T) (preview string) {
	t.Helper()
	t.Run("preview", func(t *testing.T) {
		t.Setenv("GC_HOOK_EVENT_NAME", "SessionStart")
		withPrimeHookStdin(t)
		var stdout, stderr bytes.Buffer
		if code, _ := doPrimeWithHookFormatOpts(nil, &stdout, &stderr, true, hookOutputFormatCodex, false, false); code != 0 {
			t.Fatalf("doPrimeWithHookFormatOpts = %d, want 0; stderr=%s", code, stderr.String())
		}
		preview = hookContextForTest(t, stdout.String())
	})
	return preview
}

func hookContextForTest(t *testing.T, stdout string) string {
	t.Helper()
	var hook struct {
		Output struct {
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(stdout), &hook); err != nil {
		t.Fatalf("SessionStart output is not one JSON document: %v", err)
	}
	return hook.Output.Context
}

// TestInjectShownStepAliasHandoffDropsStepRecord: a hook environment without
// GC_SESSION_ID names its session by alias. gc handoff --auto and the prompt
// must then count the lost context in the same file.
func TestInjectShownStepAliasHandoffDropsStepRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(f *injectShownFixture) []string
	}{
		{name: "own_session", args: func(*injectShownFixture) []string { return nil }},
		{name: "named_by_alias", args: func(*injectShownFixture) []string { return []string{"worker"} }},
		{name: "named_by_id", args: func(f *injectShownFixture) []string { return []string{f.sessionBead.ID} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedInjectShownCity(t, "new", "claude")
			t.Setenv("GC_SESSION_ID", "")
			_, step := f.createActiveStep(t, "Step 1: alias", "Alias handoff body.")
			drain := func() string {
				t.Helper()
				var out bytes.Buffer
				runNudgeDrainArgsTo(t, tc.args(f), "", "conv-alias", f.transcriptPath, &out)
				return out.String()
			}

			first := drain()
			tag := extractTrailingHookTag(first)
			if tag == "" || !strings.Contains(first, step.Description) {
				t.Fatalf("first prompt missing full step text or tag:\n%s", first)
			}
			appendTranscriptHookAttachment(t, f.transcriptPath, first)
			if silent := drain(); silent != "" {
				t.Fatalf("expected silence after the step was confirmed, got:\n%q", silent)
			}

			var handoffOut, handoffErr bytes.Buffer
			if code := cmdHandoffWithForce([]string{"context cycle"}, "", true, "", false, &handoffOut, &handoffErr); code != 0 {
				t.Fatalf("cmdHandoffWithForce --auto = %d, want 0; stderr=%s", code, handoffErr.String())
			}

			after := drain()
			if fresh := extractTrailingHookTag(after); fresh == "" || fresh == tag || !strings.Contains(after, step.Description) {
				t.Fatalf("prompt after an alias-addressed handoff must send the full step text again, got:\n%q", after)
			}
		})
	}
}

// appendTranscriptTreeRow appends a row with its place in the conversation
// tree, as Claude Code writes it.
func appendTranscriptTreeRow(t *testing.T, path, uuid, parent, rowType, content string) {
	t.Helper()
	fields := map[string]any{"type": rowType, "uuid": uuid, "parentUuid": nil, "content": content}
	if parent != "" {
		fields["parentUuid"] = parent
	}
	row, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal tree row: %v", err)
	}
	appendTranscriptRawLine(t, path, string(row))
}

// TestInjectShownStepBranchChangeResendsStep: a step confirmed on one branch of
// the conversation is unknown on a branch that starts above the confirmed row.
func TestInjectShownStepBranchChangeResendsStep(t *testing.T) {
	wantFull := func(t *testing.T, out string, step beads.Bead, when string) {
		t.Helper()
		if !strings.Contains(out, step.Description) || extractTrailingHookTag(out) == "" {
			t.Fatalf("%s must send the full step text again, got:\n%q", when, out)
		}
	}
	wantSilent := func(t *testing.T, out, when string) {
		t.Helper()
		if out != "" {
			t.Fatalf("%s should be silent, got:\n%q", when, out)
		}
	}

	t.Run("sibling_of_the_confirmed_row", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step 1: branch", "Branch body.")
		drain := func() string { return f.runNudgeDrain(t, "", "conv-branch", f.transcriptPath) }
		appendTranscriptTreeRow(t, f.transcriptPath, "row-a", "", "user", "start")
		appendTranscriptTreeRow(t, f.transcriptPath, "row-tag", "row-a", "attachment", drain())
		wantSilent(t, drain(), "prompt after the confirmation")

		appendTranscriptTreeRow(t, f.transcriptPath, "row-b", "row-a", "user", "another way")
		resent := drain()
		wantFull(t, resent, step, "prompt on the new branch")
		appendTranscriptTreeRow(t, f.transcriptPath, "row-tag-b", "row-b", "attachment", resent)
		wantSilent(t, drain(), "prompt after the confirmation on the new branch")
	})

	t.Run("confirmed_at_session_start", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step 1: branch", "Branch body.")
		drain := func() string { return f.runNudgeDrain(t, "", "conv-branch-start", f.transcriptPath) }
		prime := primeHookContextSuffix(f.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-branch-start",
		}, io.Discard, true)
		prime.afterDelivery()
		appendTranscriptTreeRow(t, f.transcriptPath, "row-a", "", "user", "start")
		appendTranscriptTreeRow(t, f.transcriptPath, "row-tag", "row-a", "attachment", prime.text)
		wantSilent(t, drain(), "first prompt after a confirmed session start")

		appendTranscriptTreeRow(t, f.transcriptPath, "row-b", "row-a", "user", "another way")
		wantFull(t, drain(), step, "prompt on the new branch")
	})

	t.Run("tagged_row_already_left_behind", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_, step := f.createActiveStep(t, "Step 1: branch", "Branch body.")
		drain := func() string { return f.runNudgeDrain(t, "", "conv-branch-left", f.transcriptPath) }
		appendTranscriptTreeRow(t, f.transcriptPath, "row-a", "", "user", "start")
		appendTranscriptTreeRow(t, f.transcriptPath, "row-tag", "row-a", "attachment", drain())
		appendTranscriptTreeRow(t, f.transcriptPath, "row-b", "row-a", "user", "another way")
		wantFull(t, drain(), step, "first prompt after the branch was left")
	})

	t.Run("rows_below_the_confirmed_row_keep_it", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		f.createActiveStep(t, "Step 1: branch", "Branch body.")
		drain := func() string { return f.runNudgeDrain(t, "", "conv-branch-keep", f.transcriptPath) }
		appendTranscriptTreeRow(t, f.transcriptPath, "row-a", "", "user", "start")
		appendTranscriptTreeRow(t, f.transcriptPath, "row-tag", "row-a", "attachment", drain())
		parent := "row-tag"
		for prompt := 1; prompt <= 3; prompt++ {
			for i := 0; i < 50; i++ {
				uuid := fmt.Sprintf("row-%d-%d", prompt, i)
				appendTranscriptTreeRow(t, f.transcriptPath, uuid, parent, "assistant", "work")
				// A second result hangs from the same row; the turn goes on from the first.
				appendTranscriptTreeRow(t, f.transcriptPath, uuid+"-side", parent, "user", "result")
				parent = uuid
			}
			wantSilent(t, drain(), fmt.Sprintf("prompt %d on the same branch", prompt))
		}
	})
}

// TestInjectShownStepReopenedStepIsNamedAgain: a prompt that finds no active
// step ends what was on record about the last one, so the same step is named
// when it is reopened unchanged.
func TestInjectShownStepReopenedStepIsNamedAgain(t *testing.T) {
	setStatus := func(t *testing.T, store beads.Store, id, status string) {
		t.Helper()
		if err := store.Update(id, beads.UpdateOpts{Status: &status}); err != nil {
			t.Fatalf("set %s to %s: %v", id, status, err)
		}
	}

	for _, tc := range []struct {
		name      string
		confirmed bool
	}{
		{name: "confirmed_step", confirmed: true},
		{name: "sent_step_whose_tag_lands_late"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedInjectShownCity(t, "new", "claude")
			_, step := f.createActiveStep(t, "Step 1: reopen", "Reopened body.")
			drain := func() string { return f.runNudgeDrain(t, "", "conv-reopen", f.transcriptPath) }
			first := drain()
			if tc.confirmed {
				appendTranscriptHookAttachment(t, f.transcriptPath, first)
				if silent := drain(); silent != "" {
					t.Fatalf("expected silence after the step was confirmed, got:\n%q", silent)
				}
			}
			setStatus(t, f.store, step.ID, "closed")
			if none := drain(); none != "" {
				t.Fatalf("no step is active, got:\n%q", none)
			}
			if !tc.confirmed {
				appendTranscriptHookAttachment(t, f.transcriptPath, first)
			}
			setStatus(t, f.store, step.ID, "in_progress")
			if again := drain(); !strings.Contains(again, step.Description) || extractTrailingHookTag(again) == "" {
				t.Fatalf("a step reopened unchanged must be sent in full again, got:\n%q", again)
			}
		})
	}

	t.Run("failed_store_read_keeps_the_confirmation", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		rig := t.TempDir()
		t.Setenv("GC_RIG_ROOT", rig)
		if err := errors.Join(ensureScopedFileStoreLayout(f.city), ensurePersistedScopeLocalFileStore(rig)); err != nil {
			t.Fatalf("lay out the rig store: %v", err)
		}
		rigStore, err := openStoreAtForCity(rig, f.city)
		if err != nil {
			t.Fatalf("open rig store: %v", err)
		}
		(&injectShownFixture{store: rigStore}).createActiveStep(t, "Step 1: rig", "Rig step body.")
		drain := func() string { return f.runNudgeDrain(t, "", "conv-rig", f.transcriptPath) }
		first := drain()
		if !strings.Contains(first, "Rig step body.") {
			t.Fatalf("first prompt missing the rig's step:\n%q", first)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, first)
		if silent := drain(); silent != "" {
			t.Fatalf("expected silence after the step was confirmed, got:\n%q", silent)
		}

		// Without its file the rig's store does not open, and the city's store,
		// which holds no step, is read in its place.
		file := filepath.Join(rig, ".gc", "beads.json")
		if err := os.Rename(file, file+".kept"); err != nil {
			t.Fatalf("move the rig store away: %v", err)
		}
		if out := drain(); out != "" {
			t.Fatalf("no step can be read, got:\n%q", out)
		}
		if err := os.Rename(file+".kept", file); err != nil {
			t.Fatalf("restore the rig store: %v", err)
		}
		if again := drain(); again != "" {
			t.Fatalf("a failed read must not end the confirmation, got:\n%q", again)
		}
	})
}

// pickedListFailureStore fails the list calls that fail picks.
type pickedListFailureStore struct {
	beads.Store
	fail func(beads.ListQuery) bool
}

func (s pickedListFailureStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if s.fail(query) {
		return nil, errors.New("store unreachable")
	}
	return s.Store.List(query)
}

// TestInjectShownStepLookupTellsAFailedReadFromNoStep: the step lookup goes on
// after a failed read and may end with no step. That answer must not count as
// "no step is active".
func TestInjectShownStepLookupTellsAFailedReadFromNoStep(t *testing.T) {
	never := func(beads.ListQuery) bool { return false }
	for _, tc := range []struct {
		name  string
		fill  func(t *testing.T, store beads.Store)
		fail  func(beads.ListQuery) bool
		known bool
	}{
		{name: "empty_store", fail: never, known: true},
		{
			name: "molecule_without_open_step", fail: never, known: true,
			fill: func(t *testing.T, store beads.Store) {
				mustCreateInProgressStore(t, store, beads.Bead{Title: "mol", Type: "molecule", Assignee: "worker"})
			},
		},
		{
			name: "molecule_id_of_a_missing_bead", fail: never, known: true,
			fill: func(t *testing.T, store beads.Store) {
				source := mustCreateInProgressStore(t, store, beads.Bead{Title: "source", Type: "task", Assignee: "worker"})
				if err := store.SetMetadata(source.ID, "molecule_id", "gone-1"); err != nil {
					t.Fatalf("SetMetadata: %v", err)
				}
			},
		},
		{name: "molecule_list_fails", fail: func(q beads.ListQuery) bool { return q.Status == "in_progress" && q.ParentID == "" }},
		{name: "routed_list_fails", fail: func(q beads.ListQuery) bool { return q.Status == "open" }},
		{
			name: "step_list_fails", fail: func(q beads.ListQuery) bool { return q.Type == "step" },
			fill: func(t *testing.T, store beads.Store) {
				mustCreateInProgressStore(t, store, beads.Bead{Title: "mol", Type: "molecule", Assignee: "worker"})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := beads.NewMemStore()
			if tc.fill != nil {
				tc.fill(t, mem)
			}
			store := pickedListFailureStore{Store: mem, fail: tc.fail}
			step, known := lookupActiveWispStep(store, store, []string{"worker"})
			if step != nil || known != tc.known {
				t.Fatalf("lookupActiveWispStep = (%v, %v), want (nil, %v)", step, known, tc.known)
			}
		})
	}
}

// TestInjectShownStepRecordIsOwnerOnly: the step record has the mode of every
// other file under .gc/inject/shown.
func TestInjectShownStepRecordIsOwnerOnly(t *testing.T) {
	city := t.TempDir()
	path := shownStepRecordPathForTest(city, "owner-session")
	save := func(when string) {
		t.Helper()
		saveInjectShownStepRecord(city, "owner-session", &injectShownStepRecord{ConversationKey: "epoch=1;hook=owner"})
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s: step record mode = %04o, want 0600", when, got)
		}
	}
	save("after create")
	save("after replace")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	save("after replacing a 0644 file")
}
