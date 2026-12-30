package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

// codexRolloutFixture is a real Codex rollout's head and tail reduced to its
// shape: event types, token counts, the reported context window and the model,
// with every message's text removed. Its last token_count reports 182,391
// input tokens of a 258,400-token window (about 71 percent, the advisory band).
const codexRolloutFixture = "testdata/codex-rollout-context.jsonl"

func clearContextInjectEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GC_INJECT_CONTEXT", "")
	t.Setenv("GC_CONTEXT_ADVISORY_PCT", "")
	t.Setenv("GC_CONTEXT_URGENT_PCT", "")
	t.Setenv("GC_CONTEXT_WINDOW_TOKENS", "")
}

func codexTurnContextEntry(model string) string {
	return fmt.Sprintf(`{"type":"turn_context","payload":{"model":%q}}`, model)
}

// codexTokenCountEntry builds an event_msg token_count line in the rollout's
// shape. window is the raw JSON value of model_context_window ("null" when the
// rollout reports none).
func codexTokenCountEntry(lastInput int, window string) string {
	return fmt.Sprintf(
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":100,"reasoning_output_tokens":0,"total_tokens":%d},"last_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":100,"reasoning_output_tokens":0,"total_tokens":%d},"model_context_window":%s}}}`,
		lastInput, lastInput/2, lastInput+100, lastInput, lastInput/2, lastInput+100, window)
}

func TestContextInjectCodexRolloutAdvisoryBand(t *testing.T) {
	clearContextInjectEnv(t)
	got := contextInjectLine(hookInputFor(codexRolloutFixture))
	if !strings.Contains(got, "182k/258k") || !strings.Contains(got, "~71%") {
		t.Errorf("Codex rollout at 71%% of its window must get the advisory line, got %q", got)
	}
	if strings.Contains(got, "HIGH") {
		t.Errorf("71%% is the advisory band, not urgent: %q", got)
	}
}

// The rollout's own model_context_window is the session's real window (it
// carries a configured window, too), so it wins over the model table.
func TestContextInjectCodexRolloutUsesReportedWindow(t *testing.T) {
	clearContextInjectEnv(t)
	p := writeTranscript(t,
		codexTurnContextEntry("gpt-6.3-astra"),
		codexTokenCountEntry(600_000, "828400"),
	)
	got := contextInjectLine(hookInputFor(p))
	if !strings.Contains(got, "600k/828k") || !strings.Contains(got, "~72%") {
		t.Errorf("reported 828,400 window must be used, got %q", got)
	}
	if strings.Contains(got, "HIGH") {
		t.Errorf("72%% of the reported window is advisory, not urgent: %q", got)
	}
}

// Without a reported window the turn_context model resolves through the
// shared table instead of the 200k floor (180k would read 90%, urgent).
func TestContextInjectCodexRolloutFallsBackToModelTable(t *testing.T) {
	clearContextInjectEnv(t)
	p := writeTranscript(t,
		codexTurnContextEntry("gpt-6.3-astra"),
		codexTokenCountEntry(180_000, "null"),
	)
	got := contextInjectLine(hookInputFor(p))
	if !strings.Contains(got, "180k/258k") || !strings.Contains(got, "~70%") {
		t.Errorf("no reported window: the table's gpt-6 window must apply, got %q", got)
	}
	if strings.Contains(got, "HIGH") {
		t.Errorf("70%% of the table window is advisory, not urgent: %q", got)
	}
}

func TestContextInjectCodexRolloutUnknownModelFloorsToDefault(t *testing.T) {
	clearContextInjectEnv(t)
	p := writeTranscript(t,
		codexTurnContextEntry("some-other-model"),
		codexTokenCountEntry(150_000, "null"),
	)
	got := contextInjectLine(hookInputFor(p))
	if !strings.Contains(got, "150k/200k") || !strings.Contains(got, "~75%") {
		t.Errorf("unknown model with no reported window must floor to 200k, got %q", got)
	}
}

// After a compaction the newest token_count reads low again; it is the live
// context size, so an older high reading must not fire the line.
func TestContextInjectCodexRolloutLastTokenCountWins(t *testing.T) {
	clearContextInjectEnv(t)
	p := writeTranscript(t,
		codexTurnContextEntry("gpt-6.3-astra"),
		codexTokenCountEntry(230_000, "258400"),
		codexTokenCountEntry(40_000, "258400"),
	)
	if got := contextInjectLine(hookInputFor(p)); got != "" {
		t.Errorf("last token_count (15%%) should win and be silent, got %q", got)
	}
}

// Codex writes token_count events with null info on rate-limit-only
// refreshes; they carry no usage and must not hide the last real reading.
func TestContextInjectCodexRolloutSkipsTokenCountWithoutUsage(t *testing.T) {
	clearContextInjectEnv(t)
	p := writeTranscript(t,
		codexTurnContextEntry("gpt-6.3-astra"),
		codexTokenCountEntry(182_000, "258400"),
		`{"type":"event_msg","payload":{"type":"token_count","info":null}}`,
		codexTokenCountEntry(0, "258400"),
	)
	got := contextInjectLine(hookInputFor(p))
	if !strings.Contains(got, "182k/258k") {
		t.Errorf("a token_count without usage must not replace the last reading, got %q", got)
	}
}

func TestContextInjectCodexRolloutSilentWithoutUsage(t *testing.T) {
	clearContextInjectEnv(t)
	p := writeTranscript(t,
		codexTurnContextEntry("gpt-6.3-astra"),
		`{"type":"event_msg","payload":{"type":"token_count","info":null}}`,
		codexTokenCountEntry(0, "258400"),
	)
	if got := contextInjectLine(hookInputFor(p)); got != "" {
		t.Errorf("rollout with no usage must be silent, got %q", got)
	}
}

// gc's own window settings stay the operator's override: the advisory
// policy's window_tokens and GC_CONTEXT_WINDOW_TOKENS both win over the
// window the rollout reports.
func TestContextInjectCodexRolloutGCWindowSettingsWin(t *testing.T) {
	clearContextInjectEnv(t)
	tier := []config.ContextAdvisoryTier{{Threshold: contextInjectInt(10), Message: contextInjectString("agent {{.Tokens}}/{{.Window}}")}}

	agent := &config.ContextAdvisory{WindowTokens: contextInjectInt(200_000), Tiers: tier}
	if got := contextInjectLineForAdvisory(hookInputFor(codexRolloutFixture), nil, agent); got != "agent 182391/200000\n" {
		t.Errorf("policy window_tokens must win over the reported window, got %q", got)
	}

	t.Setenv("GC_CONTEXT_WINDOW_TOKENS", "300000")
	agent = &config.ContextAdvisory{WindowTokens: contextInjectInt(200_000), Tiers: tier}
	if got := contextInjectLineForAdvisory(hookInputFor(codexRolloutFixture), nil, agent); got != "agent 182391/300000\n" {
		t.Errorf("GC_CONTEXT_WINDOW_TOKENS must win over every other window, got %q", got)
	}
}

// TestNudgeDrainInjectCodexHookEmitsAdvisoryFromRollout runs the Codex
// UserPromptSubmit hook path (nudge drain --inject --hook-format codex) on a
// rollout above the advisory threshold: Codex hands the rollout to the hook as
// transcript_path, the same field a Claude transcript arrives in.
func TestNudgeDrainInjectCodexHookEmitsAdvisoryFromRollout(t *testing.T) {
	unmanagedInjectEnv(t)
	t.Setenv("GC_AGENT", "worker") // managed identity, but no alias/session id
	clearContextInjectEnv(t)

	rollout, err := filepath.Abs(codexRolloutFixture)
	if err != nil {
		t.Fatalf("filepath.Abs(%q): %v", codexRolloutFixture, err)
	}
	withHookStdin(t, hookInputFor(rollout))

	var stdout, stderr bytes.Buffer
	if code := cmdNudgeDrainWithFormat(nil, true, "codex", &stdout, &stderr); code != 0 {
		t.Fatalf("cmdNudgeDrainWithFormat = %d, want 0; stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "182k/258k") || !strings.Contains(out, "~71%") {
		t.Errorf("Codex hook dropped the context advisory for its rollout: %q", out)
	}
}
