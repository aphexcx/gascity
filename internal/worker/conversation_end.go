package worker

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/sessionlog"
)

// claudePromptTooLong is what Claude Code notes on the answer that it writes itself
// when the model's API refuses a prompt that no longer fits the context window.
const claudePromptTooLong = "prompt_too_long"

// claudeAgentWaits ends the summary of a notification that says "completed" of an agent
// whose own background work still runs. The agent goes on by itself when that is done, and
// only a later notification without these words is its end.
const claudeAgentWaits = "is waiting on its own background work"

// ConversationEnd is how a conversation stands by the provider's own record of it.
type ConversationEnd struct {
	// ID is the conversation's. It is not that of the transcript that was asked for
	// when the session has gone on under another id since, after a /clear.
	ID string
	// WindowFull means that its last entry is the provider's note that the prompt no
	// longer fits the context window. It is a field of the record, so no text that
	// the session reads, prints or is sent can set it.
	WindowFull bool
	// At is when that last entry was written.
	At time.Time
	// Running are the background agents and shell commands whose last start has no end
	// after it on record. One that died with an earlier process of the session stays
	// among them for ever. A Monitor only watches, and is not among them.
	Running []InFlightSubagent
}

// ReadConversationEnd reads how the conversation of a transcript stands, and goes on to
// those that a /clear has begun since. gc is not told of a /clear, and when sessions
// share a folder nothing says whose it was: then the end can be another session's, so a
// caller needs a sign from the session itself beside it. An error means that the record
// says nothing.
func ReadConversationEnd(transcript string) (ConversationEnd, error) {
	reading := conversationReading{
		commands: make(map[string]InFlightSubagent), agents: make(map[string]InFlightSubagent), ends: make(map[string]time.Time),
		names: make(map[string]string), queued: make(map[string]bool),
	}
	if err := reading.read(transcript); err != nil {
		return ConversationEnd{}, err
	}
	if !reading.end.At.IsZero() {
		successors, err := sessionlog.ClearedInto(transcript, reading.end.At)
		if err != nil {
			return ConversationEnd{}, err
		}
		for _, successor := range successors {
			if err := reading.read(successor); err != nil {
				return ConversationEnd{}, err
			}
		}
	}
	end := reading.end
	for id, command := range reading.commands {
		if _, ended := reading.ends[id]; !ended {
			end.Running = append(end.Running, command)
		}
	}
	for id, agent := range reading.agents {
		if ended := reading.ends[id]; !ended.After(agent.StartedAt) {
			end.Running = append(end.Running, agent)
		}
	}
	slices.SortFunc(end.Running, func(a, b InFlightSubagent) int { return a.StartedAt.Compare(b.StartedAt) })
	return end, nil
}

// conversationReading is what the records read so far add up to.
//
// Their order in the file is not that of the events: Claude Code writes the notification
// of an end at once, and the start that came before it some lines later. A command starts
// once, so any end is its end. An agent can be resumed after its end, and there the later
// of the two counts.
type conversationReading struct {
	end      ConversationEnd
	commands map[string]InFlightSubagent // by task ID
	agents   map[string]InFlightSubagent // by task ID, with the last start
	ends     map[string]time.Time        // by task ID, the last one
	names    map[string]string           // tool use ID, and agent ID, to what it is for
	queued   map[string]bool             // the notifications that were queued
}

func (r *conversationReading) read(transcript string) error {
	var adapter SessionLogAdapter
	mappings, err := adapter.AgentMappings(transcript)
	if err != nil {
		return err
	}
	agents := make(map[string]string) // tool use ID → agent ID
	for _, mapping := range mappings {
		agents[strings.TrimSpace(mapping.ParentToolUseID)] = strings.TrimSpace(mapping.AgentID)
	}
	records, err := sessionlog.ReadIntactFileRecords(transcript)
	if err != nil {
		return err
	}
	r.end.ID = strings.TrimSuffix(filepath.Base(transcript), filepath.Ext(transcript))
	for _, raw := range rawMessagesFromEntries(records) {
		if err := r.take(raw, agents); err != nil {
			return fmt.Errorf("reading a record of %s: %w", transcript, err)
		}
	}
	return nil
}

func (r *conversationReading) take(raw json.RawMessage, agents map[string]string) error {
	var record struct {
		Type       string          `json:"type"`
		Timestamp  time.Time       `json:"timestamp"`
		Operation  string          `json:"operation"`
		Content    json.RawMessage `json:"content"`
		Attachment json.RawMessage `json:"attachment"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		return err
	}
	switch record.Type {
	case "user", "assistant":
		return r.takeEntry(raw, agents)
	case "queue-operation":
		var text string
		if record.Operation == "enqueue" && json.Unmarshal(record.Content, &text) == nil {
			r.takeNotification(text, record.Timestamp)
			r.queued[text] = true
		}
	case "attachment":
		// The notification of an end is queued first and shown to the session later. In
		// between the session may have resumed the agent, and then it is old news.
		var shown struct {
			Prompt string `json:"prompt"`
		}
		if json.Unmarshal(record.Attachment, &shown) == nil && !r.queued[shown.Prompt] {
			r.takeNotification(shown.Prompt, record.Timestamp)
		}
	}
	return nil
}

// takeNotification takes the end of every task that a notification names. The names stand
// before the status, and what a task has printed after it.
func (r *conversationReading) takeNotification(text string, at time.Time) {
	_, status := taskNotificationText(text)
	if !terminalTaskStatus(status) || strings.HasSuffix(xmlTagValue(text, "summary"), claudeAgentWaits) {
		return
	}
	head, _, _ := strings.Cut(text, "<status>")
	for _, part := range strings.Split(head, "<task-id>")[1:] {
		id, _, _ := strings.Cut(part, "</task-id>")
		r.ended(strings.TrimSpace(id), at)
	}
}

func (r *conversationReading) ended(id string, at time.Time) {
	if last, ok := r.ends[id]; !ok || at.After(last) {
		r.ends[id] = at
	}
}

func (r *conversationReading) takeEntry(raw json.RawMessage, agents map[string]string) error {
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
		return err
	}
	if !entry.Sidechain {
		r.end.WindowFull, r.end.At = entry.APIError == claudePromptTooLong, entry.Timestamp
	}
	agentStarts := func(id, name string) {
		r.names[id] = name
		if !entry.Timestamp.Before(r.agents[id].StartedAt) {
			r.agents[id] = InFlightSubagent{AgentID: id, Description: name, StartedAt: entry.Timestamp}
		}
	}
	var blocks []struct {
		rawSubagentToolUse
		ToolUseID string `json:"tool_use_id"`
	}
	_ = json.Unmarshal(entry.Message.Content, &blocks) // a plain text has no blocks
	var call string
	for _, block := range blocks {
		call = firstNonEmptyString(call, block.ToolUseID)
		if block.Type != "tool_use" {
			continue
		}
		if background, name := backgroundTaskInput(block.Input); block.Name == "Agent" && background && agents[block.ID] != "" {
			agentStarts(agents[block.ID], name)
		}
		r.names[block.ID] = shellCommandName(block.Input)
	}
	var result struct {
		BackgroundTaskID string `json:"backgroundTaskId"`
		ResumedAgentID   string `json:"resumedAgentId"`
		TaskID           string `json:"task_id"` // of a task that the session stopped itself, which no notification tells
	}
	_ = json.Unmarshal(entry.ToolUseResult, &result) // a failed tool's result is a text
	switch {
	case result.BackgroundTaskID != "":
		r.commands[result.BackgroundTaskID] = InFlightSubagent{AgentID: result.BackgroundTaskID, Description: r.names[call], StartedAt: entry.Timestamp}
	case result.ResumedAgentID != "":
		agentStarts(result.ResumedAgentID, r.names[result.ResumedAgentID])
	case result.TaskID != "":
		r.ended(result.TaskID, entry.Timestamp)
	}
	return nil
}

func shellCommandName(raw json.RawMessage) string {
	var input struct {
		Description string `json:"description"`
		Command     string `json:"command"`
	}
	if json.Unmarshal(raw, &input) != nil {
		return ""
	}
	return firstNonEmptyString(strings.TrimSpace(input.Description), strings.TrimSpace(input.Command))
}
