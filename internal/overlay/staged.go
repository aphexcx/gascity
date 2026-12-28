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
// A hook the record does not name is of unknown hand and stays, also when a layer brings
// the same one: then it stands for the layer's and does not become gc's. So where there
// is no record, or a broken one, a staging takes out nothing but a line that gc wrote
// itself, see gcs.
type stagedRecord struct {
	sums map[string]int // see eachHook → how many of the hooks with this sum are gc's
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
	record := &stagedRecord{sums: make(map[string]int), city: city, wrapBareHooks: wrapBareHooks}
	data, err := files.ReadFile(stagedRecordPath(settings))
	if err != nil {
		return record
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" && line != stagedHeader {
			record.sums[line]++
		}
	}
	return record
}

// note brings the record to what the settings file holds now that a layer went in: every
// hook but those that stood there before and were not gc's.
func (r *stagedRecord) note(files fsys.FS, settings string, layer, before, now []byte) error {
	next := make(map[string]int)
	r.eachHookOf(now, func(sum string, _ any) { next[sum]++ })
	isGCs := r.gcs(r.names(layer))
	r.eachHookOf(before, func(sum string, hook any) {
		if !isGCs(sum, hook) {
			next[sum]--
		}
	})
	maps.DeleteFunc(next, func(_ string, n int) bool { return n <= 0 })
	return r.write(files, settings, next)
}

// gcs returns a function that tells gc's hooks from all others when it is asked for the
// hooks of a settings file in their order. gc's are as many of each as the record says,
// and an earlier line of gc's own for a call of the layer, whose sums ofLayer has: a gc
// that kept no record yet has put it there. Its words are the proof, not the call.
func (r *stagedRecord) gcs(ofLayer []string) func(sum string, hook any) bool {
	left := maps.Clone(r.sums)
	return func(sum string, hook any) bool {
		if left[sum] > 0 {
			left[sum]--
			return true
		}
		_, command := commandOf(hook)
		return hasGCsLaunch(command) && slices.Contains(ofLayer, sum)
	}
}

// RenameStagedHooks tells the record of a settings file that an install has changed the
// words of hooks in it, or the next staging would take gc's own for a person's. before
// and after are the file with the old words and the new, hook for hook.
func RenameStagedHooks(files fsys.FS, settings, city string, before, after []byte) error {
	record := readStagedRecord(files, settings, city, false)
	was, is, next := record.names(before), record.names(after), make(map[string]int)
	left := maps.Clone(record.sums)
	for i := range min(len(was), len(is)) {
		if left[was[i]] > 0 {
			left[was[i]]--
			next[is[i]]++
		}
	}
	return record.write(files, settings, next)
}

// write puts these sums into the record beside the settings file, for its owner alone.
func (r *stagedRecord) write(files fsys.FS, settings string, sums map[string]int) error {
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
	lines := []string{stagedHeader}
	for _, sum := range slices.Sorted(maps.Keys(sums)) {
		lines = append(lines, slices.Repeat([]string{sum}, sums[sum])...)
	}
	return fsys.WriteFileAtomic(files, path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// names returns the sum of every hook of a settings file, event by event in their order.
func (r *stagedRecord) names(settings []byte) []string {
	var sums []string
	r.eachHookOf(settings, func(sum string, _ any) { sums = append(sums, sum) })
	return sums
}

// eachHookOf is eachHook for all the entries of a settings file.
func (r *stagedRecord) eachHookOf(settings []byte, visit func(sum string, hook any)) {
	var doc map[string]any
	if json.Unmarshal(settings, &doc) != nil {
		return // no settings, no hooks
	}
	events := toMapStringAny(doc["hooks"])
	for _, event := range slices.Sorted(maps.Keys(events)) {
		entries, _ := toSliceAny(events[event])
		for _, entry := range entries {
			r.eachHook(event, entry, visit)
		}
	}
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
			field, _ := commandOf(hook)
			fields[field] = "gc " + call
			named = fields
		}
		// This cannot fail for what was parsed from JSON.
		canon, _ := MarshalCanonicalJSON([]any{event, around, named})
		sum := sha256.Sum256(canon)
		visit(hex.EncodeToString(sum[:]), hook)
	}
}

func (r *stagedRecord) gcCall(hook any) (string, bool) {
	if kind, ok := toMapStringAny(hook)["type"]; ok && kind != "command" {
		return "", false
	}
	_, command := commandOf(hook)
	return GCCall(command, r.city)
}

// commandOf returns the command of a hook and the field that has it: Copilot's is "bash".
func commandOf(hook any) (field, command string) {
	fields := toMapStringAny(hook)
	for _, field := range []string{"command", "bash"} {
		if command, ok := fields[field].(string); ok {
			return field, command
		}
	}
	return "", ""
}

// kept hides an entry from the merge of a staging: it has no identity, so nothing
// takes its place.
type kept struct{ entry any }

// merge puts a layer's entries of one event among those of a work folder's file. Under
// a matcher the layer has, its entries take the place of all the hooks that are gc's,
// however many come and go. A hook that is not gc's stays in its entry. An entry without
// a matcher is known by its hooks, so it goes when all of them are gc's or stays whole.
//
// A hook that stays stands for one of the layer that equals it. So does a call of gc's own
// to which a person has given a field, a timeout for one.
func (r *stagedRecord) merge(event string, base, layer []any) []any {
	under := make(map[string]bool)
	var ofLayer []string
	for _, entry := range layer {
		if key, ok := hookEntryKey(entry); ok {
			under[key] = true
		}
		r.eachHook(event, entry, func(sum string, _ any) { ofLayer = append(ofLayer, sum) })
	}

	// What the hooks that stay are, and the calls of gc they make.
	type call struct{ key, arguments string }
	stand, made := make(map[string]bool), make(map[call]bool)
	isGCs := r.gcs(ofLayer)
	lower := slices.Clone(base)
	for i, entry := range base {
		key, ok := hookEntryKey(entry)
		if !ok || !under[key] {
			continue
		}
		stays := r.hooksLeft(event, entry, func(sum string, hook any) bool { return !isGCs(sum, hook) })
		if stays == nil {
			continue
		}
		if _, byMatcher := toMapStringAny(entry)["matcher"]; !byMatcher {
			stays = entry
		}
		lower[i] = kept{stays}
		r.eachHook(event, stays, func(sum string, hook any) {
			stand[sum] = true
			if arguments, ok := r.gcCall(hook); ok {
				made[call{key, arguments}] = true
			}
		})
	}

	var needed []any
	place := make(map[string]bool) // the identities of what is left of the layer
	for _, entry := range layer {
		key, ok := hookEntryKey(entry)
		if ok && len(stand) > 0 {
			entry = r.hooksLeft(event, entry, func(sum string, hook any) bool {
				arguments, isCall := r.gcCall(hook)
				return !stand[sum] && (!isCall || !made[call{key, arguments}])
			})
			if entry == nil {
				continue
			}
		}
		if ok {
			place[key] = true
		}
		needed = append(needed, entry)
	}

	// The first of gc's entries of an identity is the place of the layer's.
	lower = slices.DeleteFunc(lower, func(entry any) bool {
		key, ok := hookEntryKey(entry)
		if !ok || !under[key] {
			return false
		}
		free := place[key]
		place[key] = false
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

// gcLaunch is what gc writes before a call of its own in the hook files of Claude, Codex
// and Gemini, or has written: the folders it adds to PATH, the check of GC_BIN, its two
// variables and the program.
var gcLaunch = regexp.MustCompile(`^(?:export PATH="(?:\$HOME/go/bin:\$HOME/\.local/bin:\$PATH|\$PATH:\$HOME/go/bin:\$HOME/\.local/bin)" && )?` +
	`(?:\{ \[ -x "\$\{GC_BIN:-\}" \] \|\| unset GC_BIN; \} && )?` +
	`(?:GC_MANAGED_SESSION_HOOK=1 )?(?:GC_HOOK_EVENT_NAME=\w+ )?` +
	`(?:gc|"\$\{GC_BIN:-gc\}") `)

// hasGCsLaunch reports whether a hook command opens with words that gc writes and nobody
// types. The bare name of the program is not enough: gc has lines with it, and so may a
// person.
func hasGCsLaunch(command string) bool {
	return len(gcLaunch.FindString(command)) > len("gc ")
}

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
