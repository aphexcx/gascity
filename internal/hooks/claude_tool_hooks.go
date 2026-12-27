package hooks

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"

	"github.com/gastownhall/gascity/internal/overlay"
)

// claudeToolHooks reads gc's own tool hooks: for each event the entry that
// stands in a Claude settings file while [ClaudeToolHooks] is asked for.
var claudeToolHooks = sync.OnceValues(func() (map[string]map[string]any, error) {
	data, err := readEmbedded("config/claude-tool-hooks.json")
	if err != nil {
		return nil, err
	}
	var file struct {
		Hooks map[string][]map[string]any `json:"hooks"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parsing the Claude tool hooks: %w", err)
	}
	entries := map[string]map[string]any{}
	for event, list := range file.Hooks {
		if len(list) != 1 || claudeEntryHook(list[0]) == nil {
			return nil, fmt.Errorf("the Claude tool hooks need one entry with one hook for %s", event)
		}
		entries[event] = list[0]
	}
	return entries, nil
})

// claudeEntryHook is the hook of an entry that holds one, else nil.
func claudeEntryHook(entry map[string]any) map[string]any {
	list, _ := entry["hooks"].([]any)
	if len(list) != 1 {
		return nil
	}
	hook, _ := list[0].(map[string]any)
	return hook
}

// sameClaudeEntry reports whether two entries differ in their hooks at most.
func sameClaudeEntry(a, b map[string]any) bool {
	a, b = maps.Clone(a), maps.Clone(b)
	delete(a, "hooks")
	delete(b, "hooks")
	return reflect.DeepEqual(a, b)
}

// withClaudeToolHooks adds gc's tool hooks to settings that hold none of them.
// They get entries of their own, beside whatever a person has for the events.
func withClaudeToolHooks(data []byte) ([]byte, error) {
	own, err := claudeToolHooks()
	if err != nil {
		return nil, err
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("adding the Claude tool hooks: %w", err)
	}
	events, ok := root["hooks"].(map[string]any)
	if !ok {
		events = map[string]any{}
		root["hooks"] = events
	}
	for event, entry := range own {
		entries, _ := events[event].([]any)
		events[event] = append(entries, entry)
	}
	return overlay.MarshalCanonicalJSON(root)
}

// withoutClaudeToolHooks takes gc's tool hooks out of settings, and what held
// nothing else with them, and reports whether there was one. A hook is gc's own
// only as gc writes it: one with another timeout or any other field changed, or in
// an entry with another matcher, is a person's and stays, as does whatever else a
// person wrote for the same events. Settings without a hook of gc's own, and what is
// no settings file at all, come back byte for byte.
func withoutClaudeToolHooks(data []byte) (out []byte, removed bool, err error) {
	own, err := claudeToolHooks()
	if err != nil {
		return nil, false, err
	}
	var root map[string]any
	if json.Unmarshal(data, &root) != nil {
		return data, false, nil
	}
	events, _ := root["hooks"].(map[string]any)
	for event, entry := range own {
		ownHook := claudeEntryHook(entry)
		entries, _ := events[event].([]any)
		var kept []any
		for _, e := range entries {
			fields, _ := e.(map[string]any)
			list, _ := fields["hooks"].([]any)
			rest := slices.DeleteFunc(slices.Clone(list), func(hook any) bool {
				return reflect.DeepEqual(hook, any(ownHook))
			})
			if len(rest) == len(list) || !sameClaudeEntry(fields, entry) {
				kept = append(kept, e)
				continue
			}
			removed = true
			if len(rest) > 0 {
				fields["hooks"] = rest
				kept = append(kept, e)
			}
		}
		if len(entries) > 0 && len(kept) == 0 {
			delete(events, event)
		} else if len(entries) > 0 {
			events[event] = kept
		}
	}
	if !removed {
		return data, false, nil
	}
	out, err = overlay.MarshalCanonicalJSON(root)
	return out, true, err
}
