package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// claudePromptTooLong is what Claude Code notes on the answer that it writes itself
// when the model's API refuses a prompt that no longer fits the context window.
const claudePromptTooLong = "prompt_too_long"

// ConversationEnd is how a conversation stands by the provider's own record of it.
type ConversationEnd struct {
	// WindowFull means that its last entry is the provider's note that the prompt no
	// longer fits the context window. It is a field of the record, so no text that
	// the session reads, prints or is sent can set it.
	WindowFull bool
	// At is when that last entry was written.
	At time.Time
	// Running are the background agents and shell commands with no end on record. One
	// that died with an earlier process of the session stays among them for ever.
	Running []InFlightSubagent
}

// ReadConversationEnd reads how a session's conversation stands. An error means that
// its record says nothing.
func ReadConversationEnd(ctx context.Context, transcript subagentGuardTranscript) (ConversationEnd, error) {
	running, err := InFlightBackgroundSubagents(ctx, transcript)
	if err != nil {
		return ConversationEnd{}, err
	}
	records, err := transcript.TranscriptRecords(ctx)
	if err != nil {
		return ConversationEnd{}, err
	}
	end := ConversationEnd{Running: running}
	_, ended := parseSubagentGuardTranscript(records)
	commands := make(map[string]string) // tool use ID → what the command is for
	for _, raw := range records {
		var kind struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &kind); err != nil {
			return ConversationEnd{}, fmt.Errorf("reading a transcript record: %w", err)
		}
		if kind.Type != "user" && kind.Type != "assistant" {
			continue
		}
		var entry struct {
			Timestamp     time.Time       `json:"timestamp"`
			Sidechain     bool            `json:"isSidechain"`
			APIError      string          `json:"apiError"`
			ToolUseResult json.RawMessage `json:"toolUseResult"`
			Message       struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(raw, &entry); err != nil {
			return ConversationEnd{}, fmt.Errorf("reading a transcript record: %w", err)
		}
		if !entry.Sidechain {
			end.WindowFull, end.At = entry.APIError == claudePromptTooLong, entry.Timestamp
		}
		var blocks []struct {
			rawSubagentToolUse
			ToolUseID string `json:"tool_use_id"`
		}
		_ = json.Unmarshal(entry.Message.Content, &blocks) // a plain text has no blocks
		var result struct {
			BackgroundTaskID string `json:"backgroundTaskId"`
		}
		_ = json.Unmarshal(entry.ToolUseResult, &result) // a failed tool's result is a text
		command := InFlightSubagent{AgentID: result.BackgroundTaskID, StartedAt: entry.Timestamp}
		for _, block := range blocks {
			if block.Type == "tool_use" {
				commands[block.ID] = backgroundCommandName(block.Input)
			}
			command.Description = firstNonEmptyString(command.Description, commands[block.ToolUseID])
		}
		if command.AgentID != "" && !ended[command.AgentID] {
			end.Running = append(end.Running, command)
		}
	}
	return end, nil
}

func backgroundCommandName(raw json.RawMessage) string {
	var input struct {
		Description string `json:"description"`
		Command     string `json:"command"`
	}
	if json.Unmarshal(raw, &input) != nil {
		return ""
	}
	return firstNonEmptyString(strings.TrimSpace(input.Description), strings.TrimSpace(input.Command))
}
