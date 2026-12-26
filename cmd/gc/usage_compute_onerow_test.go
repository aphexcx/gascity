package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sessionlog"
	"github.com/gastownhall/gascity/internal/usage"
)

// writeClaudeUsageTranscript writes a claude transcript holding one
// usage-bearing assistant response per message id, replacing any earlier body.
func writeClaudeUsageTranscript(t *testing.T, path string, messageIDs ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var body []byte
	for _, id := range messageIDs {
		line, err := json.Marshal(map[string]any{
			"type": "assistant",
			"uuid": "entry-" + id,
			"message": map[string]any{
				"id":    id,
				"role":  "assistant",
				"model": "claude-opus-4-7",
				"usage": map[string]any{"input_tokens": 100, "output_tokens": 10},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		body = append(append(body, line...), '\n')
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A missing keyed transcript can stay absent for the whole terminal interval.
// Skip even the bead Get between attempts, but recover a late flush.
func TestEmitDueComputeFactsBacksOffTerminalTranscriptMiss(t *testing.T) {
	root := t.TempDir()
	meta := map[string]string{
		"state":            "asleep",
		"session_name":     "claude-terminal",
		"awake_started_at": liveSweepStart().Format(time.RFC3339),
		"work_dir":         t.TempDir(),
		"provider":         "claude",
		"session_key":      "11111111-1111-4111-8111-111111111111",
	}
	h := newLiveSweepHarness(t, root, meta)
	h.info.SessionKey = meta["session_key"]
	store := &getCountingStore{Store: h.store}
	h.cr.cs.cityBeadStore = store
	h.tick()
	writeClaudeUsageTranscript(t, filepath.Join(root, sessionlog.ProjectSlug(meta["work_dir"]), h.info.SessionKey+".jsonl"), "msg-old")
	store.reset()
	h.tick()
	if got := store.count(); got != 0 {
		t.Errorf("immediate retry made %d Gets, want 0", got)
	}
	if got := rawSinkModelFactCount(t, h.sinkPath); got != 0 {
		t.Fatalf("got %d model rows before the retry or key change, want 0", got)
	}

	// A new key invalidates the delay, even in the same awake interval.
	h.info.SessionKey = "22222222-2222-4222-8222-222222222222"
	if err := h.store.SetMetadata(h.beadID, "session_key", h.info.SessionKey); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetMetadata(h.beadID, session.MetadataKeyInvocationUsageCursor, "new-cursor"); err != nil {
		t.Fatal(err)
	}
	store.reset()
	h.tick()
	if store.count() == 0 {
		t.Fatal("the old conversation suppressed the new key's first lookup")
	}
	if got := rawSinkModelFactCount(t, h.sinkPath); got != 1 {
		t.Errorf("rotation recovered %d old model rows, want 1", got)
	}
	if got := h.cursor(t); got != "new-cursor" {
		t.Fatalf("retired conversation changed the replacement cursor to %q", got)
	}
	writeClaudeUsageTranscript(t, filepath.Join(root, sessionlog.ProjectSlug(meta["work_dir"]), h.info.SessionKey+".jsonl"), "msg-late")
	h.meta["session_key"] = h.info.SessionKey
	h.tick()
	if got := h.cursor(t); got != "new-cursor" {
		t.Fatalf("new conversation did not get its own back-off, cursor = %q", got)
	}
	h.expireSweepThrottle()
	h.tick()
	if got := h.cursor(t); got != "msg-late" {
		t.Errorf("cursor after late flush = %q, want msg-late", got)
	}
	if got := rawSinkFactCount(t, h.sinkPath, usage.KindCompute); got != 1 {
		t.Errorf("got %d compute rows across retries, want 1", got)
	}
	if got := rawSinkModelFactCount(t, h.sinkPath); got != 2 {
		t.Errorf("got %d model rows across both keys, want 2", got)
	}
	b, err := h.store.Get(h.beadID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Metadata[usageComputeEmittedAtKey] != h.info.AwakeStartedAt {
		t.Fatal("late flush did not close the interval")
	}
}

func TestEmitDueComputeFactsFailedAppendThenCloseDuringBackoff(t *testing.T) {
	root := t.TempDir()
	meta := map[string]string{
		"state":            "asleep",
		"session_name":     "claude-terminal",
		"awake_started_at": liveSweepStart().Format(time.RFC3339),
		"work_dir":         t.TempDir(),
		"provider":         "claude",
		"session_key":      "11111111-1111-4111-8111-111111111111",
	}
	h := newLiveSweepHarness(t, root, meta)
	h.info.SessionKey = meta["session_key"]
	sink := h.cr.cs.usageSink
	failed := &erroringSink{}
	h.cr.cs.usageSink = failed
	h.tick()
	if failed.calls != 1 || !h.memo().terminalRetryAt.IsZero() {
		t.Fatal("failed compute append must leave the next tick eligible")
	}
	if failed.deadline.IsZero() || time.Until(failed.deadline) > defaultTickBudget {
		t.Errorf("usage deadline = %v, want at most one tick even without a parent deadline", failed.deadline)
	}
	h.cr.cs.usageSink = sink
	h.tick()
	if h.memo().terminalRetryAt.IsZero() || rawSinkFactCount(t, h.sinkPath, usage.KindCompute) != 1 {
		t.Fatal("immediate retry must record compute and back off the missing transcript")
	}
	writeClaudeUsageTranscript(t, filepath.Join(root, sessionlog.ProjectSlug(meta["work_dir"]), h.info.SessionKey+".jsonl"), "late-a", "late-b")
	// A partial snapshot can omit a session that is still open.
	h.cr.emitDueComputeFacts(t.Context(), nil, false)
	if h.memo().terminalRetryAt.IsZero() || rawSinkModelFactCount(t, h.sinkPath) != 0 {
		t.Fatal("an omitted open session must keep its back-off")
	}
	if err := h.store.Close(h.beadID); err != nil {
		t.Fatal(err)
	}
	// Closed sessions disappear from the open snapshot. Retire the memo once.
	h.cr.emitDueComputeFacts(t.Context(), nil, false)
	h.cr.emitDueComputeFacts(t.Context(), nil, false)
	if got := rawSinkModelFactCount(t, h.sinkPath); got != 2 {
		t.Errorf("close recovered %d model rows, want 2", got)
	}
	if _, ok := h.cr.liveSweepMemos.Load(h.beadID); ok {
		t.Error("closed session still holds a sweep memo")
	}
}

// TestEmitDueComputeFactsLiveSweepDoesNotPinPreviousConversation drives the real
// live lane (its per-conversation memo included) across a restart into a fresh
// conversation. gc stamps the new session_key before the provider writes that
// conversation's transcript; a live tick in that gap must not memoize the
// workdir's newest transcript — the conversation just left — because the memo
// keeps the path for the whole awake epoch and re-sweeps it against the cursor
// the prompt-op seam advances in the new transcript. Pinned, the lane re-wrote
// the previous conversation's requests on every pass and never billed the new
// conversation.
func TestEmitDueComputeFactsLiveSweepDoesNotPinPreviousConversation(t *testing.T) {
	root := t.TempDir()
	workDir := t.TempDir()
	slugDir := filepath.Join(root, sessionlog.ProjectSlug(workDir))
	const previousKey = "11111111-1111-4111-8111-111111111111"
	const currentKey = "22222222-2222-4222-8222-222222222222"
	previous := filepath.Join(slugDir, previousKey+".jsonl")
	current := filepath.Join(slugDir, currentKey+".jsonl")

	// The previous conversation is fully billed: its last request is the cursor.
	writeClaudeUsageTranscript(t, previous, "msg-a1", "msg-a2", "msg-a3")
	meta := map[string]string{
		"state":                                  "active",
		"session_name":                           "claude-live-1",
		"awake_started_at":                       liveSweepStart().Format(time.RFC3339),
		"work_dir":                               workDir,
		"provider":                               "claude",
		"builtin_ancestor":                       "claude",
		"session_key":                            currentKey,
		"molecule_id":                            "run-C",
		session.MetadataKeyInvocationUsageCursor: "msg-a3",
	}
	h := newLiveSweepHarness(t, root, meta)

	// Tick 1: the new conversation's transcript is not written yet.
	h.tick()
	if memo := h.memo(); memo.path != "" {
		t.Fatalf("live lane memoized %q before the session's own transcript existed; want no path until %s is written", memo.path, current)
	}
	if got := rawSinkModelFactCount(t, h.sinkPath); got != 0 {
		t.Fatalf("tick 1 wrote %d model rows, want 0", got)
	}

	// The new conversation's first response lands; the next pass bills it.
	writeClaudeUsageTranscript(t, current, "msg-b1")
	h.expireSweepThrottle()
	h.tick()
	if memo := h.memo(); memo.path != current {
		t.Fatalf("memoized path = %q, want the session's keyed transcript %q", memo.path, current)
	}
	if got := rawSinkModelFactCount(t, h.sinkPath); got != 1 {
		t.Fatalf("tick 2 model rows = %d, want 1 (msg-b1)", got)
	}

	// A prompt op records the next response and moves the shared cursor (the
	// seam's write, stood in for here). The live pass that follows must find
	// that cursor in its own file and write nothing.
	writeClaudeUsageTranscript(t, current, "msg-b1", "msg-b2")
	if err := h.store.SetMetadata(h.beadID, session.MetadataKeyInvocationUsageCursor, "msg-b2"); err != nil {
		t.Fatal(err)
	}
	h.expireSweepThrottle()
	h.tick()
	if got := rawSinkModelFactCount(t, h.sinkPath); got != 1 {
		t.Fatalf("tick 3 model rows = %d, want 1: a live pass after the seam advanced the cursor must not re-write any request", got)
	}
}
