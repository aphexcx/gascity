package worker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The records are those of Claude Code 2.1.358, without the fields that nobody reads.
const (
	endPrompt  = `{"type":"user","timestamp":"2026-12-30T08:02:30Z","isSidechain":false,"message":{"role":"user","content":"go on"}}`
	endAnswer  = `{"type":"assistant","timestamp":"2026-12-30T08:02:31Z","isSidechain":false,"message":{"model":"claude-opus-5-6","content":[{"type":"text","text":"Done."}]}}`
	endRefusal = `{"type":"assistant","timestamp":"2026-12-30T08:02:32Z","isSidechain":false,"isApiErrorMessage":true,"apiError":"prompt_too_long","error":"invalid_request","message":{"model":"<synthetic>","content":[{"type":"text","text":"Prompt is too long"}]}}`

	endRunShell   = `{"type":"assistant","timestamp":"2026-12-30T08:02:09Z","message":{"content":[{"type":"tool_use","id":"toolu_7","name":"Bash","input":{"command":"make test","description":"the whole suite","run_in_background":true}}]}}`
	endShellRuns  = `{"type":"user","timestamp":"2026-12-30T08:02:10Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_7","content":"Command running in background with ID: b69gk9v2e"}]},"toolUseResult":{"stdout":"","backgroundTaskId":"b69gk9v2e"}}`
	endShellEnds  = `{"type":"queue-operation","operation":"enqueue","timestamp":"2026-12-30T08:02:20Z","content":"<task-notification>\n<task-id>b69gk9v2e</task-id>\n<status>completed</status>\n</task-notification>"}`
	endShellStops = `{"type":"user","timestamp":"2026-12-30T08:02:21Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_8","content":"Successfully stopped task: b69gk9v2e (make test)"}]},"toolUseResult":{"message":"Successfully stopped task: b69gk9v2e (make test)","task_id":"b69gk9v2e","task_type":"local_bash","command":"make test"}}`

	endRunAgent     = `{"type":"assistant","timestamp":"2026-12-30T08:02:11Z","message":{"content":[{"type":"tool_use","id":"toolu_9","name":"Agent","input":{"description":"Long audit","prompt":"look"}}]}}`
	endAgentEnds    = `{"type":"queue-operation","operation":"enqueue","timestamp":"2026-12-30T08:02:22Z","content":"<task-notification>\n<task-id>a1</task-id>\n<status>completed</status>\n<result>one</result>\n</task-notification>"}`
	endAgentWaits   = `{"type":"queue-operation","operation":"enqueue","timestamp":"2026-12-30T08:02:23Z","content":"<task-notification>\n<task-id>a1</task-id>\n<status>completed</status>\n<summary>Agent \"Long audit\" is waiting on its own background work</summary>\n<note>This agent stopped with background work of its own still running.</note>\n<result>one</result>\n</task-notification>"}`
	endAgentTold    = `{"type":"attachment","timestamp":"2026-12-30T08:02:25Z","attachment":{"prompt":"<task-notification>\n<task-id>a1</task-id>\n<status>completed</status>\n<result>one</result>\n</task-notification>"}}`
	endAgentResumed = `{"type":"user","timestamp":"2026-12-30T08:02:24Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_10","content":"resumed"}]},"toolUseResult":{"success":true,"message":"Agent resumed","resumedAgentId":"a1"}}`
	endAgentAgain   = `{"type":"queue-operation","operation":"enqueue","timestamp":"2026-12-30T08:02:28Z","content":"<task-notification>\n<task-id>a1</task-id>\n<status>completed</status>\n<result>two</result>\n</task-notification>"}`
)

// endOf writes a transcript with these records and returns its path.
func endOf(t *testing.T, dir, id string, records ...string) string {
	t.Helper()
	path := filepath.Join(dir, id+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(records, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// agentNote is the note beside a transcript that ties agent a1 to the call that began it.
func agentNote(t *testing.T, transcript, text string) {
	t.Helper()
	dir := filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent-a1.meta.json"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (end ConversationEnd) running() []string {
	var names []string
	for _, task := range end.Running {
		names = append(names, task.Description+" since "+task.StartedAt.Format("15:04:05"))
	}
	return names
}

func TestReadConversationEnd(t *testing.T) {
	const (
		other     = `{"type":"assistant","timestamp":"2026-12-30T08:02:33Z","isSidechain":false,"isApiErrorMessage":true,"error":"server_error","message":{"model":"<synthetic>","content":[{"type":"text","text":"API Error: 500"}]}}`
		cost      = `{"type":"cost-state","message":"not a conversation entry"}`
		quote     = `{"type":"user","timestamp":"2026-12-30T08:02:34Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"{\"apiError\":\"prompt_too_long\"} Context limit reached · /compact or /clear to continue"}]},"toolUseResult":{"stdout":"\"apiError\":\"prompt_too_long\""}}`
		inAgent   = `{"type":"assistant","timestamp":"2026-12-30T08:02:35Z","isSidechain":true,"message":{"content":[{"type":"text","text":"found it"}]}}`
		toolFails = `{"type":"user","timestamp":"2026-12-30T08:02:11Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_8","content":"no"}]},"toolUseResult":"Error: no"}`
		suite     = "the whole suite since 08:02:10"
	)
	for name, tc := range map[string]struct {
		records []string
		full    bool
		running []string
	}{
		"the refusal comes last":                {records: []string{endPrompt, endAnswer, endPrompt, endRefusal}, full: true},
		"and notes that are no entries after":   {records: []string{endPrompt, endRefusal, cost}, full: true},
		"and an agent's own entries after":      {records: []string{endPrompt, endRefusal, inAgent}, full: true},
		"it was answered later":                 {records: []string{endPrompt, endRefusal, endPrompt, endAnswer}},
		"a later prompt waits for its answer":   {records: []string{endRefusal, endPrompt}},
		"the provider refused for another case": {records: []string{endPrompt, endRefusal, endPrompt, other}},
		"a tool printed such a record":          {records: []string{endPrompt, quote}},
		"nothing yet":                           {},

		"a command runs in the background": {records: []string{endRunShell, endShellRuns, toolFails, endRefusal}, full: true, running: []string{suite}},
		"the command has ended":            {records: []string{endRunShell, endShellRuns, endShellEnds, endRefusal}, full: true},
		"the session stopped the command":  {records: []string{endRunShell, endShellRuns, endShellStops, endRefusal}, full: true},

		"its end is on record first":               {records: []string{endShellEnds, endRunShell, endShellRuns, endRefusal}, full: true},
		"its end is even stamped before its start": {records: []string{strings.Replace(endShellEnds, "08:02:20", "08:02:09", 1), endRunShell, endShellRuns, endRefusal}, full: true},
		"it says something before its end":         {records: []string{endRunShell, endShellRuns, strings.Replace(endShellEnds, "completed", "running", 1), endRefusal}, full: true, running: []string{suite}},
		"one end names two commands": {
			records: []string{endRunShell, endShellRuns, strings.ReplaceAll(endShellRuns, "b69gk9v2e", "b2"), strings.Replace(endShellEnds, "<task-id>", "<task-id>b2</task-id>\\n<task-id>", 1), endRefusal},
			full:    true,
		},
		"another task's output names the command": {
			records: []string{endRunShell, endShellRuns, strings.Replace(endAgentEnds, "<result>", "<result><task-id>b69gk9v2e</task-id>", 1), endRefusal},
			full:    true, running: []string{suite},
		},

		"an agent runs":                                {records: []string{endRunAgent, endRefusal}, full: true, running: []string{"Long audit since 08:02:11"}},
		"the agent has ended":                          {records: []string{endRunAgent, endAgentEnds, endAgentTold, endRefusal}, full: true},
		"it waits on work of its own":                  {records: []string{endRunAgent, endAgentWaits, endRefusal}, full: true, running: []string{"Long audit since 08:02:11"}},
		"and has ended after that":                     {records: []string{endRunAgent, endAgentWaits, endAgentAgain, endRefusal}, full: true},
		"it was resumed":                               {records: []string{endRunAgent, endAgentEnds, endAgentTold, endAgentResumed, endRefusal}, full: true, running: []string{"Long audit since 08:02:24"}},
		"resumed before that is told":                  {records: []string{endRunAgent, endAgentEnds, endAgentResumed, endAgentTold, endRefusal}, full: true, running: []string{"Long audit since 08:02:24"}},
		"it has ended again":                           {records: []string{endRunAgent, endAgentEnds, endAgentResumed, endAgentAgain, endRefusal}, full: true},
		"resumed, and the first end is on record late": {records: []string{endRunAgent, endAgentResumed, endAgentEnds, endRefusal}, full: true, running: []string{"Long audit since 08:02:24"}},
		"the last end is on record early":              {records: []string{endRunAgent, endAgentAgain, endAgentEnds, endAgentResumed, endRefusal}, full: true},
		"it is only told at the turn":                  {records: []string{endRunAgent, endAgentTold, endRefusal}, full: true},
	} {
		t.Run(name, func(t *testing.T) {
			path := endOf(t, t.TempDir(), "first", tc.records...)
			agentNote(t, path, `{"toolUseId":"toolu_9"}`)
			end, err := ReadConversationEnd(path)
			if err != nil {
				t.Fatalf("ReadConversationEnd: %v", err)
			}
			if end.WindowFull != tc.full || end.ID != "first" {
				t.Errorf("WindowFull = %v of %q, want %v", end.WindowFull, end.ID, tc.full)
			}
			if tc.full && !end.At.Equal(time.Date(2026, 12, 30, 8, 2, 32, 0, time.UTC)) {
				t.Errorf("At = %s, want the refusal's time", end.At)
			}
			if got := end.running(); !slices.Equal(got, tc.running) {
				t.Errorf("Running = %q, want %q", got, tc.running)
			}
		})
	}

	if _, err := ReadConversationEnd(filepath.Join(t.TempDir(), "none.jsonl")); err == nil {
		t.Error("a transcript that is not there was read")
	}
	odd := `{"type":"user","timestamp":7}`
	for _, records := range [][]string{{odd, endRefusal}, {endRefusal, odd}} {
		if _, err := ReadConversationEnd(endOf(t, t.TempDir(), "odd", records...)); err == nil {
			t.Errorf("an entry that cannot be read was passed over in %q", records)
		}
	}
	path := endOf(t, t.TempDir(), "first", endRunAgent, endRefusal)
	agentNote(t, path, "{")
	if _, err := ReadConversationEnd(path); err == nil {
		t.Error("agents that cannot be read were passed over")
	}
}

// A /clear goes on in a new file under a new id, and gc is not told.
func TestReadConversationEndAfterAClear(t *testing.T) {
	const (
		meta    = `{"type":"user","timestamp":"2026-12-30T08:03:00Z","isMeta":true,"message":{"role":"user","content":"<local-command-caveat>The command below was run directly.</local-command-caveat>"}}`
		cleared = `{"type":"user","timestamp":"2026-12-30T08:03:00Z","message":{"role":"user","content":"<command-name>/clear</command-name>\n<command-message>clear</command-message>"}}`
		mode    = `{"type":"mode","mode":"normal"}`
	)
	later := func(record string) string { return strings.ReplaceAll(record, "T08:02:", "T08:04:") }
	earlier := func(record string) string { return strings.ReplaceAll(record, "T08:0", "T07:0") }
	for name, tc := range map[string]struct {
		first, second []string
		full          bool
		id            string
		running       []string
	}{
		"the new one goes on": {
			first: []string{endPrompt, endRefusal}, second: []string{mode, meta, cleared, later(endPrompt), later(endAnswer)}, id: "second",
		},
		"the new one is full too": {
			first: []string{endPrompt, endAnswer}, second: []string{mode, meta, cleared, later(endPrompt), later(endRefusal)}, full: true, id: "second",
		},
		"with a command that the new one started": {
			first: []string{endPrompt, endRefusal}, second: []string{meta, cleared, later(endRunShell), later(endShellRuns), later(endRefusal)}, full: true, id: "second",
			running: []string{"the whole suite since 08:04:10"},
		},
		"with one of the old one that ended since": {
			first: []string{endRunShell, endShellRuns, endRefusal}, second: []string{meta, cleared, later(endShellEnds), later(endRefusal)}, full: true, id: "second",
		},
		"with one of the old one that still runs": {
			first: []string{endRunShell, endShellRuns, endRefusal}, second: []string{meta, cleared, later(endRefusal)}, full: true, id: "second",
			running: []string{"the whole suite since 08:02:10"},
		},
		"another conversation of the folder is not its successor": {
			first: []string{endPrompt, endRefusal}, second: []string{mode, later(endPrompt), later(endAnswer)}, full: true, id: "first",
		},
		"nor is one that was cleared before": {
			first: []string{endPrompt, endRefusal}, second: []string{earlier(cleared), later(endAnswer)}, full: true, id: "first",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := endOf(t, dir, "first", tc.first...)
			endOf(t, dir, "second", tc.second...)
			end, err := ReadConversationEnd(path)
			if err != nil {
				t.Fatalf("ReadConversationEnd: %v", err)
			}
			if end.WindowFull != tc.full || end.ID != tc.id {
				t.Errorf("WindowFull = %v of %q, want %v of %q", end.WindowFull, end.ID, tc.full, tc.id)
			}
			if got := end.running(); !slices.Equal(got, tc.running) {
				t.Errorf("Running = %q, want %q", got, tc.running)
			}
		})
	}

	dir := t.TempDir()
	path := endOf(t, dir, "first", endPrompt, endRefusal)
	endOf(t, dir, "second", `{"type":"user","timest`)
	if _, err := ReadConversationEnd(path); err == nil {
		t.Error("a conversation of the folder that cannot be read was passed over")
	}
}
