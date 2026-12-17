package sessionlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// LastAnsweredTurn returns zero for a readable transcript with no answer.
// A read or parse failure cannot establish that the session never answered.
func LastAnsweredTurn(provider, path string) (time.Time, error) {
	if !strings.Contains(ProviderFamily(provider), "claude") {
		s, err := ReadProviderFile(provider, path, 0)
		if err != nil {
			return time.Time{}, err
		}
		if s.Diagnostics.MalformedLineCount != 0 {
			return time.Time{}, errors.New("incomplete transcript")
		}
		for i := len(s.Messages) - 1; i >= 0; i-- {
			if e := s.Messages[i]; e.Type == "assistant" {
				if e.Timestamp.IsZero() {
					return time.Time{}, errors.New("assistant timestamp missing")
				}
				return e.Timestamp, nil
			}
		}
		return time.Time{}, nil
	}

	return lastClaudeAnswer(path)
}

func lastClaudeAnswer(path string) (time.Time, error) {
	// Stream Claude rows one at a time. A long conversation can
	// contain large tool outputs, and a refusal can follow a compaction.
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = f.Close() }() // read-only transcript
	var last time.Time
	dec := json.NewDecoder(f)
	for {
		var row struct {
			Type      string          `json:"type"`
			Timestamp string          `json:"timestamp"`
			APIError  bool            `json:"isApiErrorMessage"`
			Message   json.RawMessage `json:"message"`
		}
		if err := dec.Decode(&row); errors.Is(err, io.EOF) {
			return last, nil
		} else if err != nil {
			return time.Time{}, fmt.Errorf("reading transcript row: %w", err)
		}
		if row.Type != "assistant" || row.APIError {
			continue
		}
		var message struct {
			Model string `json:"model"`
		}
		if len(row.Message) != 0 {
			if err := json.Unmarshal(row.Message, &message); err != nil {
				return time.Time{}, fmt.Errorf("reading assistant message: %w", err)
			}
		}
		if message.Model == "<synthetic>" {
			continue
		}
		last, err = time.Parse(time.RFC3339Nano, row.Timestamp)
		if err != nil {
			return time.Time{}, fmt.Errorf("reading assistant timestamp: %w", err)
		}
	}
}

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
