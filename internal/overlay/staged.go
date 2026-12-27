package overlay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/pathutil"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// stagedDir is the folder beside a settings file that holds its record. Git leaves it
// alone, and no copy of a layer takes one along.
const stagedDir = ".gc-staged"

const stagedHeader = "# The sums of the hooks gc put into the settings file. A staging takes no other hook out."

// stagedRecord says which hooks of a work folder's settings file are gc's. The file
// holds a person's too, and does not tell them apart by itself.
//
// A hook the record does not name is of unknown hand and stays. So where there is no
// record, or a broken one, a staging takes out nothing but what it puts back.
type stagedRecord struct {
	sums map[string]bool // see eachHook
	// city is the city whose session the folder is staged for, or "" if that is not known.
	city string
	// wrapBareHooks is WrapsBareHooks of the settings file.
	wrapBareHooks bool
}

func stagedRecordPath(settings string) string {
	return filepath.Join(filepath.Dir(settings), stagedDir, filepath.Base(settings)+".sums")
}

// readStagedRecord returns the record of the settings file, without sums if it has none.
func readStagedRecord(files fsys.FS, settings, city string, wrapBareHooks bool) *stagedRecord {
	record := &stagedRecord{sums: make(map[string]bool), city: city, wrapBareHooks: wrapBareHooks}
	data, err := files.ReadFile(stagedRecordPath(settings))
	if err != nil {
		return record
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" && line != stagedHeader {
			record.sums[line] = true
		}
	}
	return record
}

// note brings the record to what the settings file holds after a layer went in: of the
// hooks it named those that are still there, and the layer's.
func (r *stagedRecord) note(files fsys.FS, settings string, layer, now []byte) error {
	ofLayer, next := make(map[string]bool), make(map[string]bool)
	for _, sum := range r.names(layer) {
		ofLayer[sum] = true
	}
	for _, sum := range r.names(now) {
		if r.sums[sum] || ofLayer[sum] {
			next[sum] = true
		}
	}
	return r.write(files, settings, next)
}

// RenameStagedHooks tells the record of a settings file that an install has changed the
// words of hooks in it, or the next staging would take gc's own for a person's. before
// and after are the file with the old words and the new, hook for hook.
func RenameStagedHooks(files fsys.FS, settings, city string, before, after []byte) error {
	record := readStagedRecord(files, settings, city, false)
	was, is, next := record.names(before), record.names(after), make(map[string]bool)
	for i := range min(len(was), len(is)) {
		if record.sums[was[i]] {
			next[is[i]] = true
		}
	}
	return record.write(files, settings, next)
}

// write puts these sums into the record beside the settings file, for its owner alone.
func (r *stagedRecord) write(files fsys.FS, settings string, sums map[string]bool) error {
	if maps.Equal(sums, r.sums) {
		return nil
	}
	path := stagedRecordPath(settings)
	if err := files.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// The pattern covers this file too.
	if err := fsys.WriteFileIfChangedAtomic(files, filepath.Join(filepath.Dir(path), ".gitignore"), []byte("*\n"), 0o644); err != nil {
		return err
	}
	lines := append([]string{stagedHeader}, slices.Sorted(maps.Keys(sums))...)
	return fsys.WriteFileAtomic(files, path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// names returns the sum of every hook of a settings file, event by event in their order.
func (r *stagedRecord) names(settings []byte) []string {
	var doc map[string]any
	if json.Unmarshal(settings, &doc) != nil {
		return nil // no settings, no hooks
	}
	var sums []string
	events := toMapStringAny(doc["hooks"])
	for _, event := range slices.Sorted(maps.Keys(events)) {
		entries, _ := toSliceAny(events[event])
		for _, entry := range entries {
			r.eachHook(event, entry, func(sum string, _ any) { sums = append(sums, sum) })
		}
	}
	return sums
}

// eachHook calls visit for every hook of an entry with the sum that names it in the
// record: a sum, because a command can hold a secret. An entry that wraps no hooks is a
// hook itself. The event and the wrapper's own fields count.
//
// A call of gc's own is named by what it calls. However a release leads up to the call,
// and whether or not an install has bound it to the city, it is the same hook.
func (r *stagedRecord) eachHook(event string, entry any, visit func(sum string, hook any)) {
	if r.wrapBareHooks {
		entry = normalizeHookEntry(entry)
	}
	around := toMapStringAny(entry)
	hooks, wraps := toSliceAny(around["hooks"])
	if wraps {
		around = maps.Clone(around)
		delete(around, "hooks")
	} else {
		around, hooks = nil, []any{entry}
	}
	for _, hook := range hooks {
		named := hook
		if call, ok := r.gcCall(hook); ok {
			fields := maps.Clone(toMapStringAny(hook))
			fields["command"] = "gc " + call
			named = fields
		}
		// This cannot fail for what was parsed from JSON.
		canon, _ := MarshalCanonicalJSON([]any{event, around, named})
		sum := sha256.Sum256(canon)
		visit(hex.EncodeToString(sum[:]), hook)
	}
}

func (r *stagedRecord) gcCall(hook any) (string, bool) {
	fields := toMapStringAny(hook)
	if kind, ok := fields["type"]; ok && kind != "command" {
		return "", false
	}
	command, _ := fields["command"].(string)
	return GCCall(command, r.city)
}

// kept hides an entry from the merge of a staging: it has no identity, so nothing
// takes its place.
type kept struct{ entry any }

// merge puts a layer's entries of one event among those of a work folder's file. Under
// a matcher the layer has, its entries take the place of all the hooks that are gc's,
// however many come and go. A hook that is not gc's stays in its entry.
//
// One that is equal to a hook of the layer counts as gc's: a gc that kept no record yet
// may have put it there. A call of gc's own to which a person has given a field, a
// timeout for one, is theirs and stands for the layer's.
func (r *stagedRecord) merge(event string, base, layer []any) []any {
	under, ofLayer := make(map[string]bool), make(map[string]bool)
	for _, entry := range layer {
		if key, ok := hookEntryKey(entry); ok {
			under[key] = true
		}
		r.eachHook(event, entry, func(sum string, _ any) { ofLayer[sum] = true })
	}

	type call struct{ matcher, arguments string }
	made := make(map[call]bool) // by a hook that stays
	lower := slices.Clone(base)
	for i, entry := range base {
		matcher, ok := entryMatcher(entry)
		if !ok || !under[matcher] {
			continue
		}
		stays := r.hooksLeft(event, entry, func(sum string, hook any) bool {
			if r.sums[sum] || ofLayer[sum] {
				return false
			}
			if arguments, ok := r.gcCall(hook); ok {
				made[call{matcher, arguments}] = true
			}
			return true
		})
		if stays != nil {
			lower[i] = kept{stays}
		}
	}

	var needed []any
	place := make(map[string]bool) // the matchers of what is left of the layer
	for _, entry := range layer {
		if matcher, ok := entryMatcher(entry); ok && len(made) > 0 {
			entry = r.hooksLeft(event, entry, func(_ string, hook any) bool {
				arguments, ok := r.gcCall(hook)
				return !ok || !made[call{matcher, arguments}]
			})
			if entry == nil {
				continue
			}
		}
		if matcher, ok := entryMatcher(entry); ok {
			place[matcher] = true
		}
		needed = append(needed, entry)
	}

	// The first of gc's entries of a matcher is the place of the layer's.
	lower = slices.DeleteFunc(lower, func(entry any) bool {
		matcher, ok := entryMatcher(entry)
		if !ok || !under[matcher] {
			return false
		}
		free := place[matcher]
		place[matcher] = false
		return !free
	})
	merged := mergeHookArray(lower, needed)
	for i, entry := range merged {
		if hidden, ok := entry.(kept); ok {
			merged[i] = hidden.entry
		}
	}
	return merged
}

// hooksLeft returns the entry with those of its hooks that stay, or nil if none does.
func (r *stagedRecord) hooksLeft(event string, entry any, stays func(sum string, hook any) bool) any {
	var left []any
	r.eachHook(event, entry, func(sum string, hook any) {
		if stays(sum, hook) {
			left = append(left, hook)
		}
	})
	wrapper := toMapStringAny(entry)
	all, wraps := toSliceAny(wrapper["hooks"])
	switch {
	case len(left) == 0:
		return nil
	case !wraps || len(left) == len(all):
		return entry
	}
	wrapper = maps.Clone(wrapper)
	wrapper["hooks"] = left
	return wrapper
}

func entryMatcher(entry any) (string, bool) {
	matcher, ok := toMapStringAny(entry)["matcher"].(string)
	return matcher, ok
}

// gcLaunch is what gc writes before a call of its own in the hook files of Claude, Codex
// and Gemini, or has written: the folders it adds to PATH, the check of GC_BIN, its two
// variables and the program.
var gcLaunch = regexp.MustCompile(`^(?:export PATH="(?:\$HOME/go/bin:\$HOME/\.local/bin:\$PATH|\$PATH:\$HOME/go/bin:\$HOME/\.local/bin)" && )?` +
	`(?:\{ \[ -x "\$\{GC_BIN:-\}" \] \|\| unset GC_BIN; \} && )?` +
	`(?:GC_MANAGED_SESSION_HOOK=1 )?(?:GC_HOOK_EVENT_NAME=\w+ )?` +
	`(?:gc|"\$\{GC_BIN:-gc\}") `)

// gcPromptLimit is the time limit gc puts around the calls of its prompt hooks.
const gcPromptLimit = `hook run --timeout 15s --timeout-exit-code 0 -- `

// GCCall returns the arguments of the call of gc that a hook command begins with, if
// gc's own words lead up to it. Two commands with the same arguments make the same call,
// however each finds the program, and with the time limit of the prompt hooks or without.
//
// A --city that names city says what goes without saying in a session of that city, and
// is left out. Any other is part of the arguments, and so is every --city when city is
// "". So is all that follows the call.
func GCCall(command, city string) (string, bool) {
	launch := gcLaunch.FindString(command)
	if launch == "" {
		return "", false
	}
	call := command[len(launch):]
	if words := shellquote.Split(call); city != "" && len(words) > 2 && words[0] == "--city" && pathutil.SamePath(words[1], city) {
		call = strings.TrimPrefix(call, "--city "+shellquote.Quote(words[1])+" ")
	}
	return strings.TrimPrefix(call, gcPromptLimit), true
}
