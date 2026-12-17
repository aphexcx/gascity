package sessionlog

import (
	"encoding/json"
	"testing"
)

func TestAnsweredPromptRequiresResponseToThisTurn(t *testing.T) {
	prompt := &Entry{Type: "user", Message: json.RawMessage(`{"content":[{"type":"text","text":"held [marker]"}]}`)}
	response := &Entry{Type: "assistant", Message: json.RawMessage(`{"content":"OK"}`)}
	refused := &Entry{Type: "assistant", Raw: json.RawMessage(`{"isApiErrorMessage":true}`), Message: json.RawMessage(`{"content":"error"}`)}
	for _, tc := range []struct {
		name    string
		entries []*Entry
		want    bool
	}{
		{"prior response", []*Entry{response, prompt}, false},
		{"refused", []*Entry{prompt, refused}, false},
		{"unrelated", []*Entry{prompt, {Type: "user", Message: json.RawMessage(`{"content":"other"}`)}, response}, false},
		{"answered", []*Entry{prompt, response}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Session{Messages: tc.entries}
			if got := s.AnsweredPrompt("[marker]"); got != tc.want {
				t.Fatalf("answered = %v", got)
			}
		})
	}
}
