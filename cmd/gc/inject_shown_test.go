package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/session"
)

var hookTagPattern = regexp.MustCompile(`^\[gc-hook-tag:[0-9a-f]{32}\]$`)

type injectShownFixture struct {
	city           string
	store          beads.Store
	mp             *beadmail.Provider
	sessionBead    beads.Bead
	target         resolvedMailTarget
	transcriptPath string
}

func seedInjectShownCity(t *testing.T, hookText, provider string) *injectShownFixture {
	t.Helper()
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)
	city := t.TempDir()

	if err := os.MkdirAll(filepath.Join(city, ".gc"), 0o755); err != nil {
		t.Fatalf("MkdirAll(.gc): %v", err)
	}
	if err := os.WriteFile(filepath.Join(city, "pack.toml"), []byte("[pack]\nname = \"test-city\"\nschema = 2\n\n[[named_session]]\ntemplate = \"worker\"\n"), 0o644); err != nil {
		t.Fatalf("write pack.toml: %v", err)
	}
	var tomlBuf strings.Builder
	tomlBuf.WriteString("[workspace]\n\n[beads]\nprovider = \"file\"\n")
	if hookText != "" {
		fmt.Fprintf(&tomlBuf, "\n[agent_defaults]\nhook_text = %q\n", hookText)
	}
	if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte(tomlBuf.String()), 0o644); err != nil {
		t.Fatalf("write city.toml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(city, ".gc", "site.toml"), []byte("workspace_name = \"test-city\"\n"), 0o644); err != nil {
		t.Fatalf("write .gc/site.toml: %v", err)
	}
	agentTOML := "start_command = \"echo\"\n"
	if provider != "" {
		agentTOML = fmt.Sprintf("provider = %q\nstart_command = \"echo\"\n", provider)
	}
	writeCatalogFile(t, city, "agents/worker/agent.toml", agentTOML)

	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_CITY", city)
	t.Setenv("GC_ALIAS", "worker")
	t.Setenv("GC_SESSION_NAME", "worker-session")
	t.Setenv("GC_INJECT_CLOCK", "0")
	t.Setenv("GC_INJECT_CONTEXT", "0")
	if provider != "" {
		t.Setenv("GC_PROVIDER", provider)
	}

	store, err := openCityStoreAt(city)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	sessBead, err := store.Create(beads.Bead{
		Title:  "Session: worker",
		Type:   session.BeadType,
		Status: "open",
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name":       "worker-session",
			"agent_name":         "worker",
			"alias":              "worker",
			"template":           "worker",
			"provider":           provider,
			"state":              string(session.StateActive),
			"continuation_epoch": "1",
		},
	})
	if err != nil {
		t.Fatalf("create session bead: %v", err)
	}
	t.Setenv("GC_SESSION_ID", sessBead.ID)

	transcriptPath := filepath.Join(city, "transcript.jsonl")
	if err := os.WriteFile(transcriptPath, nil, 0o644); err != nil {
		t.Fatalf("create transcript: %v", err)
	}

	return &injectShownFixture{
		city:           city,
		store:          store,
		mp:             beadmail.New(store),
		sessionBead:    sessBead,
		target:         resolvedMailTarget{display: "worker", recipients: []string{"worker"}},
		transcriptPath: transcriptPath,
	}
}

func (f *injectShownFixture) sendMail(t *testing.T, from, subject, body string) mail.Message {
	t.Helper()
	msg, err := f.mp.Send(from, "worker", subject, body)
	if err != nil {
		t.Fatalf("mp.Send(%q): %v", subject, err)
	}
	return msg
}

func (f *injectShownFixture) runMailCheck(t *testing.T, hookFormat, hookSessionID, transcriptPath string) string {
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

	var stdout, stderr bytes.Buffer
	code := doMailCheckTargetWithFormat(f.mp, f.target, true, hookFormat, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("doMailCheckTargetWithFormat = %d, want 0; stderr=%s", code, stderr.String())
	}
	return stdout.String()
}

func appendTranscriptHookAttachment(t *testing.T, path, content string) {
	t.Helper()
	row, err := json.Marshal(struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	}{
		Type:    "attachment",
		Content: content,
	})
	if err != nil {
		t.Fatalf("marshal attachment row: %v", err)
	}
	appendTranscriptRawLine(t, path, string(row))
}

func appendTranscriptUsageRow(t *testing.T, path string, inputTokens int) {
	t.Helper()
	row, err := json.Marshal(struct {
		Type    string `json:"type"`
		Message struct {
			Model string `json:"model"`
			Usage struct {
				InputTokens int `json:"input_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}{
		Type: "assistant",
		Message: struct {
			Model string `json:"model"`
			Usage struct {
				InputTokens int `json:"input_tokens"`
			} `json:"usage"`
		}{
			Model: "claude-sonnet-4-6",
			Usage: struct {
				InputTokens int `json:"input_tokens"`
			}{InputTokens: inputTokens},
		},
	})
	if err != nil {
		t.Fatalf("marshal usage row: %v", err)
	}
	appendTranscriptRawLine(t, path, string(row))
}

func appendTranscriptCompactBoundary(t *testing.T, path string) {
	t.Helper()
	appendTranscriptRawLine(t, path, `{"type":"system","subtype":"compact_boundary"}`)
}

func appendTranscriptRawLine(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open transcript %s: %v", path, err)
	}
	defer f.Close() //nolint:errcheck
	if _, err := io.WriteString(f, line+"\n"); err != nil {
		t.Fatalf("append transcript: %v", err)
	}
}

func extractTrailingHookTag(out string) string {
	trimmed := strings.TrimRight(out, "\n")
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if hookTagPattern.MatchString(last) {
		return last
	}
	return ""
}

func shownMailRecordPathForTest(cityPath, sessionKey string) string {
	sum := sha256.Sum256([]byte(sessionKey))
	return filepath.Join(cityPath, ".gc", "inject", "shown", hex.EncodeToString(sum[:12])+".mail.json")
}

// TestInjectShownMailChoicesTable covers every preview-selection rule in the
// specification table against the real mail check hook entry point.
func TestInjectShownMailChoicesTable(t *testing.T) {
	t.Run("first_block", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")
		m2 := f.sendMail(t, "bob", "s2", "body 2")
		m3 := f.sendMail(t, "carol", "s3", "body 3")
		m4 := f.sendMail(t, "dave", "s4", "body 4")

		out := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		if !strings.Contains(out, "You have 4 unread message(s).") {
			t.Fatalf("first block missing unread count:\n%s", out)
		}
		for _, id := range []string{m1.ID, m2.ID, m3.ID} {
			if !strings.Contains(out, "- "+id+" ") {
				t.Fatalf("first block missing preview %s:\n%s", id, out)
			}
		}
		if strings.Contains(out, "- "+m4.ID+" ") {
			t.Fatalf("first block should not preview 4th mail %s:\n%s", m4.ID, out)
		}
		tag := extractTrailingHookTag(out)
		if tag == "" {
			t.Fatalf("first block must end with a random hook tag, got:\n%s", out)
		}
		// Record must store only the tag's hash, never the raw tag.
		raw, err := os.ReadFile(shownMailRecordPathForTest(f.city, f.sessionBead.ID))
		if err != nil {
			t.Fatalf("expected mail shown record file: %v", err)
		}
		if strings.Contains(string(raw), tag) {
			t.Fatalf("record file must not contain raw tag %q:\n%s", tag, string(raw))
		}
	})

	t.Run("left_out_only_after_tag_found", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		f.sendMail(t, "alice", "s1", "body 1")
		f.sendMail(t, "bob", "s2", "body 2")

		first := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		if extractTrailingHookTag(first) == "" {
			t.Fatalf("first block missing trailing tag:\n%s", first)
		}
		// Tag reaches transcript -> next prompt prints only the unread count.
		appendTranscriptHookAttachment(t, f.transcriptPath, first)
		second := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		if !isInjectShownCountLine(second) {
			t.Fatalf("expected only the unread-count line after tag confirmed, got:\n%s", second)
		}
	})

	t.Run("sent_again_while_not_found", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		first := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		tag1 := extractTrailingHookTag(first)
		if tag1 == "" {
			t.Fatalf("first block missing trailing tag:\n%s", first)
		}
		// Transcript never received first block -> second prompt repeats with a fresh tag.
		second := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		tag2 := extractTrailingHookTag(second)
		if !strings.Contains(second, "- "+m1.ID+" ") || tag2 == "" {
			t.Fatalf("expected repeated block with tag when unconfirmed, got:\n%s", second)
		}
		if tag1 == tag2 {
			t.Fatalf("each sent block must use a fresh random tag, both were %q", tag1)
		}
		// Once second tag lands in transcript, third prompt prints only the unread count.
		appendTranscriptHookAttachment(t, f.transcriptPath, second)
		if third := f.runMailCheck(t, "", "conv-1", f.transcriptPath); !isInjectShownCountLine(third) {
			t.Fatalf("expected only the unread-count line after second tag confirmed, got:\n%s", third)
		}
	})

	t.Run("new_mail_shown_once", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")
		m2 := f.sendMail(t, "bob", "s2", "body 2")
		m3 := f.sendMail(t, "carol", "s3", "body 3")

		first := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		appendTranscriptHookAttachment(t, f.transcriptPath, first)
		if got := f.runMailCheck(t, "", "conv-1", f.transcriptPath); !isInjectShownCountLine(got) {
			t.Fatalf("expected only the unread-count line before new mail, got:\n%s", got)
		}

		n1 := f.sendMail(t, "dave", "new-1", "brand new mail")
		third := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		if !strings.Contains(third, "You have 4 unread message(s).") {
			t.Fatalf("missing updated unread count:\n%s", third)
		}
		if !strings.Contains(third, "- "+n1.ID+" ") {
			t.Fatalf("new mail %s was not previewed:\n%s", n1.ID, third)
		}
		for _, oldID := range []string{m1.ID, m2.ID, m3.ID} {
			if strings.Contains(third, "- "+oldID+" ") {
				t.Fatalf("already-shown mail %s repeated alongside new mail:\n%s", oldID, third)
			}
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, third)
		if fourth := f.runMailCheck(t, "", "conv-1", f.transcriptPath); !isInjectShownCountLine(fourth) {
			t.Fatalf("new mail should be shown once, got:\n%s", fourth)
		}
	})

	t.Run("four_new_mails_shown_as_three_then_one", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "old 1")
		m2 := f.sendMail(t, "bob", "s2", "old 2")
		m3 := f.sendMail(t, "carol", "s3", "old 3")

		first := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		appendTranscriptHookAttachment(t, f.transcriptPath, first)
		if got := f.runMailCheck(t, "", "conv-1", f.transcriptPath); !isInjectShownCountLine(got) {
			t.Fatalf("expected only the unread-count line after confirming backlog, got:\n%s", got)
		}

		n1 := f.sendMail(t, "d1", "n1", "arrival 1")
		n2 := f.sendMail(t, "d2", "n2", "arrival 2")
		n3 := f.sendMail(t, "d3", "n3", "arrival 3")
		n4 := f.sendMail(t, "d4", "n4", "arrival 4")

		batch1 := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		for _, want := range []string{n1.ID, n2.ID, n3.ID} {
			if !strings.Contains(batch1, "- "+want+" ") {
				t.Fatalf("batch 1 missing %s:\n%s", want, batch1)
			}
		}
		for _, forbid := range []string{m1.ID, m2.ID, m3.ID, n4.ID} {
			if strings.Contains(batch1, "- "+forbid+" ") {
				t.Fatalf("batch 1 should not contain %s:\n%s", forbid, batch1)
			}
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, batch1)

		batch2 := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		if !strings.Contains(batch2, "- "+n4.ID+" ") {
			t.Fatalf("batch 2 missing 4th new mail %s:\n%s", n4.ID, batch2)
		}
		for _, forbid := range []string{m1.ID, m2.ID, m3.ID, n1.ID, n2.ID, n3.ID} {
			if strings.Contains(batch2, "- "+forbid+" ") {
				t.Fatalf("batch 2 should not repeat %s:\n%s", forbid, batch2)
			}
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, batch2)

		if after := f.runMailCheck(t, "", "conv-1", f.transcriptPath); !isInjectShownCountLine(after) {
			t.Fatalf("expected only the unread-count line after 4th mail confirmed, got:\n%s", after)
		}
	})

	t.Run("read_mail_dropped_from_record", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		first := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		appendTranscriptHookAttachment(t, f.transcriptPath, first)
		if got := f.runMailCheck(t, "", "conv-1", f.transcriptPath); !isInjectShownCountLine(got) {
			t.Fatalf("expected only the unread-count line after confirmation, got:\n%s", got)
		}

		// Mark m1 read -> inbox empty -> prompt runs and drops m1 from the record.
		if err := f.mp.MarkRead(m1.ID); err != nil {
			t.Fatalf("MarkRead: %v", err)
		}
		if got := f.runMailCheck(t, "", "conv-1", f.transcriptPath); got != "" {
			t.Fatalf("expected silence with empty inbox, got:\n%s", got)
		}

		// Mark m1 unread again -> must be previewed again.
		if err := f.mp.MarkUnread(m1.ID); err != nil {
			t.Fatalf("MarkUnread: %v", err)
		}
		again := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		if !strings.Contains(again, "- "+m1.ID+" ") {
			t.Fatalf("re-marked-unread mail %s must be previewed again, got:\n%s", m1.ID, again)
		}
	})

	t.Run("counted_only_mail_never_treated_as_shown", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "a1", "s1", "body 1")
		m2 := f.sendMail(t, "a2", "s2", "body 2")
		m3 := f.sendMail(t, "a3", "s3", "body 3")
		m4 := f.sendMail(t, "a4", "s4", "body 4")
		_ = f.sendMail(t, "a5", "s5", "body 5")

		first := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		appendTranscriptHookAttachment(t, f.transcriptPath, first)
		// Prompt 2 confirms M1..M3; M4 and M5 were only counted, so nothing new yet.
		if got := f.runMailCheck(t, "", "conv-1", f.transcriptPath); !isInjectShownCountLine(got) {
			t.Fatalf("expected only the unread-count line while top 3 stay unread, got:\n%s", got)
		}

		// Reading M1 promotes M4 into today's top 3 -> M4 must be previewed immediately.
		if err := f.mp.MarkRead(m1.ID); err != nil {
			t.Fatalf("MarkRead(%s): %v", m1.ID, err)
		}
		afterRead := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		if !strings.Contains(afterRead, "- "+m4.ID+" ") {
			t.Fatalf("counted-only mail %s must be previewed once promoted into top 3, got:\n%s", m4.ID, afterRead)
		}
		for _, already := range []string{m2.ID, m3.ID} {
			if strings.Contains(afterRead, "- "+already+" ") {
				t.Fatalf("already-shown %s should not repeat alongside promoted %s:\n%s", already, m4.ID, afterRead)
			}
		}
	})
}

// TestInjectShownContextLossResendsWholeBlock verifies every context-loss
// condition drops the record and sends the whole 3-preview block again.
func TestInjectShownContextLossResendsWholeBlock(t *testing.T) {
	setupConfirmed := func(t *testing.T) (*injectShownFixture, []mail.Message) {
		t.Helper()
		f := seedInjectShownCity(t, "new", "claude")
		msgs := []mail.Message{
			f.sendMail(t, "a1", "s1", "body 1"),
			f.sendMail(t, "a2", "s2", "body 2"),
			f.sendMail(t, "a3", "s3", "body 3"),
			f.sendMail(t, "a4", "s4", "body 4"),
		}
		appendTranscriptUsageRow(t, f.transcriptPath, 100_000)
		first := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		if extractTrailingHookTag(first) == "" {
			t.Fatalf("first block missing tag:\n%s", first)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, first)
		if silent := f.runMailCheck(t, "", "conv-1", f.transcriptPath); !isInjectShownCountLine(silent) {
			t.Fatalf("expected only the unread-count line after confirmation before context loss, got:\n%s", silent)
		}
		return f, msgs
	}

	assertWholeBlock := func(t *testing.T, out string, msgs []mail.Message) {
		t.Helper()
		if !strings.Contains(out, fmt.Sprintf("You have %d unread message(s).", len(msgs))) {
			t.Fatalf("missing full count after context loss:\n%s", out)
		}
		for _, m := range msgs[:3] {
			if !strings.Contains(out, "- "+m.ID+" ") {
				t.Fatalf("missing preview %s after context loss:\n%s", m.ID, out)
			}
		}
		if extractTrailingHookTag(out) == "" {
			t.Fatalf("resent block missing fresh tag:\n%s", out)
		}
	}

	t.Run("new_conversation_key_hook_session_id", func(t *testing.T) {
		f, msgs := setupConfirmed(t)
		out := f.runMailCheck(t, "", "conv-2", f.transcriptPath)
		assertWholeBlock(t, out, msgs)
	})

	t.Run("new_conversation_key_continuation_epoch", func(t *testing.T) {
		f, msgs := setupConfirmed(t)
		if err := f.store.SetMetadata(f.sessionBead.ID, "continuation_epoch", "2"); err != nil {
			t.Fatalf("SetMetadata continuation_epoch: %v", err)
		}
		out := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		assertWholeBlock(t, out, msgs)
	})

	t.Run("compact_boundary_row", func(t *testing.T) {
		f, msgs := setupConfirmed(t)
		appendTranscriptCompactBoundary(t, f.transcriptPath)
		out := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		assertWholeBlock(t, out, msgs)
	})

	t.Run("context_lost_count_raised_by_handoff_auto", func(t *testing.T) {
		f, msgs := setupConfirmed(t)
		var outBuf, errBuf bytes.Buffer
		if code := cmdHandoffWithForce([]string{"context cycle"}, "", true, "", false, &outBuf, &errBuf); code != 0 {
			t.Fatalf("cmdHandoffWithForce(--auto) = %d; stderr=%s", code, errBuf.String())
		}
		// Auto-handoff also sent a priority:1 handoff mail; verify the whole block
		// (now including the new handoff + oldest ordinary mails) is sent.
		out := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		if !strings.Contains(out, "You have 5 unread message(s).") {
			t.Fatalf("expected full unread block after handoff --auto, got:\n%s", out)
		}
		if !strings.Contains(out, "- "+msgs[0].ID+" ") || !strings.Contains(out, "- "+msgs[1].ID+" ") {
			t.Fatalf("expected previously shown mails to be resent after context-lost bump:\n%s", out)
		}
	})

	t.Run("context_size_halved", func(t *testing.T) {
		f, msgs := setupConfirmed(t)
		appendTranscriptUsageRow(t, f.transcriptPath, 50_000)
		out := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		assertWholeBlock(t, out, msgs)
	})

	t.Run("broken_record_file", func(t *testing.T) {
		f, msgs := setupConfirmed(t)
		recPath := shownMailRecordPathForTest(f.city, f.sessionBead.ID)
		if err := os.WriteFile(recPath, []byte("{corrupt json"), 0o644); err != nil {
			t.Fatalf("corrupt record: %v", err)
		}
		out := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		assertWholeBlock(t, out, msgs)
	})

	t.Run("shorter_transcript", func(t *testing.T) {
		f, msgs := setupConfirmed(t)
		if err := os.Truncate(f.transcriptPath, 0); err != nil {
			t.Fatalf("Truncate: %v", err)
		}
		out := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		assertWholeBlock(t, out, msgs)
	})

	t.Run("missing_transcript", func(t *testing.T) {
		f, msgs := setupConfirmed(t)
		if err := os.Remove(f.transcriptPath); err != nil {
			t.Fatalf("Remove transcript: %v", err)
		}
		out := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		assertWholeBlock(t, out, msgs)
	})

	t.Run("over_budget_transcript", func(t *testing.T) {
		f, msgs := setupConfirmed(t)
		// Append > 4 MiB of valid JSONL noise so the scan exceeds the 4 MiB budget.
		bigLine := fmt.Sprintf(`{"type":"user","content":%q}`, strings.Repeat("x", 64*1024))
		fh, err := os.OpenFile(f.transcriptPath, os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			t.Fatalf("open transcript: %v", err)
		}
		for i := 0; i < 70; i++ {
			if _, err := io.WriteString(fh, bigLine+"\n"); err != nil {
				_ = fh.Close()
				t.Fatalf("write big line: %v", err)
			}
		}
		_ = fh.Close()

		out := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
		assertWholeBlock(t, out, msgs)
	})
}

// inheritedHookOutputEnd is the end text that gc hook run gave this process.
// TestMain clears it with every other GC_ variable, so it is read before.
var inheritedHookOutputEnd = os.Getenv(hookOutputEndEnv)

// TestInjectShownTimeoutChildHelper is invoked as a child subprocess by the
// TestInjectShownTimeoutChildKilled tests via cmdHookRun. It runs the real mail
// check inject path (printing the block and saving the pending record), writes a
// readiness marker, and blocks until killed by cmdHookRun's timeout. A real mail
// check prints the end text after its block. This child does so only when
// INJECT_SHOWN_TEST_KEEP_OUTPUT_END is set.
func TestInjectShownTimeoutChildHelper(t *testing.T) {
	marker := os.Getenv("INJECT_SHOWN_TEST_TIMEOUT_MARKER")
	if marker == "" {
		return
	}
	disableManagedDoltRecoveryForTest(t)
	city := os.Getenv("INJECT_SHOWN_TEST_CITY")
	sessID := os.Getenv("INJECT_SHOWN_TEST_SESSION_ID")
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_CITY", city)
	t.Setenv("GC_ALIAS", "worker")
	t.Setenv("GC_SESSION_NAME", "worker-session")
	t.Setenv("GC_SESSION_ID", sessID)
	t.Setenv("GC_PROVIDER", "claude")
	if os.Getenv("INJECT_SHOWN_TEST_KEEP_OUTPUT_END") != "" {
		t.Setenv(hookOutputEndEnv, inheritedHookOutputEnd)
	}

	store, err := openCityStoreAt(city)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	mp := beadmail.New(store)
	target := resolvedMailTarget{display: "worker", recipients: []string{"worker"}}
	var buf bytes.Buffer
	code := doMailCheckTargetWithFormat(mp, target, true, "", &buf, io.Discard)
	if code != 0 {
		t.Fatalf("doMailCheckTargetWithFormat = %d", code)
	}
	_, _ = io.WriteString(os.Stdout, buf.String())
	_ = fsys.WriteFileAtomic(fsys.OSFS{}, marker, []byte("printed"), 0o644)
	select {}
}

type markerTimeoutContext struct {
	context.Context
	deadline time.Time
	done     chan struct{}
	stopCh   chan struct{}
	once     sync.Once
	mu       sync.Mutex
	err      error
}

func newMarkerTimeoutContext(parent context.Context, marker string, safetyTimeout time.Duration) (context.Context, context.CancelFunc) {
	c := &markerTimeoutContext{
		Context:  parent,
		deadline: time.Now().Add(safetyTimeout),
		done:     make(chan struct{}),
		stopCh:   make(chan struct{}),
	}
	finish := func(err error) {
		c.once.Do(func() {
			c.mu.Lock()
			c.err = err
			c.mu.Unlock()
			close(c.done)
		})
	}
	go func() {
		timer := time.NewTimer(safetyTimeout)
		defer timer.Stop()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			if _, err := os.Stat(marker); err == nil {
				finish(context.DeadlineExceeded)
				return
			}
			select {
			case <-c.stopCh:
				finish(context.Canceled)
				return
			case <-parent.Done():
				finish(parent.Err())
				return
			case <-timer.C:
				finish(context.DeadlineExceeded)
				return
			case <-ticker.C:
			}
		}
	}()
	cancel := func() {
		c.once.Do(func() {
			c.mu.Lock()
			c.err = context.Canceled
			c.mu.Unlock()
			close(c.stopCh)
			close(c.done)
		})
	}
	return c, cancel
}

func (c *markerTimeoutContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *markerTimeoutContext) Done() <-chan struct{}       { return c.done }
func (c *markerTimeoutContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// runKilledMailCheck runs the helper child under gc hook run, which kills it
// once it has printed its block, and returns what gc hook run printed.
func runKilledMailCheck(t *testing.T, f *injectShownFixture) string {
	t.Helper()
	marker := filepath.Join(f.city, "child-printed.marker")
	t.Setenv("INJECT_SHOWN_TEST_TIMEOUT_MARKER", marker)
	t.Setenv("INJECT_SHOWN_TEST_CITY", f.city)
	t.Setenv("INJECT_SHOWN_TEST_SESSION_ID", f.sessionBead.ID)

	prevExe := hookRunExecutable
	hookRunExecutable = os.Executable
	t.Cleanup(func() { hookRunExecutable = prevExe })

	prevCtx := hookRunContext
	hookRunContext = func(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
		return newMarkerTimeoutContext(parent, marker, timeout)
	}
	t.Cleanup(func() { hookRunContext = prevCtx })

	stdinPayload, err := json.Marshal(struct {
		SessionID      string `json:"session_id"`
		TranscriptPath string `json:"transcript_path"`
	}{
		SessionID:      "conv-timeout",
		TranscriptPath: f.transcriptPath,
	})
	if err != nil {
		t.Fatalf("marshal stdin: %v", err)
	}

	var hookOut, hookErr bytes.Buffer
	code := cmdHookRun(
		[]string{"-test.run=^TestInjectShownTimeoutChildHelper$"},
		hookRunOptions{Timeout: 30 * time.Second, TimeoutExitCode: 0},
		bytes.NewReader(stdinPayload),
		&hookOut,
		&hookErr,
	)
	if code != 0 {
		t.Fatalf("cmdHookRun = %d, want fail-open 0; stderr=%s", code, hookErr.String())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("child did not finish printing before timeout kill: %v; stderr=%s", err, hookErr.String())
	}
	t.Setenv("INJECT_SHOWN_TEST_TIMEOUT_MARKER", "")
	return hookOut.String()
}

// TestInjectShownTimeoutChildKilledBeforeTheEndResendsBlock proves that when gc
// hook run kills a child whose output it cannot know to be complete, the
// discarded block is never confirmed and the next run sends it again.
func TestInjectShownTimeoutChildKilledBeforeTheEndResendsBlock(t *testing.T) {
	f := seedInjectShownCity(t, "new", "claude")
	m1 := f.sendMail(t, "alice", "s1", "important message")

	out := runKilledMailCheck(t, f)
	if want := hookTimeoutLine("-test.run=^TestInjectShownTimeoutChildHelper$", "30s"); out != want {
		t.Fatalf("cmdHookRun stdout on timeout = %q, want only %q", out, want)
	}

	// Next run: transcript has no tag from the killed child, so the block is sent again.
	next := f.runMailCheck(t, "", "conv-timeout", f.transcriptPath)
	if !strings.Contains(next, "- "+m1.ID+" ") {
		t.Fatalf("next run after timeout did not resend mail %s:\n%s", m1.ID, next)
	}
	if extractTrailingHookTag(next) == "" {
		t.Fatalf("resent block after timeout missing tag:\n%s", next)
	}
	// Once that resent output reaches the transcript, the prompt after prints only the unread count.
	appendTranscriptHookAttachment(t, f.transcriptPath, next)
	if after := f.runMailCheck(t, "", "conv-timeout", f.transcriptPath); !isInjectShownCountLine(after) {
		t.Fatalf("expected only the unread-count line once resent block confirmed, got:\n%s", after)
	}
}

// TestInjectShownTimeoutChildKilledAfterTheEndShowsBlockOnce is the case of the
// real mail check, which prints the end text after its block: gc hook run shows
// the block of the killed child, and the next run does not repeat it.
func TestInjectShownTimeoutChildKilledAfterTheEndShowsBlockOnce(t *testing.T) {
	f := seedInjectShownCity(t, "new", "claude")
	m1 := f.sendMail(t, "alice", "s1", "important message")

	t.Setenv("INJECT_SHOWN_TEST_KEEP_OUTPUT_END", "1")
	out := runKilledMailCheck(t, f)
	if !strings.Contains(out, "- "+m1.ID+" ") || extractTrailingHookTag(out) == "" || strings.Contains(out, "ran out of time") {
		t.Fatalf("cmdHookRun stdout = %q, want the whole block of mail %s and no time-out line", out, m1.ID)
	}

	appendTranscriptHookAttachment(t, f.transcriptPath, out)
	if next := f.runMailCheck(t, "", "conv-timeout", f.transcriptPath); !isInjectShownCountLine(next) {
		t.Fatalf("expected only the unread-count line after the shown block, got:\n%s", next)
	}
}

// TestInjectShownRandomSequenceInvariants exercises random sequences of mail
// arrivals, reads, prompts, lost outputs, compactions, handoffs, resumes, and
// queued nudges across both hooks.
func TestInjectShownRandomSequenceInvariants(t *testing.T) {
	f := seedInjectShownCity(t, "new", "claude")
	rng := rand.New(rand.NewPCG(20261209, 1))

	hookSessionID := "conv-seq-1"
	epoch := 1
	contextTokens := 40_000
	appendTranscriptUsageRow(t, f.transcriptPath, contextTokens)

	// Track ground truth since the last loss of context.
	// coveredInTranscript tracks mail IDs that were either previewed OR included
	// in the unread count of a block that actually reached the transcript since
	// the last context loss.
	coveredSinceLoss := map[string]bool{}
	activeUnread := []string{}
	enqueuedNudges := map[string]int{} // nudge marker -> times written
	nudgeCounter := 0
	mailCounter := 0
	suppressedCount := 0

	// Seed initial unread mails.
	for i := 0; i < 4; i++ {
		mailCounter++
		m := f.sendMail(t, "sender", fmt.Sprintf("init-%d", mailCounter), fmt.Sprintf("body %d", mailCounter))
		activeUnread = append(activeUnread, m.ID)
	}

	for step := 0; step < 60; step++ {
		action := rng.IntN(100)
		switch {
		case action < 25:
			// New mail arrives.
			mailCounter++
			m := f.sendMail(t, "sender", fmt.Sprintf("mail-%d", mailCounter), fmt.Sprintf("body %d", mailCounter))
			activeUnread = append(activeUnread, m.ID)
		case action < 40 && len(activeUnread) > 0:
			// Existing mail is read.
			idx := rng.IntN(len(activeUnread))
			id := activeUnread[idx]
			if err := f.mp.MarkRead(id); err != nil {
				t.Fatalf("step %d MarkRead(%s): %v", step, id, err)
			}
			activeUnread = append(activeUnread[:idx], activeUnread[idx+1:]...)
			delete(coveredSinceLoss, id)
		case action < 50:
			// Enqueue a queued nudge for hook 1.
			nudgeCounter++
			marker := fmt.Sprintf("NUDGE-TOKEN-%03d", nudgeCounter)
			enqueuedNudges[marker] = 0
			item := newQueuedNudgeWithOptions("worker", marker, "session", time.Now().Add(-time.Minute), queuedNudgeOptions{
				SessionID:         f.sessionBead.ID,
				SessionName:       "worker-session",
				ContinuationEpoch: fmt.Sprintf("%d", epoch),
			})
			if err := enqueueQueuedNudgeWithStore(f.city, beads.NudgesStore{Store: f.store}, item); err != nil {
				t.Fatalf("step %d enqueueQueuedNudgeWithStore: %v", step, err)
			}
		case action < 58:
			// Compaction via compact_boundary row.
			appendTranscriptCompactBoundary(t, f.transcriptPath)
			contextTokens = 20_000
			appendTranscriptUsageRow(t, f.transcriptPath, contextTokens)
			clear(coveredSinceLoss)
		case action < 64:
			// Handoff (bump continuation_epoch + new provider session id).
			epoch++
			if err := f.store.SetMetadata(f.sessionBead.ID, "continuation_epoch", fmt.Sprintf("%d", epoch)); err != nil {
				t.Fatalf("step %d bump epoch: %v", step, err)
			}
			hookSessionID = fmt.Sprintf("conv-seq-%d", epoch)
			f.transcriptPath = filepath.Join(f.city, fmt.Sprintf("transcript-%d.jsonl", epoch))
			if err := os.WriteFile(f.transcriptPath, nil, 0o644); err != nil {
				t.Fatalf("step %d create transcript: %v", step, err)
			}
			contextTokens = 30_000
			appendTranscriptUsageRow(t, f.transcriptPath, contextTokens)
			clear(coveredSinceLoss)
		case action < 70:
			// Resume into same conversation (same epoch, same session id, transcript intact).
			contextTokens += 1_000
			appendTranscriptUsageRow(t, f.transcriptPath, contextTokens)
		default:
			// Prompt runs BOTH hooks!
			// Hook 1: nudge drain --inject.
			var nudgeOut, nudgeErr bytes.Buffer
			if code := cmdNudgeDrainWithFormat([]string{f.sessionBead.ID}, true, "", &nudgeOut, &nudgeErr); code != 0 {
				t.Fatalf("step %d cmdNudgeDrainWithFormat = %d; stderr=%s", step, code, nudgeErr.String())
			}
			nudgeText := nudgeOut.String()
			for marker := range enqueuedNudges {
				if strings.Contains(nudgeText, marker) {
					enqueuedNudges[marker]++
				}
			}

			// Hook 2: mail check --inject.
			mailOut := f.runMailCheck(t, "", hookSessionID, f.transcriptPath)
			outputLost := rng.IntN(4) == 0 // 25% simulated lost hook output
			if mailOut == "" || isInjectShownCountLine(mailOut) {
				suppressedCount++
			} else if !outputLost {
				appendTranscriptHookAttachment(t, f.transcriptPath, mailOut)
				// Every currently unread mail was either previewed or included in this block's unread count.
				for _, id := range activeUnread {
					coveredSinceLoss[id] = true
				}
			}

			// Invariant 1: if this prompt's output was kept, EVERY unread mail at this
			// prompt must now have been shown or counted in a block that reached the
			// transcript since the last loss of context.
			if !outputLost {
				for _, id := range activeUnread {
					if !coveredSinceLoss[id] {
						t.Fatalf("step %d: unread mail %s was neither shown nor counted in transcript since last loss (mailOut=%q)", step, id, mailOut)
					}
				}
			}
		}
	}

	// Final kept drain + mail check so any trailing enqueued nudges are drained.
	var finalNudgeOut, finalNudgeErr bytes.Buffer
	if code := cmdNudgeDrainWithFormat([]string{f.sessionBead.ID}, true, "", &finalNudgeOut, &finalNudgeErr); code != 0 {
		t.Fatalf("final cmdNudgeDrainWithFormat = %d; stderr=%s", code, finalNudgeErr.String())
	}
	for marker := range enqueuedNudges {
		if strings.Contains(finalNudgeOut.String(), marker) {
			enqueuedNudges[marker]++
		}
	}
	for marker, count := range enqueuedNudges {
		if count != 1 {
			t.Fatalf("queued nudge %s was written %d time(s), want exactly 1", marker, count)
		}
	}
	if suppressedCount == 0 {
		t.Fatalf("expected hook_text=\"new\" to suppress at least one repeated mail block during sequence, suppressedCount=0")
	}
}

// TestInjectShownKeyAbsentByteEqualBothHooks verifies that with hook_text
// absent, both prompt hooks (nudge drain and mail check) and prime print the
// exact same bytes as the present build over the same stores.
func TestInjectShownKeyAbsentByteEqualBothHooks(t *testing.T) {
	f := seedInjectShownCity(t, "", "claude")
	m1 := f.sendMail(t, "alice", "subj-1", "first body")
	m2 := f.sendMail(t, "bob", "subj-2", "second body")
	m3 := f.sendMail(t, "carol", "subj-3", "third body")
	m4 := f.sendMail(t, "dave", "subj-4", "fourth body")

	expectedMail := formatInjectOutput([]mail.Message{m1, m2, m3, m4})

	// Mail check hook: prompt 1 and prompt 2 (even after transcript gets prompt 1)
	// must match formatInjectOutput byte for byte with no tag.
	gotMail1 := f.runMailCheck(t, "", "conv-off", f.transcriptPath)
	if gotMail1 != expectedMail {
		t.Fatalf("mail check prompt 1 differs from baseline:\ngot:\n%q\nwant:\n%q", gotMail1, expectedMail)
	}
	appendTranscriptHookAttachment(t, f.transcriptPath, gotMail1)
	gotMail2 := f.runMailCheck(t, "", "conv-off", f.transcriptPath)
	if gotMail2 != expectedMail {
		t.Fatalf("mail check prompt 2 differs from baseline:\ngot:\n%q\nwant:\n%q", gotMail2, expectedMail)
	}

	// Nudge drain hook: must emit exact formatNudgeInjectOutput bytes.
	nudgeItem := newQueuedNudgeWithOptions("worker", "check build status", "session", time.Now().Add(-time.Minute), queuedNudgeOptions{
		SessionID:         f.sessionBead.ID,
		SessionName:       "worker-session",
		ContinuationEpoch: "1",
	})
	if err := enqueueQueuedNudgeWithStore(f.city, beads.NudgesStore{Store: f.store}, nudgeItem); err != nil {
		t.Fatalf("enqueueQueuedNudgeWithStore: %v", err)
	}
	var nudgeOut, nudgeErr bytes.Buffer
	if code := cmdNudgeDrainWithFormat([]string{f.sessionBead.ID}, true, "", &nudgeOut, &nudgeErr); code != 0 {
		t.Fatalf("cmdNudgeDrainWithFormat = %d; stderr=%s", code, nudgeErr.String())
	}
	expectedNudge := formatNudgeInjectOutput([]queuedNudge{nudgeItem})
	if nudgeOut.String() != expectedNudge {
		t.Fatalf("nudge drain differs from baseline:\ngot:\n%q\nwant:\n%q", nudgeOut.String(), expectedNudge)
	}

	// Prime SessionStart unread-mail block must also match formatInjectOutput byte for byte.
	primeInj := primeHookContextSuffix(f.city, true, primeHookContext{
		HookEventName:     "SessionStart",
		ProviderSessionID: "conv-off",
	}, io.Discard, true)
	if primeInj.text != expectedMail {
		t.Fatalf("prime SessionStart unread-mail differs from baseline:\ngot:\n%q\nwant:\n%q", primeInj.text, expectedMail)
	}
}

// TestInjectShownGatingPrimeAndAutoHandoffArchive checks Claude-only gating,
// GC_HOOK_TEXT=always override, SessionStart prime confirmation, and Rule 8
// auto-handoff archive precision.
func TestInjectShownGatingPrimeAndAutoHandoffArchive(t *testing.T) {
	t.Run("non_claude_provider_keeps_always_behavior", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "codex")
		m1 := f.sendMail(t, "alice", "s1", "body 1")
		want := formatInjectOutput([]mail.Message{m1})

		out1 := f.runMailCheck(t, "", "conv-codex", f.transcriptPath)
		if out1 != want {
			t.Fatalf("non-Claude provider output changed:\ngot:\n%q\nwant:\n%q", out1, want)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, out1)
		out2 := f.runMailCheck(t, "", "conv-codex", f.transcriptPath)
		if out2 != want {
			t.Fatalf("non-Claude provider should repeat identically:\ngot:\n%q\nwant:\n%q", out2, want)
		}
	})

	t.Run("non_empty_hook_format_keeps_always_behavior", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		out1 := f.runMailCheck(t, "codex", "conv-fmt", f.transcriptPath)
		if !strings.Contains(out1, m1.ID) || strings.Contains(out1, injectShownTagPrefix) {
			t.Fatalf("non-empty hook format should emit untagged default JSON payload, got:\n%s", out1)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, out1)
		out2 := f.runMailCheck(t, "codex", "conv-fmt", f.transcriptPath)
		if out2 != out1 {
			t.Fatalf("non-empty hook format should repeat identically:\ngot:\n%q\nwant:\n%q", out2, out1)
		}
	})

	t.Run("env_override_always_forces_off", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		t.Setenv("GC_HOOK_TEXT", "always")
		m1 := f.sendMail(t, "alice", "s1", "body 1")
		want := formatInjectOutput([]mail.Message{m1})

		out1 := f.runMailCheck(t, "", "conv-env", f.transcriptPath)
		if out1 != want {
			t.Fatalf("GC_HOOK_TEXT=always output changed:\ngot:\n%q\nwant:\n%q", out1, want)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, out1)
		out2 := f.runMailCheck(t, "", "conv-env", f.transcriptPath)
		if out2 != want {
			t.Fatalf("GC_HOOK_TEXT=always should repeat identically:\ngot:\n%q\nwant:\n%q", out2, want)
		}
	})

	t.Run("env_override_new_turns_on_for_one_session", func(t *testing.T) {
		f := seedInjectShownCity(t, "", "claude")
		t.Setenv("GC_HOOK_TEXT", "new")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		out1 := f.runMailCheck(t, "", "conv-env-new", f.transcriptPath)
		if !strings.Contains(out1, "- "+m1.ID+" ") || extractTrailingHookTag(out1) == "" {
			t.Fatalf("GC_HOOK_TEXT=new with no city key should send the tagged block, got:\n%s", out1)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, out1)
		if out2 := f.runMailCheck(t, "", "conv-env-new", f.transcriptPath); out2 != injectShownCountLineForTest(1) {
			t.Fatalf("GC_HOOK_TEXT=new should leave only the count line once confirmed, got:\n%q", out2)
		}
	})

	t.Run("prime_session_start_confirmed_skips_first_prompt_repeat", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		primeInj := primeHookContextSuffix(f.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-prime",
		}, io.Discard, true)
		if !strings.Contains(primeInj.text, "- "+m1.ID+" ") {
			t.Fatalf("prime missing mail %s:\n%s", m1.ID, primeInj.text)
		}
		if extractTrailingHookTag(primeInj.text) == "" {
			t.Fatalf("prime SessionStart unread mail block missing trailing tag:\n%s", primeInj.text)
		}
		if primeInj.afterDelivery != nil {
			primeInj.afterDelivery()
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, primeInj.text)

		firstPrompt := f.runMailCheck(t, "", "conv-prime", f.transcriptPath)
		if !isInjectShownCountLine(firstPrompt) {
			t.Fatalf("first prompt after confirmed prime block should be only the unread-count line, got:\n%s", firstPrompt)
		}
	})

	t.Run("auto_handoff_archive_matches_exactly_printed_previews", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_ = f.sendMail(t, "a1", "o1", "old 1")
		_ = f.sendMail(t, "a2", "o2", "old 2")
		_ = f.sendMail(t, "a3", "o3", "old 3")

		first := f.runMailCheck(t, "", "conv-arch", f.transcriptPath)
		appendTranscriptHookAttachment(t, f.transcriptPath, first)
		if silent := f.runMailCheck(t, "", "conv-arch", f.transcriptPath); !isInjectShownCountLine(silent) {
			t.Fatalf("expected only the unread-count line after backlog confirmed, got:\n%s", silent)
		}

		// Four auto-handoff mails arrive behind the 3 shown ordinary mails (all priority 0
		// so they arrive via the 3-arrival cap: first 3 printed+archived, 4th stays open!).
		var handoffs []beads.Bead
		for i := 0; i < 4; i++ {
			b, err := f.store.Create(beads.Bead{
				Title:    fmt.Sprintf("handoff-%d", i+1),
				Type:     "message",
				Assignee: "worker",
				From:     "worker",
				Labels:   []string{mail.AutoHandoffLabel, mail.ArchiveAfterInjectLabel},
			})
			if err != nil {
				t.Fatalf("create auto handoff %d: %v", i, err)
			}
			handoffs = append(handoffs, b)
		}

		batch1 := f.runMailCheck(t, "", "conv-arch", f.transcriptPath)
		for i := 0; i < 3; i++ {
			if !strings.Contains(batch1, "- "+handoffs[i].ID+" ") {
				t.Fatalf("batch 1 missing handoff %s:\n%s", handoffs[i].ID, batch1)
			}
			b, err := f.store.Get(handoffs[i].ID)
			if err != nil {
				t.Fatalf("Get(%s): %v", handoffs[i].ID, err)
			}
			if b.Status != "closed" {
				t.Fatalf("printed auto-handoff %s should be archived/closed, status=%q", handoffs[i].ID, b.Status)
			}
		}
		// 4th handoff was NOT printed -> MUST remain open!
		b4, err := f.store.Get(handoffs[3].ID)
		if err != nil {
			t.Fatalf("Get(4th): %v", err)
		}
		if b4.Status != "open" {
			t.Fatalf("unprinted 4th auto-handoff %s must stay open, status=%q", handoffs[3].ID, b4.Status)
		}
	})
}

func TestInjectShownConfirmTTLExpiresAfterTwoHours(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	prevNow := injectShownNow
	injectShownNow = func() time.Time { return now }
	t.Cleanup(func() { injectShownNow = prevNow })

	f := seedInjectShownCity(t, "new", "claude")
	m1 := f.sendMail(t, "alice", "s1", "body 1")

	first := f.runMailCheck(t, "", "conv-ttl", f.transcriptPath)
	appendTranscriptHookAttachment(t, f.transcriptPath, first)
	if silent := f.runMailCheck(t, "", "conv-ttl", f.transcriptPath); !isInjectShownCountLine(silent) {
		t.Fatalf("expected only the unread-count line right after confirm, got:\n%s", silent)
	}

	now = now.Add(2*time.Hour - time.Minute)
	if silent := f.runMailCheck(t, "", "conv-ttl", f.transcriptPath); !isInjectShownCountLine(silent) {
		t.Fatalf("expected only the unread-count line before 2h TTL, got:\n%s", silent)
	}

	now = now.Add(2 * time.Minute)
	resent := f.runMailCheck(t, "", "conv-ttl", f.transcriptPath)
	if !strings.Contains(resent, "- "+m1.ID+" ") || extractTrailingHookTag(resent) == "" {
		t.Fatalf("expected full resend after 2h confirmation TTL expired, got:\n%s", resent)
	}
}

func TestInjectShownTimeBudget200msDropsRecord(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	slowScan := false
	tick := 0
	prevNow := injectShownNow
	injectShownNow = func() time.Time {
		if !slowScan {
			return baseTime
		}
		tick++
		return baseTime.Add(time.Duration(tick) * 120 * time.Millisecond)
	}
	t.Cleanup(func() { injectShownNow = prevNow })

	f := seedInjectShownCity(t, "new", "claude")
	m1 := f.sendMail(t, "alice", "s1", "body 1")

	first := f.runMailCheck(t, "", "conv-slow", f.transcriptPath)
	appendTranscriptHookAttachment(t, f.transcriptPath, first)
	if silent := f.runMailCheck(t, "", "conv-slow", f.transcriptPath); !isInjectShownCountLine(silent) {
		t.Fatalf("expected only the unread-count line after normal confirm, got:\n%s", silent)
	}

	// Next prompt triggers a slow transcript scan (> 200ms) -> drops record and resends.
	appendTranscriptRawLine(t, f.transcriptPath, `{"type":"user","content":"next prompt"}`)
	slowScan = true
	resent := f.runMailCheck(t, "", "conv-slow", f.transcriptPath)
	if !strings.Contains(resent, "- "+m1.ID+" ") || extractTrailingHookTag(resent) == "" {
		t.Fatalf("expected resend when transcript scan exceeds 200ms budget, got:\n%s", resent)
	}
}

func TestInjectShownTagIntegrityAndRowFiltering(t *testing.T) {
	f := seedInjectShownCity(t, "new", "claude")
	m1 := f.sendMail(t, "alice", "s1", "body 1")
	appendTranscriptUsageRow(t, f.transcriptPath, 100_000)

	first := f.runMailCheck(t, "", "conv-tag", f.transcriptPath)
	tag := extractTrailingHookTag(first)
	if tag == "" {
		t.Fatalf("first block missing tag:\n%s", first)
	}

	// Truncated tag must never confirm.
	appendTranscriptHookAttachment(t, f.transcriptPath, tag[:len(tag)-2])
	// Unsent random-looking tag must never confirm.
	appendTranscriptHookAttachment(t, f.transcriptPath, "[gc-hook-tag:0123456789abcdef0123456789abcdef]")
	// Assistant row echoing the exact tag must never confirm.
	assistantRow, _ := json.Marshal(struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	}{Type: "assistant", Content: tag})
	appendTranscriptRawLine(t, f.transcriptPath, string(assistantRow))
	// Sidechain row echoing the exact tag must never confirm.
	sidechainRow, _ := json.Marshal(struct {
		Type        string `json:"type"`
		IsSidechain bool   `json:"isSidechain"`
		Content     string `json:"content"`
	}{Type: "attachment", IsSidechain: true, Content: tag})
	appendTranscriptRawLine(t, f.transcriptPath, string(sidechainRow))

	second := f.runMailCheck(t, "", "conv-tag", f.transcriptPath)
	if !strings.Contains(second, "- "+m1.ID+" ") {
		t.Fatalf("truncated/assistant/sidechain/forged tags must not confirm, got:\n%s", second)
	}

	// Confirm second legitimately, then verify a low-token sidechain usage row does
	// NOT trigger a false context-size-halved drop.
	appendTranscriptHookAttachment(t, f.transcriptPath, second)
	if silent := f.runMailCheck(t, "", "conv-tag", f.transcriptPath); !isInjectShownCountLine(silent) {
		t.Fatalf("expected only the unread-count line after valid confirm, got:\n%s", silent)
	}
	appendTranscriptRawLine(t, f.transcriptPath, `{"type":"assistant","isSidechain":true,"message":{"usage":{"input_tokens":5000}}}`)
	if silent := f.runMailCheck(t, "", "conv-tag", f.transcriptPath); !isInjectShownCountLine(silent) {
		t.Fatalf("sidechain usage drop must not reset main record, got:\n%s", silent)
	}

	// Dropping a record drops its sent blocks: a tag from before compaction that
	// arrives after compaction must NOT confirm anything.
	appendTranscriptCompactBoundary(t, f.transcriptPath)
	third := f.runMailCheck(t, "", "conv-tag", f.transcriptPath)
	if !strings.Contains(third, "- "+m1.ID+" ") {
		t.Fatalf("expected resend after compaction, got:\n%s", third)
	}
	appendTranscriptHookAttachment(t, f.transcriptPath, tag) // stale pre-compaction tag
	fourth := f.runMailCheck(t, "", "conv-tag", f.transcriptPath)
	if !strings.Contains(fourth, "- "+m1.ID+" ") {
		t.Fatalf("pre-compaction tag must not confirm after record drop, got:\n%s", fourth)
	}
}

func TestInjectShownPruneKeepsContextLostFilesForever(t *testing.T) {
	city := t.TempDir()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	prevNow := injectShownNow
	injectShownNow = func() time.Time { return now }
	t.Cleanup(func() { injectShownNow = prevNow })

	staleMail := injectShownFilePath(city, "old-session", injectShownMailSuffix)
	staleStep := injectShownFilePath(city, "old-session", injectShownStepSuffix)
	staleLost := injectShownFilePath(city, "old-session", injectShownContextLostSuffix)
	if err := os.MkdirAll(filepath.Dir(staleMail), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	oldTime := now.Add(-72 * time.Hour)
	for _, p := range []string{staleMail, staleStep, staleLost} {
		if err := os.WriteFile(p, []byte(`{"count":3}`), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", p, err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("Chtimes(%s): %v", p, err)
		}
	}

	// Saving a fresh record triggers opportunistic pruning.
	saveInjectShownMailRecord(city, "active-session", &injectShownMailRecord{
		ConversationKey: "epoch=1;hook=active",
	})

	if _, err := os.Stat(staleMail); !os.IsNotExist(err) {
		t.Fatalf("stale .mail.json should be pruned, err=%v", err)
	}
	if _, err := os.Stat(staleStep); !os.IsNotExist(err) {
		t.Fatalf("stale .step.json should be pruned, err=%v", err)
	}
	if _, err := os.Stat(staleLost); err != nil {
		t.Fatalf(".context-lost.json must never be pruned, err=%v", err)
	}
	count, ok := readInjectContextLostCount(city, "old-session")
	if !ok || count != 3 {
		t.Fatalf("readInjectContextLostCount = (%d, %v), want (3, true)", count, ok)
	}
}

// TestInjectShownRecordsAreOwnerOnly verifies that every file gc writes under
// the city's runtime inject/shown folder, the mail record and the
// context-lost count, has mode 0600 after a create and after a replace,
// including a replace of a file an older build left world-readable.
func TestInjectShownRecordsAreOwnerOnly(t *testing.T) {
	assertMode := func(t *testing.T, path, when string) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("%s: stat %s: %v", when, path, err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s: %s mode = %04o, want 0600", when, filepath.Base(path), got)
		}
	}

	t.Run("mail_record", func(t *testing.T) {
		city := t.TempDir()
		path := injectShownFilePath(city, "owner-session", injectShownMailSuffix)
		saveInjectShownMailRecord(city, "owner-session", &injectShownMailRecord{ConversationKey: "epoch=1;hook=owner"})
		assertMode(t, path, "after create")
		saveInjectShownMailRecord(city, "owner-session", &injectShownMailRecord{ConversationKey: "epoch=1;hook=owner", ReadOffset: 10})
		assertMode(t, path, "after replace")
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		saveInjectShownMailRecord(city, "owner-session", &injectShownMailRecord{ConversationKey: "epoch=1;hook=owner", ReadOffset: 20})
		assertMode(t, path, "after replacing a 0644 file")
	})

	t.Run("context_lost_count", func(t *testing.T) {
		city := t.TempDir()
		path := injectShownFilePath(city, "owner-session", injectShownContextLostSuffix)
		bumpInjectContextLostCount(city, "owner-session")
		assertMode(t, path, "after create")
		bumpInjectContextLostCount(city, "owner-session")
		assertMode(t, path, "after replace")
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		bumpInjectContextLostCount(city, "owner-session")
		assertMode(t, path, "after replacing a 0644 file")
		if count, ok := readInjectContextLostCount(city, "owner-session"); !ok || count != 3 {
			t.Fatalf("readInjectContextLostCount = (%d, %v), want (3, true)", count, ok)
		}
	})
}

func TestInjectShownHandoffAutoRaisesContextLostBeforeStoreOpen(t *testing.T) {
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)
	city := t.TempDir()
	// Make openCityStoreAt fail by putting a directory where the file store lives.
	if err := os.MkdirAll(filepath.Join(city, ".gc", "beads.json"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\n\n[beads]\nprovider = \"file\"\n\n[agent_defaults]\nhook_text = \"new\"\n"), 0o644); err != nil {
		t.Fatalf("write city.toml: %v", err)
	}
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_CITY", city)
	t.Setenv("GC_SESSION_ID", "sess-nostore")
	t.Setenv("GC_ALIAS", "worker")
	t.Setenv("GC_SESSION_NAME", "worker-session")

	var outBuf, errBuf bytes.Buffer
	code := cmdHandoffWithForce([]string{"context cycle"}, "", true, "", false, &outBuf, &errBuf)
	if code == 0 {
		t.Fatalf("expected cmdHandoffWithForce to fail when store cannot open")
	}
	count, ok := readInjectContextLostCount(city, "sess-nostore")
	if !ok || count != 1 {
		t.Fatalf("context-lost count after failed store open = (%d, %v), want (1, true)", count, ok)
	}
}

func TestInjectShownPrimePostCompactConfirmedOnFirstPrompt(t *testing.T) {
	f := seedInjectShownCity(t, "new", "claude")
	m1 := f.sendMail(t, "alice", "s1", "body 1")
	// Prior conversation had a compaction before SessionStart prime ran.
	appendTranscriptUsageRow(t, f.transcriptPath, 150_000)
	appendTranscriptCompactBoundary(t, f.transcriptPath)

	primeInj := primeHookContextSuffix(f.city, true, primeHookContext{
		HookEventName:     "SessionStart",
		ProviderSessionID: "conv-postcompact",
	}, io.Discard, true)
	if !strings.Contains(primeInj.text, "- "+m1.ID+" ") || extractTrailingHookTag(primeInj.text) == "" {
		t.Fatalf("prime missing tagged mail block:\n%s", primeInj.text)
	}
	if primeInj.afterDelivery != nil {
		primeInj.afterDelivery()
	}
	// Prime output lands AFTER the compact_boundary -> Prompt 1 confirms it and prints only the unread count.
	appendTranscriptHookAttachment(t, f.transcriptPath, primeInj.text)
	if got := f.runMailCheck(t, "", "conv-postcompact", f.transcriptPath); !isInjectShownCountLine(got) {
		t.Fatalf("expected only the unread-count line after post-compact prime confirmed, got:\n%s", got)
	}
}

func assertNothingUnderInjectDir(t *testing.T, cityPath string) {
	t.Helper()
	injectRoot := filepath.Join(cityPath, ".gc", "inject")
	if _, err := os.Stat(injectRoot); os.IsNotExist(err) {
		return
	}
	var found []string
	_ = filepath.WalkDir(injectRoot, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, rerr := filepath.Rel(cityPath, path)
		if rerr != nil {
			rel = path
		}
		found = append(found, rel)
		return nil
	})
	t.Fatalf("wrote under .gc/inject while hook_text is off: %v", found)
}

func runPrimeHookForTest(t *testing.T, hookSessionID string) string {
	t.Helper()
	payload, err := json.Marshal(struct {
		HookEventName string `json:"hook_event_name"`
		SessionID     string `json:"session_id"`
	}{
		HookEventName: "SessionStart",
		SessionID:     hookSessionID,
	})
	if err != nil {
		t.Fatalf("marshal prime stdin: %v", err)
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

	var stdout, stderr bytes.Buffer
	code := doPrimeWithHookFormat(nil, &stdout, &stderr, true, "codex", false)
	if code != 0 {
		t.Fatalf("doPrimeWithHookFormat = %d, want 0; stderr=%s", code, stderr.String())
	}
	return stdout.String()
}

// TestInjectShownKeyOffWritesNothingUnderInject verifies that when hook_text is
// absent, set to "always", or forced off via GC_HOOK_TEXT=always, running
// mail check --inject, prime --hook, and handoff --auto writes nothing under
// <city>/.gc/inject.
func TestInjectShownKeyOffWritesNothingUnderInject(t *testing.T) {
	cases := []struct {
		name     string
		hookText string
		envValue string
	}{
		{name: "hook_text_absent", hookText: "", envValue: ""},
		{name: "hook_text_always", hookText: "always", envValue: ""},
		{name: "env_override_always", hookText: "new", envValue: "always"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := seedInjectShownCity(t, tc.hookText, "claude")
			t.Setenv("GC_MANAGED_SESSION_HOOK", "1")
			if tc.envValue != "" {
				t.Setenv("GC_HOOK_TEXT", tc.envValue)
			}
			m1 := f.sendMail(t, "alice", "subj-1", "body 1")
			wantMail := formatInjectOutput([]mail.Message{m1})

			// 1. mail check --inject (twice, with transcript append in between).
			mailOut1 := f.runMailCheck(t, "", "conv-off", f.transcriptPath)
			if mailOut1 != wantMail {
				t.Fatalf("mail check prompt 1 differs from default:\ngot:\n%q\nwant:\n%q", mailOut1, wantMail)
			}
			appendTranscriptHookAttachment(t, f.transcriptPath, mailOut1)
			mailOut2 := f.runMailCheck(t, "", "conv-off", f.transcriptPath)
			if mailOut2 != wantMail {
				t.Fatalf("mail check prompt 2 differs from default:\ngot:\n%q\nwant:\n%q", mailOut2, wantMail)
			}

			// 2. prime --hook (SessionStart).
			primeOut := runPrimeHookForTest(t, "conv-off")
			if !strings.Contains(primeOut, m1.ID) {
				t.Fatalf("prime --hook missing unread mail %s:\n%s", m1.ID, primeOut)
			}

			// 3. handoff --auto (PreCompact).
			var handoffOut, handoffErr bytes.Buffer
			if code := cmdHandoffWithForce([]string{"context cycle"}, "", true, "", false, &handoffOut, &handoffErr); code != 0 {
				t.Fatalf("cmdHandoffWithForce --auto = %d, want 0; stderr=%s", code, handoffErr.String())
			}

			assertNothingUnderInjectDir(t, f.city)
		})
	}
}

// TestInjectShownHandoffAutoKeyOnDropsMailRecord verifies that with
// hook_text="new", gc handoff --auto raises the context-lost counter so a
// previously confirmed mail block (or an unscanned prime record) is dropped and
// the next prompt resends the whole block with a fresh tag.
func TestInjectShownHandoffAutoKeyOnDropsMailRecord(t *testing.T) {
	t.Run("confirmed_mail_record_resends_whole_block_after_handoff_auto", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")
		m2 := f.sendMail(t, "bob", "s2", "body 2")

		first := f.runMailCheck(t, "", "conv-keyon", f.transcriptPath)
		tag1 := extractTrailingHookTag(first)
		if tag1 == "" || !strings.Contains(first, "- "+m1.ID+" ") || !strings.Contains(first, "- "+m2.ID+" ") {
			t.Fatalf("first block missing expected mails or tag:\n%s", first)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, first)
		if silent := f.runMailCheck(t, "", "conv-keyon", f.transcriptPath); !isInjectShownCountLine(silent) {
			t.Fatalf("expected only the unread-count line after confirmation, got:\n%s", silent)
		}

		// Run real PreCompact handoff --auto without mutating the transcript.
		var handoffOut, handoffErr bytes.Buffer
		if code := cmdHandoffWithForce([]string{"context cycle"}, "", true, "", false, &handoffOut, &handoffErr); code != 0 {
			t.Fatalf("cmdHandoffWithForce --auto = %d, want 0; stderr=%s", code, handoffErr.String())
		}

		// Next prompt must drop the confirmed record and resend the whole block
		// (including previously confirmed m1 and m2) with a fresh tag.
		after := f.runMailCheck(t, "", "conv-keyon", f.transcriptPath)
		tag2 := extractTrailingHookTag(after)
		if tag2 == "" || tag2 == tag1 {
			t.Fatalf("expected fresh hook tag after handoff --auto (tag1=%q, tag2=%q):\n%s", tag1, tag2, after)
		}
		if !strings.Contains(after, "- "+m1.ID+" ") || !strings.Contains(after, "- "+m2.ID+" ") {
			t.Fatalf("post-handoff block did not resend previously confirmed mails %s and %s:\n%s", m1.ID, m2.ID, after)
		}

		appendTranscriptHookAttachment(t, f.transcriptPath, after)
		if silent := f.runMailCheck(t, "", "conv-keyon", f.transcriptPath); !isInjectShownCountLine(silent) {
			t.Fatalf("expected only the unread-count line after post-handoff block confirmed, got:\n%s", silent)
		}
	})

	t.Run("prime_record_dropped_before_first_scan_after_handoff_auto", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		primeInj := primeHookContextSuffix(f.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-prime-loss",
		}, io.Discard, true)
		primeTag := extractTrailingHookTag(primeInj.text)
		if primeTag == "" || !strings.Contains(primeInj.text, "- "+m1.ID+" ") {
			t.Fatalf("prime missing tagged mail block:\n%s", primeInj.text)
		}
		if primeInj.afterDelivery != nil {
			primeInj.afterDelivery()
		}

		// PreCompact handoff --auto bumps the counter before prompt 1 scans the transcript.
		var handoffOut, handoffErr bytes.Buffer
		if code := cmdHandoffWithForce([]string{"context cycle"}, "", true, "", false, &handoffOut, &handoffErr); code != 0 {
			t.Fatalf("cmdHandoffWithForce --auto = %d, want 0; stderr=%s", code, handoffErr.String())
		}

		// Even if the prime tag appears after a compact boundary (e.g. quoted in summary),
		// the count bump must drop the prime record before scanning.
		appendTranscriptCompactBoundary(t, f.transcriptPath)
		appendTranscriptRawLine(t, f.transcriptPath, fmt.Sprintf(`{"type":"user","content":"summary quoting %s"}`, primeTag))

		after := f.runMailCheck(t, "", "conv-prime-loss", f.transcriptPath)
		tag2 := extractTrailingHookTag(after)
		if tag2 == "" || tag2 == primeTag {
			t.Fatalf("expected fresh tag after handoff --auto dropped prime record (primeTag=%q, tag2=%q):\n%s", primeTag, tag2, after)
		}
		if !strings.Contains(after, "- "+m1.ID+" ") {
			t.Fatalf("post-handoff block did not resend mail %s after prime record dropped:\n%s", m1.ID, after)
		}
	})

	t.Run("unwritable_inject_path_does_not_fail_handoff", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		// Block creation of .gc/inject/shown by placing a plain file at .gc/inject.
		if err := os.WriteFile(filepath.Join(f.city, ".gc", "inject"), []byte("blocker"), 0o644); err != nil {
			t.Fatalf("WriteFile(.gc/inject): %v", err)
		}
		var handoffOut, handoffErr bytes.Buffer
		if code := cmdHandoffWithForce([]string{"context cycle"}, "", true, "", false, &handoffOut, &handoffErr); code != 0 {
			t.Fatalf("cmdHandoffWithForce --auto failed when .gc/inject is unwritable: code=%d stderr=%s", code, handoffErr.String())
		}
	})
}

func appendTranscriptHookSuccessAttachment(t *testing.T, path, hookEvent, shownContent, rawStdout string) {
	t.Helper()
	att := map[string]any{
		"type":      "hook_success",
		"hookEvent": hookEvent,
	}
	if shownContent != "" {
		att["content"] = shownContent
	}
	if rawStdout != "" {
		att["stdout"] = rawStdout
	}
	row, err := json.Marshal(map[string]any{
		"type":       "attachment",
		"attachment": att,
	})
	if err != nil {
		t.Fatalf("marshal hook_success attachment row: %v", err)
	}
	appendTranscriptRawLine(t, path, string(row))
}

func appendTranscriptHookAdditionalContextAttachment(t *testing.T, path, hookEvent string, contents []string) {
	t.Helper()
	row, err := json.Marshal(map[string]any{
		"type": "attachment",
		"attachment": map[string]any{
			"type":      "hook_additional_context",
			"hookEvent": hookEvent,
			"content":   contents,
		},
	})
	if err != nil {
		t.Fatalf("marshal hook_additional_context attachment row: %v", err)
	}
	appendTranscriptRawLine(t, path, string(row))
}

func appendTranscriptCompactSummaryRow(t *testing.T, path, summaryText string) {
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

func formatPersistedOutputFirst2KBPreview(full string) string {
	head := full
	if len(head) > 2048 {
		head = head[:2048]
	} else if idx := strings.Index(head, injectShownTagPrefix); idx >= 0 {
		head = head[:idx]
	}
	return "<persisted-output>\nOutput too large (25.0KB). Full output saved to: /tmp/x/hook-stdout.txt\n\nPreview (first 2KB):\n" + head + "\n...\n</persisted-output>"
}

func formatPersistedOutputStartAndEndPreview(full string, includeTailTag bool) string {
	head := full
	if len(head) > 2048 {
		head = head[:2048]
	} else if idx := strings.Index(head, injectShownTagPrefix); idx >= 0 {
		head = head[:idx]
	}
	tail := "tail snippet without tag"
	if includeTailTag {
		if len(full) > 512 {
			tail = full[len(full)-512:]
		} else {
			tail = full
		}
	}
	return "<persisted-output>\nOutput too large (25.0KB). Full output saved to: /tmp/x/hook-stdout.txt\n\nPreview (start and end):\n" + head + "\n...\n" + tail + "\n</persisted-output>"
}

// TestInjectShownOnlyShownTextConfirms verifies that a hook tag confirms only
// when present in the un-truncated text shown to the model, never from raw
// fields such as attachment.stdout or from <persisted-output> previews.
func TestInjectShownOnlyShownTextConfirms(t *testing.T) {
	t.Run("prompt_persisted_output_first_2kb_with_raw_stdout_does_not_confirm", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		first := f.runMailCheck(t, "", "conv-persisted-2kb", f.transcriptPath)
		tag1 := extractTrailingHookTag(first)
		if tag1 == "" || !strings.Contains(first, "- "+m1.ID+" ") {
			t.Fatalf("first block missing expected mail or tag:\n%s", first)
		}

		preview := formatPersistedOutputFirst2KBPreview(first)
		appendTranscriptHookSuccessAttachment(t, f.transcriptPath, "UserPromptSubmit", preview, first)

		second := f.runMailCheck(t, "", "conv-persisted-2kb", f.transcriptPath)
		tag2 := extractTrailingHookTag(second)
		if !strings.Contains(second, "- "+m1.ID+" ") || tag2 == "" || tag2 == tag1 {
			t.Fatalf("persisted-output 2KB preview with raw stdout must not confirm; want resend with fresh tag (tag1=%q, tag2=%q), got:\n%s", tag1, tag2, second)
		}

		// Once a real hook_success attachment carries the whole block in shown content,
		// the next prompt confirms it and prints only the unread count.
		appendTranscriptHookSuccessAttachment(t, f.transcriptPath, "UserPromptSubmit", second, second)
		if silent := f.runMailCheck(t, "", "conv-persisted-2kb", f.transcriptPath); !isInjectShownCountLine(silent) {
			t.Fatalf("expected only the unread-count line after full hook_success shown content confirmed, got:\n%s", silent)
		}
	})

	t.Run("prompt_persisted_output_start_and_end_without_tag_does_not_confirm", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		first := f.runMailCheck(t, "", "conv-persisted-se-notag", f.transcriptPath)
		tag1 := extractTrailingHookTag(first)
		if tag1 == "" {
			t.Fatalf("first block missing tag:\n%s", first)
		}

		preview := formatPersistedOutputStartAndEndPreview(first, false)
		appendTranscriptHookSuccessAttachment(t, f.transcriptPath, "UserPromptSubmit", preview, first)

		second := f.runMailCheck(t, "", "conv-persisted-se-notag", f.transcriptPath)
		tag2 := extractTrailingHookTag(second)
		if !strings.Contains(second, "- "+m1.ID+" ") || tag2 == "" || tag2 == tag1 {
			t.Fatalf("persisted-output start-and-end preview without tag in shown text must not confirm (tag1=%q, tag2=%q), got:\n%s", tag1, tag2, second)
		}
	})

	t.Run("prompt_persisted_output_start_and_end_with_tag_in_tail_does_not_confirm", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		first := f.runMailCheck(t, "", "conv-persisted-se-withtag", f.transcriptPath)
		tag1 := extractTrailingHookTag(first)
		if tag1 == "" {
			t.Fatalf("first block missing tag:\n%s", first)
		}

		preview := formatPersistedOutputStartAndEndPreview(first, true)
		appendTranscriptHookSuccessAttachment(t, f.transcriptPath, "UserPromptSubmit", preview, first)

		second := f.runMailCheck(t, "", "conv-persisted-se-withtag", f.transcriptPath)
		tag2 := extractTrailingHookTag(second)
		if !strings.Contains(second, "- "+m1.ID+" ") || tag2 == "" || tag2 == tag1 {
			t.Fatalf("persisted-output start-and-end preview carrying tail tag must not confirm truncated block (tag1=%q, tag2=%q), got:\n%s", tag1, tag2, second)
		}
	})

	t.Run("prime_persisted_output_first_2kb_with_raw_stdout_does_not_confirm", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		primeInj := primeHookContextSuffix(f.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-prime-persisted",
		}, io.Discard, true)
		primeTag := extractTrailingHookTag(primeInj.text)
		if primeTag == "" || !strings.Contains(primeInj.text, "- "+m1.ID+" ") {
			t.Fatalf("prime block missing expected mail or tag:\n%s", primeInj.text)
		}
		if primeInj.afterDelivery != nil {
			primeInj.afterDelivery()
		}

		preview := formatPersistedOutputFirst2KBPreview(primeInj.text)
		appendTranscriptHookSuccessAttachment(t, f.transcriptPath, "SessionStart", preview, primeInj.text)

		firstPrompt := f.runMailCheck(t, "", "conv-prime-persisted", f.transcriptPath)
		tag2 := extractTrailingHookTag(firstPrompt)
		if !strings.Contains(firstPrompt, "- "+m1.ID+" ") || tag2 == "" || tag2 == primeTag {
			t.Fatalf("prime persisted-output preview with raw stdout must not confirm; want resend with fresh tag (primeTag=%q, tag2=%q), got:\n%s", primeTag, tag2, firstPrompt)
		}
	})

	t.Run("raw_stdout_without_shown_content_does_not_confirm", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		first := f.runMailCheck(t, "", "conv-raw-stdout-only", f.transcriptPath)
		tag1 := extractTrailingHookTag(first)
		if tag1 == "" {
			t.Fatalf("first block missing tag:\n%s", first)
		}

		appendTranscriptHookSuccessAttachment(t, f.transcriptPath, "UserPromptSubmit", "", first)

		second := f.runMailCheck(t, "", "conv-raw-stdout-only", f.transcriptPath)
		tag2 := extractTrailingHookTag(second)
		if !strings.Contains(second, "- "+m1.ID+" ") || tag2 == "" || tag2 == tag1 {
			t.Fatalf("raw stdout without shown content must not confirm (tag1=%q, tag2=%q), got:\n%s", tag1, tag2, second)
		}
	})

	t.Run("full_block_mentioning_persisted_output_in_mail_body_still_confirms", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		_ = f.sendMail(t, "alice", "check wrapper", "Handle <persisted-output>Output too large</persisted-output> previews")

		first := f.runMailCheck(t, "", "conv-mentions-tag", f.transcriptPath)
		if extractTrailingHookTag(first) == "" {
			t.Fatalf("first block missing tag:\n%s", first)
		}
		appendTranscriptHookSuccessAttachment(t, f.transcriptPath, "UserPromptSubmit", first, first)

		if silent := f.runMailCheck(t, "", "conv-mentions-tag", f.transcriptPath); !isInjectShownCountLine(silent) {
			t.Fatalf("full un-truncated block quoting persisted-output in body should confirm, got:\n%s", silent)
		}
	})

	t.Run("full_block_quoting_unclosed_persisted_output_marker_in_mail_body_confirms", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		quoted := f.sendMail(t, "alice", "pasted log", "<persisted-output>Output too large to paste here; the full log is attached to the ticket")
		plain := f.sendMail(t, "bob", "s2", "body 2")

		first := f.runMailCheck(t, "", "conv-quoted-marker", f.transcriptPath)
		if extractTrailingHookTag(first) == "" || !strings.Contains(first, "- "+quoted.ID+" ") || !strings.Contains(first, "- "+plain.ID+" ") {
			t.Fatalf("first block missing tag or previews:\n%s", first)
		}
		if strings.Contains(first, "</persisted-output>") {
			t.Fatalf("test needs a block with no closing persisted-output tag:\n%s", first)
		}
		// The shown content is the whole block: the output less its trailing newline.
		appendTranscriptHookSuccessAttachment(t, f.transcriptPath, "UserPromptSubmit", strings.TrimSuffix(first, "\n"), first)

		next := f.runMailCheck(t, "", "conv-quoted-marker", f.transcriptPath)
		for _, m := range []mail.Message{quoted, plain} {
			if strings.Contains(next, "- "+m.ID+" ") {
				t.Fatalf("whole block quoting an unclosed persisted-output marker must confirm; %s previewed again:\n%s", m.ID, next)
			}
		}
		if !isInjectShownCountLine(next) {
			t.Fatalf("expected only the unread-count line after the quoting block confirmed, got:\n%s", next)
		}
	})
}

// TestInjectShownCompactSummaryNeverConfirms verifies that a tag quoted only in
// a Claude Code compaction summary row (type "user", isCompactSummary: true)
// never confirms on any record scan, including a SessionStart record's first
// scan when the PreCompact bump did not run.
func TestInjectShownCompactSummaryNeverConfirms(t *testing.T) {
	t.Run("session_start_record_without_precompact_bump_resends_after_summary_quote", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")
		m2 := f.sendMail(t, "bob", "s2", "body 2")

		primeInj := primeHookContextSuffix(f.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-summary-no-bump",
		}, io.Discard, true)
		primeTag := extractTrailingHookTag(primeInj.text)
		if primeTag == "" || !strings.Contains(primeInj.text, "- "+m1.ID+" ") || !strings.Contains(primeInj.text, "- "+m2.ID+" ") {
			t.Fatalf("prime missing tagged mail block:\n%s", primeInj.text)
		}
		if primeInj.afterDelivery != nil {
			primeInj.afterDelivery()
		}

		// PreCompact bump is intentionally NOT made.
		// Transcript records pre-compaction prime block, then compact_boundary,
		// then a compaction summary row quoting the prime tag.
		appendTranscriptHookAttachment(t, f.transcriptPath, primeInj.text)
		appendTranscriptCompactBoundary(t, f.transcriptPath)
		appendTranscriptCompactSummaryRow(t, f.transcriptPath, "Compaction summary quoting "+primeTag)

		after := f.runMailCheck(t, "", "conv-summary-no-bump", f.transcriptPath)
		tag2 := extractTrailingHookTag(after)
		if tag2 == "" || tag2 == primeTag {
			t.Fatalf("compaction summary quoting prime tag must not confirm; want fresh tag (primeTag=%q, tag2=%q), got:\n%s", primeTag, tag2, after)
		}
		if !strings.Contains(after, "You have 2 unread message(s).") || !strings.Contains(after, "- "+m1.ID+" ") || !strings.Contains(after, "- "+m2.ID+" ") {
			t.Fatalf("expected whole unread block resent after compaction summary, got:\n%s", after)
		}

		// Confirming the resent block via a real attachment row leaves the next prompt only the unread count.
		appendTranscriptHookSuccessAttachment(t, f.transcriptPath, "UserPromptSubmit", after, after)
		if silent := f.runMailCheck(t, "", "conv-summary-no-bump", f.transcriptPath); !isInjectShownCountLine(silent) {
			t.Fatalf("expected only the unread-count line after resent block confirmed, got:\n%s", silent)
		}
	})

	t.Run("prompt_record_summary_row_quoting_tag_never_confirms", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		first := f.runMailCheck(t, "", "conv-prompt-summary", f.transcriptPath)
		tag1 := extractTrailingHookTag(first)
		if tag1 == "" {
			t.Fatalf("first block missing tag:\n%s", first)
		}

		appendTranscriptCompactSummaryRow(t, f.transcriptPath, "Compaction summary quoting "+tag1)

		second := f.runMailCheck(t, "", "conv-prompt-summary", f.transcriptPath)
		tag2 := extractTrailingHookTag(second)
		if !strings.Contains(second, "- "+m1.ID+" ") || tag2 == "" || tag2 == tag1 {
			t.Fatalf("compaction summary quoting prompt tag must not confirm (tag1=%q, tag2=%q), got:\n%s", tag1, tag2, second)
		}
	})

	t.Run("post_compact_prime_hook_additional_context_still_confirms_after_summary", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")

		appendTranscriptUsageRow(t, f.transcriptPath, 150_000)
		appendTranscriptCompactBoundary(t, f.transcriptPath)
		appendTranscriptCompactSummaryRow(t, f.transcriptPath, "Summary of prior conversation")

		primeInj := primeHookContextSuffix(f.city, true, primeHookContext{
			HookEventName:     "SessionStart",
			ProviderSessionID: "conv-postcompact-summary",
		}, io.Discard, true)
		if !strings.Contains(primeInj.text, "- "+m1.ID+" ") || extractTrailingHookTag(primeInj.text) == "" {
			t.Fatalf("prime missing tagged mail block:\n%s", primeInj.text)
		}
		if primeInj.afterDelivery != nil {
			primeInj.afterDelivery()
		}

		appendTranscriptHookAdditionalContextAttachment(t, f.transcriptPath, "SessionStart", []string{primeInj.text})
		if got := f.runMailCheck(t, "", "conv-postcompact-summary", f.transcriptPath); !isInjectShownCountLine(got) {
			t.Fatalf("expected only the unread-count line after post-compact prime hook_additional_context confirmed, got:\n%s", got)
		}
	})
}

// injectShownCountLineForTest is the reminder hook_text="new" writes when
// unread mail exists but every unread mail is already shown or in the
// baseline. Spelled out here so the test pins the bytes.
func injectShownCountLineForTest(unread int) string {
	return fmt.Sprintf("<system-reminder>\nYou have %d unread message(s), none new since the last reminder; run 'gc mail inbox' to list them.\n</system-reminder>\n", unread)
}

var injectShownCountLinePattern = regexp.MustCompile(`\A<system-reminder>\nYou have [1-9][0-9]* unread message\(s\), none new since the last reminder; run 'gc mail inbox' to list them\.\n</system-reminder>\n\z`)

// isInjectShownCountLine reports whether a mail check output is the
// hook_text="new" unread-count reminder and nothing else.
func isInjectShownCountLine(out string) bool {
	return injectShownCountLinePattern.MatchString(out)
}

func loadInjectShownMailRecordForTest(t *testing.T, cityPath, sessionKey string) injectShownMailRecord {
	t.Helper()
	raw, err := os.ReadFile(shownMailRecordPathForTest(cityPath, sessionKey))
	if err != nil {
		t.Fatalf("read mail shown record: %v", err)
	}
	var rec injectShownMailRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("decode mail shown record: %v", err)
	}
	return rec
}

func sortedInjectShownKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestInjectShownCountLineWhenNoMailIsNew verifies that with hook_text="new"
// a prompt whose unread mail is all already shown writes one short
// unread-count reminder instead of nothing, and that new mail still gets the
// ordinary block previewing only that mail.
func TestInjectShownCountLineWhenNoMailIsNew(t *testing.T) {
	t.Run("three_confirmed_then_count_line_then_fourth_previewed_alone", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")
		m2 := f.sendMail(t, "bob", "s2", "body 2")
		m3 := f.sendMail(t, "carol", "s3", "body 3")

		first := f.runMailCheck(t, "", "conv-count", f.transcriptPath)
		for _, m := range []mail.Message{m1, m2, m3} {
			if !strings.Contains(first, "- "+m.ID+" ") {
				t.Fatalf("first block missing preview %s:\n%s", m.ID, first)
			}
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, first)

		second := f.runMailCheck(t, "", "conv-count", f.transcriptPath)
		if want := injectShownCountLineForTest(3); second != want {
			t.Fatalf("prompt after three confirmed mails:\ngot:\n%q\nwant:\n%q", second, want)
		}
		if len(second) > 160 {
			t.Fatalf("count line is %d bytes, want at most 160: %q", len(second), second)
		}
		if strings.Contains(second, injectShownTagPrefix) {
			t.Fatalf("count line must carry no hook tag: %q", second)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, second)

		m4 := f.sendMail(t, "dave", "s4", "body 4")
		third := f.runMailCheck(t, "", "conv-count", f.transcriptPath)
		if !strings.Contains(third, "You have 4 unread message(s).") || !strings.Contains(third, "- "+m4.ID+" ") {
			t.Fatalf("fourth mail must arrive in the ordinary block:\n%s", third)
		}
		for _, m := range []mail.Message{m1, m2, m3} {
			if strings.Contains(third, "- "+m.ID+" ") {
				t.Fatalf("block with the fourth mail repeated already-shown %s:\n%s", m.ID, third)
			}
		}
		if extractTrailingHookTag(third) == "" {
			t.Fatalf("block with the fourth mail missing its hook tag:\n%s", third)
		}
	})

	t.Run("count_line_adds_no_pending_keeps_sets_and_archives_nothing", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")
		m2 := f.sendMail(t, "bob", "s2", "body 2")
		m3 := f.sendMail(t, "carol", "s3", "body 3")
		// A fourth, auto-handoff mail is only counted by the first block, so it
		// lands in the baseline without a preview.
		handoff, err := f.store.Create(beads.Bead{
			Title:    "handoff-counted",
			Type:     "message",
			Assignee: "worker",
			From:     "worker",
			Labels:   []string{mail.AutoHandoffLabel, mail.ArchiveAfterInjectLabel},
		})
		if err != nil {
			t.Fatalf("create auto handoff: %v", err)
		}

		first := f.runMailCheck(t, "", "conv-count-rec", f.transcriptPath)
		if strings.Contains(first, "- "+handoff.ID+" ") {
			t.Fatalf("first block should only count the fourth mail %s:\n%s", handoff.ID, first)
		}
		appendTranscriptHookAttachment(t, f.transcriptPath, first)

		for prompt := 2; prompt <= 3; prompt++ {
			out := f.runMailCheck(t, "", "conv-count-rec", f.transcriptPath)
			if want := injectShownCountLineForTest(4); out != want {
				t.Fatalf("prompt %d:\ngot:\n%q\nwant:\n%q", prompt, out, want)
			}
			appendTranscriptHookAttachment(t, f.transcriptPath, out)

			rec := loadInjectShownMailRecordForTest(t, f.city, f.sessionBead.ID)
			if len(rec.Pending) != 0 {
				t.Fatalf("prompt %d: count line added pending entries: %+v", prompt, rec.Pending)
			}
			wantShown := []string{m1.ID, m2.ID, m3.ID}
			sort.Strings(wantShown)
			if got := sortedInjectShownKeys(rec.Shown); strings.Join(got, ",") != strings.Join(wantShown, ",") {
				t.Fatalf("prompt %d: shown = %v, want %v", prompt, got, wantShown)
			}
			wantBaseline := []string{m1.ID, m2.ID, m3.ID, handoff.ID}
			sort.Strings(wantBaseline)
			if got := sortedInjectShownKeys(rec.BaselineIDs); strings.Join(got, ",") != strings.Join(wantBaseline, ",") {
				t.Fatalf("prompt %d: baseline = %v, want %v", prompt, got, wantBaseline)
			}
		}

		b, err := f.store.Get(handoff.ID)
		if err != nil {
			t.Fatalf("Get(%s): %v", handoff.ID, err)
		}
		if b.Status != "open" {
			t.Fatalf("count line archived the counted-only auto-handoff %s: status=%q", handoff.ID, b.Status)
		}
	})

	t.Run("no_unread_mail_writes_nothing", func(t *testing.T) {
		f := seedInjectShownCity(t, "new", "claude")
		m1 := f.sendMail(t, "alice", "s1", "body 1")
		first := f.runMailCheck(t, "", "conv-count-empty", f.transcriptPath)
		appendTranscriptHookAttachment(t, f.transcriptPath, first)
		if err := f.mp.MarkRead(m1.ID); err != nil {
			t.Fatalf("MarkRead: %v", err)
		}
		if got := f.runMailCheck(t, "", "conv-count-empty", f.transcriptPath); got != "" {
			t.Fatalf("empty inbox must write nothing, got:\n%q", got)
		}
	})

	// One Claude session, five unread mails, ten prompts, the first block
	// confirmed after prompt 1: the bytes the hook writes with the key absent
	// and with hook_text="new".
	t.Run("ten_prompts_byte_totals", func(t *testing.T) {
		runTen := func(t *testing.T, hookText string) (int, []string) {
			t.Helper()
			f := seedInjectShownCity(t, hookText, "claude")
			for i := 1; i <= 5; i++ {
				body := fmt.Sprintf("message %d: %s", i, strings.Repeat("status of the build and the next step to take. ", 4))
				f.sendMail(t, fmt.Sprintf("sender-%d", i), fmt.Sprintf("update %d", i), body)
			}
			total := 0
			outs := make([]string, 0, 10)
			for prompt := 1; prompt <= 10; prompt++ {
				out := f.runMailCheck(t, "", "conv-ten", f.transcriptPath)
				total += len(out)
				outs = append(outs, out)
				appendTranscriptHookAttachment(t, f.transcriptPath, out)
			}
			return total, outs
		}

		absentTotal, absentOuts := runTen(t, "")
		for i, out := range absentOuts {
			if out != absentOuts[0] {
				t.Fatalf("key absent: prompt %d differs from prompt 1:\n%q\n%q", i+1, out, absentOuts[0])
			}
		}
		newTotal, newOuts := runTen(t, "new")
		if extractTrailingHookTag(newOuts[0]) == "" {
			t.Fatalf("key new: prompt 1 must be the tagged block:\n%s", newOuts[0])
		}
		countLine := injectShownCountLineForTest(5)
		for i, out := range newOuts[1:] {
			if out != countLine {
				t.Fatalf("key new: prompt %d:\ngot:\n%q\nwant:\n%q", i+2, out, countLine)
			}
		}
		if want := len(newOuts[0]) + 9*len(countLine); newTotal != want {
			t.Fatalf("key new total = %d, want %d", newTotal, want)
		}
		t.Logf("ten prompts, five unread mails: key absent %d bytes; key new %d bytes (first block %d + 9 x count line %d)",
			absentTotal, newTotal, len(newOuts[0]), len(countLine))
	})
}
