package sessionlog

import (
	"encoding/json"
	"strings"
)

// AnsweredPrompt reports whether the active branch contains a model response
// to the user prompt identified by marker. A terminal submission or a synthetic
// assistant entry carrying a provider error is insufficient.
func (s *Session) AnsweredPrompt(marker string) bool {
	if marker == "" || s == nil {
		return false
	}
	matched := false
	for _, e := range s.Messages {
		switch e.Type {
		case "user":
			matched = strings.Contains(e.TextContent(), marker)
			for _, block := range e.ContentBlocks() {
				if block.Type == "text" && strings.Contains(block.Text, marker) {
					matched = true
				}
			}
		case "assistant":
			if !matched {
				continue
			}
			var record struct {
				APIError bool   `json:"isApiErrorMessage"`
				Error    string `json:"error"`
			}
			var message struct {
				Model string `json:"model"`
			}
			if len(e.Raw) > 0 && json.Unmarshal(e.Raw, &record) != nil || json.Unmarshal(e.Message, &message) != nil {
				return false
			}
			return !record.APIError && record.Error == "" && message.Model != "<synthetic>" &&
				(e.TextContent() != "" || len(e.ContentBlocks()) > 0)
		}
	}
	return false
}
