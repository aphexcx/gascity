package sessionlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// claudeClearCommand opens the first entry of a conversation that a /clear began.
const claudeClearCommand = "<command-name>/clear</command-name>"

// ReadIntactFileRecords is ReadFileRecords for a caller that acts on what is not in the
// file. A line that cannot be read is an error, and so is an end that is cut off.
func ReadIntactFileRecords(path string) ([]*Entry, error) {
	entries, diagnostics, err := parseFileDetailed(path)
	if err != nil {
		return nil, err
	}
	if diagnostics.MalformedLineCount != 0 || diagnostics.MalformedTail {
		return nil, fmt.Errorf("%s has %d lines that cannot be read", path, diagnostics.MalformedLineCount)
	}
	return entries, nil
}

// ClearedInto returns the transcripts in the folder of a Claude Code transcript whose
// conversations a /clear began at since or later, the oldest first. A /clear goes on in
// a new file under a new id. The old file gets no note of it, and the new one does not
// name the old. An error means that a file which may be one of them cannot be read.
func ClearedInto(transcript string, since time.Time) ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(transcript), "*.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("listing the folder of %s: %w", transcript, err)
	}
	began := make(map[string]time.Time)
	for _, path := range paths {
		if filepath.Clean(path) == filepath.Clean(transcript) {
			continue
		}
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) || err == nil && info.ModTime().Before(since) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("looking at %s: %w", path, err)
		}
		at, cleared, err := beganWithClear(path)
		if err != nil {
			return nil, fmt.Errorf("reading the start of %s: %w", path, err)
		}
		if cleared && !at.Before(since) {
			began[path] = at
		}
	}
	successors := make([]string, 0, len(began))
	for path := range began {
		successors = append(successors, path)
	}
	slices.SortFunc(successors, func(a, b string) int { return began[a].Compare(began[b]) })
	return successors, nil
}

// beganWithClear reads a transcript as far as its first entry of a conversation.
func beganWithClear(path string) (at time.Time, cleared bool, err error) {
	file, err := os.Open(path)
	if err != nil {
		return time.Time{}, false, err
	}
	defer func() { _ = file.Close() }() // read only
	records := json.NewDecoder(file)
	for {
		var record struct {
			Type      string    `json:"type"`
			Meta      bool      `json:"isMeta"`
			Timestamp time.Time `json:"timestamp"`
			Message   json.RawMessage
		}
		switch err := records.Decode(&record); {
		case errors.Is(err, io.EOF):
			return time.Time{}, false, nil
		case err != nil:
			return time.Time{}, false, err
		}
		if record.Meta || record.Type != "user" && record.Type != "assistant" {
			continue
		}
		var message struct {
			Content string `json:"content"`
		}
		// What a person writes as more than text comes in blocks, and a command does not.
		cleared := json.Unmarshal(record.Message, &message) == nil && strings.HasPrefix(message.Content, claudeClearCommand)
		return record.Timestamp, cleared, nil
	}
}
