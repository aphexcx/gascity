package worker

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"
)

// The records are those of Claude Code 2.1.358, without the fields that nobody reads.
func TestReadConversationEnd(t *testing.T) {
	const (
		prompt  = `{"type":"user","timestamp":"2026-12-30T08:02:30Z","isSidechain":false,"message":{"role":"user","content":"go on"}}`
		answer  = `{"type":"assistant","timestamp":"2026-12-30T08:02:31Z","isSidechain":false,"message":{"model":"claude-opus-5-6","content":[{"type":"text","text":"Done."}]}}`
		refusal = `{"type":"assistant","timestamp":"2026-12-30T08:02:32Z","isSidechain":false,"isApiErrorMessage":true,"apiError":"prompt_too_long","error":"invalid_request","message":{"model":"<synthetic>","content":[{"type":"text","text":"Prompt is too long"}]}}`
		other   = `{"type":"assistant","timestamp":"2026-12-30T08:02:33Z","isSidechain":false,"isApiErrorMessage":true,"error":"server_error","message":{"model":"<synthetic>","content":[{"type":"text","text":"API Error: 500"}]}}`
		cost    = `{"type":"cost-state","message":"not a conversation entry"}`
		quote   = `{"type":"user","timestamp":"2026-12-30T08:02:34Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"{\"apiError\":\"prompt_too_long\"} Context limit reached · /compact or /clear to continue"}]},"toolUseResult":{"stdout":"\"apiError\":\"prompt_too_long\""}}`
		inAgent = `{"type":"assistant","timestamp":"2026-12-30T08:02:35Z","isSidechain":true,"message":{"content":[{"type":"text","text":"found it"}]}}`

		runShell  = `{"type":"assistant","timestamp":"2026-12-30T08:02:09Z","message":{"content":[{"type":"tool_use","id":"toolu_7","name":"Bash","input":{"command":"make test","description":"the whole suite","run_in_background":true}}]}}`
		shellRuns = `{"type":"user","timestamp":"2026-12-30T08:02:10Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_7","content":"Command running in background with ID: b69gk9v2e"}]},"toolUseResult":{"stdout":"","backgroundTaskId":"b69gk9v2e"}}`
		shellEnds = `{"type":"queue-operation","operation":"enqueue","timestamp":"2026-12-30T08:02:20Z","content":"<task-notification>\n<task-id>b69gk9v2e</task-id>\n<status>completed</status>\n</task-notification>"}`
		toolFails = `{"type":"user","timestamp":"2026-12-30T08:02:11Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_8","content":"no"}]},"toolUseResult":"Error: no"}`
	)
	for name, tc := range map[string]struct {
		records []string
		full    bool
		running []string
	}{
		"the refusal comes last":                {records: []string{prompt, answer, prompt, refusal}, full: true},
		"and notes that are no entries after":   {records: []string{prompt, refusal, cost}, full: true},
		"and an agent's own entries after":      {records: []string{prompt, refusal, inAgent}, full: true},
		"it was answered later":                 {records: []string{prompt, refusal, prompt, answer}},
		"a later prompt waits for its answer":   {records: []string{refusal, prompt}},
		"the provider refused for another case": {records: []string{prompt, refusal, prompt, other}},
		"a tool printed such a record":          {records: []string{prompt, quote}},
		"nothing yet":                           {},
		"a command runs in the background":      {records: []string{runShell, shellRuns, toolFails, prompt, refusal}, full: true, running: []string{"the whole suite"}},
		"the command has ended":                 {records: []string{runShell, shellRuns, shellEnds, prompt, refusal}, full: true},
	} {
		t.Run(name, func(t *testing.T) {
			var raw []json.RawMessage
			for _, record := range tc.records {
				raw = append(raw, json.RawMessage(record))
			}
			end, err := ReadConversationEnd(context.Background(), fakeSubagentGuardTranscript{raw: raw})
			if err != nil {
				t.Fatalf("ReadConversationEnd: %v", err)
			}
			if end.WindowFull != tc.full {
				t.Errorf("WindowFull = %v, want %v", end.WindowFull, tc.full)
			}
			if tc.full && !end.At.Equal(time.Date(2026, 12, 30, 8, 2, 32, 0, time.UTC)) {
				t.Errorf("At = %s, want the refusal's time", end.At)
			}
			var running []string
			for _, task := range end.Running {
				running = append(running, task.Description)
				if task.StartedAt.IsZero() {
					t.Errorf("%+v has no start", task)
				}
			}
			if !slices.Equal(running, tc.running) {
				t.Errorf("Running = %q, want %q", running, tc.running)
			}
		})
	}

	agents := fakeSubagentGuardTranscript{
		mappings: []AgentMapping{{AgentID: "a1", ParentToolUseID: "toolu_9"}},
		raw:      []json.RawMessage{json.RawMessage(`{"type":"assistant","timestamp":"2026-12-30T08:02:09Z","message":{"content":[{"type":"tool_use","id":"toolu_9","name":"Agent","input":{"description":"Long audit"}}]}}`)},
	}
	if end, err := ReadConversationEnd(context.Background(), agents); err != nil || len(end.Running) != 1 || end.Running[0].Description != "Long audit" {
		t.Errorf("with a background agent: %+v, %v", end, err)
	}
	unread := errors.New("permission denied")
	if _, err := ReadConversationEnd(context.Background(), fakeSubagentGuardTranscript{err: unread}); !errors.Is(err, unread) {
		t.Errorf("err = %v, want the read's own", err)
	}
	if _, err := ReadConversationEnd(context.Background(), fakeSubagentGuardTranscript{raw: []json.RawMessage{json.RawMessage(`{"type":"user","timestamp":7}`)}}); err == nil {
		t.Error("an entry that cannot be read was passed over")
	}
}
