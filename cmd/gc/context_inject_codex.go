package main

import (
	"encoding/json"
	"strings"
)

// codexRolloutEntry is the subset of a Codex rollout JSONL entry the context
// advisory reads. A turn_context entry names the model for the turn that
// follows it; an event_msg token_count entry reports the last model call's
// usage and the session's context window. Info is null on rate-limit-only
// refreshes.
type codexRolloutEntry struct {
	Type    string `json:"type"`
	Payload struct {
		Type  string `json:"type"`
		Model string `json:"model"`
		Info  *struct {
			LastTokenUsage struct {
				InputTokens int `json:"input_tokens"`
			} `json:"last_token_usage"`
			ModelContextWindow int `json:"model_context_window"`
		} `json:"info"`
	} `json:"payload"`
}

// codexRolloutContext reads a Codex rollout tail (JSONL) and returns the
// context footprint of its last token_count event that carries usage: the
// last call's input_tokens (Codex counts cached input inside input_tokens, so
// it is the whole prompt side) and the model_context_window the rollout
// reports, 0 when it reports none. Every turn_context model seen is returned
// for the window-table fallback. ok is false when the tail holds no usage.
func codexRolloutContext(data []byte) (usage transcriptContext, ok bool) {
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.Contains(line, `"turn_context"`) && !strings.Contains(line, `"token_count"`) {
			continue
		}
		var entry codexRolloutEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		switch {
		case entry.Type == "turn_context":
			if m := entry.Payload.Model; m != "" {
				usage.models = append(usage.models, m)
			}
		case entry.Type == "event_msg" && entry.Payload.Type == "token_count" && entry.Payload.Info != nil:
			info := entry.Payload.Info
			if info.LastTokenUsage.InputTokens <= 0 {
				continue
			}
			// The LAST token_count with usage is the live context size (after a
			// compaction the newest reading is low again).
			usage.tokens = info.LastTokenUsage.InputTokens
			usage.window = info.ModelContextWindow
			ok = true
		}
	}
	return usage, ok
}
