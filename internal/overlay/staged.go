package overlay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/fsys"
)

// stagedDir is the folder beside a settings file that holds its record. Git leaves it
// alone, and no copy of a folder takes one along.
const stagedDir = ".gc-staged"

const stagedHeader = "# The sums of the hooks gc put into the settings file. A staging takes no other hook out."

// stagedRecord says which hooks of a work folder's settings file are gc's. The file
// holds a person's too, and does not tell them apart by itself.
//
// A hook that stood there before gc brought the same one is not gc's: it stands for gc's
// and stays when the layer gives it up. So where there is no record, or a broken one, a
// staging takes nothing out but an earlier line of gc's own, see earlierLine.
type stagedRecord struct {
	sums map[string]int // see eachHook → how many of the hooks with this sum are gc's
	disk map[string]int // the sums as the file beside the settings has them
	// left are the places that hooks of gc's had under each event before a layer of this
	// start came without one for them. The next layer may have.
	left map[string][]emptyPlace
	// city is the city whose session the folder is staged for, or "" if that is not known.
	city string
	// wrapBareHooks is WrapsBareHooks of the settings file.
	wrapBareHooks bool
}

// Staging is the staging of one session start: its layers go into a work folder one after
// another. What one of them put there the next ones know from here, also when the record
// of it cannot be written.
type Staging struct {
	city    string
	records map[string]*stagedRecord // by settings file
}

// NewStaging returns the staging for a start of a session of city, or of an unknown one
// for "". An install writes the city into gc's own calls in a hook file, and by it the
// staging knows them again.
func NewStaging(city string) *Staging {
	return &Staging{city: city, records: make(map[string]*stagedRecord)}
}

func (s *Staging) recordOf(settings, relPath string) *stagedRecord {
	record := s.records[settings]
	if record == nil {
		record = readStagedRecord(fsys.OSFS{}, settings, s.city, WrapsBareHooks(relPath))
		s.records[settings] = record
	}
	return record
}

func stagedRecordPath(settings string) string {
	return filepath.Join(filepath.Dir(settings), stagedDir, filepath.Base(settings)+".sums")
}

// readStagedRecord returns the record of the settings file, without sums if it has none.
func readStagedRecord(files fsys.FS, settings, city string, wrapBareHooks bool) *stagedRecord {
	record := &stagedRecord{sums: make(map[string]int), left: make(map[string][]emptyPlace), city: city, wrapBareHooks: wrapBareHooks}
	if data, err := files.ReadFile(stagedRecordPath(settings)); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if line != "" && line != stagedHeader {
				record.sums[line]++
			}
		}
	}
	record.disk = maps.Clone(record.sums)
	return record
}

// takeAll says that every hook of the settings file is gc's, which has written it whole.
func (r *stagedRecord) takeAll(files fsys.FS, settings string) {
	var doc any
	if data, err := files.ReadFile(settings); err == nil {
		_ = json.Unmarshal(data, &doc) // what is no JSON has no hooks
	}
	r.sums = r.count(doc)
}

// write puts the sums into the record beside the settings file, for its owner alone.
func (r *stagedRecord) write(files fsys.FS, settings string) error {
	if maps.Equal(r.sums, r.disk) {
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
	for _, sum := range slices.Sorted(maps.Keys(r.sums)) {
		lines = append(lines, slices.Repeat([]string{sum}, r.sums[sum])...)
	}
	if err := fsys.WriteFileAtomic(files, path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	r.disk = maps.Clone(r.sums)
	return nil
}

// limitTo takes out of the record what settings, a parsed settings file, does not hold.
func (r *stagedRecord) limitTo(settings any) {
	held := r.count(settings)
	for sum, n := range r.sums {
		if n = min(n, held[sum]); n > 0 {
			r.sums[sum] = n
		} else {
			delete(r.sums, sum)
		}
	}
}

// count returns how often each sum stands in a parsed settings file.
func (r *stagedRecord) count(settings any) map[string]int {
	held := make(map[string]int)
	for event, entries := range hookEvents(settings) {
		for _, entry := range entries {
			for _, sum := range r.sumsOf(event, entry) {
				held[sum]++
			}
		}
	}
	return held
}

// FollowStagedHooks goes with the hooks that the record of a settings file names through
// an install, or the next staging would take gc's own for a person's. before is the
// parsed file, or nil when there is none. The install may change a hook of it and the
// entry around it in place, leave an entry out and add whole events.
//
// The function it returns brings the record to after, what the install made of before.
func FollowStagedHooks(files fsys.FS, settings, city string, before any) (note func(after any) error) {
	record := readStagedRecord(files, settings, city, false)
	type place struct {
		event string
		entry any
		hook  int
	}
	var staged []place
	events, left := hookEvents(before), maps.Clone(record.sums)
	for event, entries := range events {
		for _, entry := range entries {
			for i, sum := range record.sumsOf(event, entry) {
				if left[sum] > 0 {
					left[sum]--
					staged = append(staged, place{event, entry, i})
				}
			}
		}
	}
	return func(after any) error {
		clear(record.sums)
		for _, place := range staged {
			if sums := record.sumsOf(place.event, place.entry); place.hook < len(sums) {
				record.sums[sums[place.hook]]++
			}
		}
		for event, entries := range hookEvents(after) {
			if _, known := events[event]; known {
				continue
			}
			for _, entry := range entries {
				for _, sum := range record.sumsOf(event, entry) {
					record.sums[sum]++
				}
			}
		}
		record.limitTo(after)
		return record.write(files, settings)
	}
}

// hookEvents returns the entries of each event of a parsed settings file.
func hookEvents(settings any) map[string][]any {
	events := make(map[string][]any)
	for event, value := range toMapStringAny(toMapStringAny(settings)["hooks"]) {
		events[event], _ = toSliceAny(value)
	}
	return events
}

// sumsOf returns the sums of the hooks of an entry in their order, see eachHook.
func (r *stagedRecord) sumsOf(event string, entry any) []string {
	var sums []string
	r.eachHook(event, entry, func(sum string, _ any) { sums = append(sums, sum) })
	return sums
}

// eachHook calls visit for every hook of an entry with the sum that names it in the
// record: a sum, because a command can hold a secret. An entry that wraps no hooks is a
// hook itself. The event and the wrapper's own fields count.
//
// A call of gc's own is named by the words of the call. However a release leads up to
// them, and whether or not an install has bound the call to the city, it is the same hook.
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
		if call, field, ok := r.gcCall(event, hook); ok {
			fields := maps.Clone(toMapStringAny(hook))
			fields[field] = "gc " + call.written
			named = fields
		}
		// This cannot fail for what was parsed from JSON.
		canon, _ := MarshalCanonicalJSON([]any{event, around, named})
		sum := sha256.Sum256(canon)
		visit(hex.EncodeToString(sum[:]), hook)
	}
}

// gcCall returns the call of gc that a hook makes, and the field that has it: Copilot's
// hooks have their command under "bash".
func (r *stagedRecord) gcCall(event string, hook any) (call gcCall, field string, ok bool) {
	fields := toMapStringAny(hook)
	if kind, ok := fields["type"]; ok && kind != "command" {
		return gcCall{}, "", false
	}
	for _, field := range []string{"command", "bash"} {
		if command, ok := fields[field].(string); ok {
			call, ok := parseGCCall(event, command, r.city)
			return call, field, ok
		}
	}
	return gcCall{}, "", false
}

// hookSlot is the place of an entry under its event. Entries with one matcher share a
// place. One without a matcher has a place of its own: a bare call of gc by what it
// calls, any other by its command, and a wrapper by the hooks in it.
type hookSlot struct{ kind, name string }

func (r *stagedRecord) slotOf(event string, entry any) (hookSlot, bool) {
	fields := toMapStringAny(entry)
	if value, ok := fields["matcher"]; ok {
		matcher, ok := value.(string)
		return hookSlot{"matcher", matcher}, ok
	}
	if call, _, ok := r.gcCall(event, entry); ok {
		return hookSlot{"call", call.arguments}, true
	}
	key, ok := hookEntryKey(entry)
	return hookSlot{"text", key}, ok
}

// emptyPlace is a place without an entry, before the entry with the index at.
type emptyPlace struct {
	slot hookSlot
	at   int
}

// layerHooks are the hooks a layer has under one event.
type layerHooks struct {
	sums  map[string]bool
	calls map[placedCall]string // → the call as the layer has it written
}

type placedCall struct {
	slot      hookSlot
	arguments string
}

// merge puts a layer's entries of one event among those of a work folder's file. In a
// place the layer has entries for, they take over from all the hooks that are gc's,
// however many come and go. A hook that is not gc's stays in its entry.
//
// If it is the same as one of the layer's it stands for that one, and so does a call of
// gc's own to which a person has given a field, a timeout for one, or other quotes. But
// nothing stands for gc's prime. Codex runs no line but gc's exact one until a person has
// reviewed it, and a time limit of theirs can end the prime too early. A second prime
// costs a few lines, and a session without one has no instructions.
func (r *stagedRecord) merge(event string, base, layer []any) []any {
	if r.wrapBareHooks {
		base, layer = normalizeHookEntries(base), normalizeHookEntries(layer)
	}
	base = guardEachLine(base, layer)

	covered := make(map[hookSlot]bool)
	of := layerHooks{sums: make(map[string]bool), calls: make(map[placedCall]string)}
	for _, entry := range layer {
		slot, ok := r.slotOf(event, entry)
		if !ok {
			continue
		}
		covered[slot] = true
		r.eachHook(event, entry, func(sum string, hook any) {
			of.sums[sum] = true
			if call, _, ok := r.gcCall(event, hook); ok {
				of.calls[placedCall{slot, call.arguments}] = call.written
			}
		})
	}

	// What stays of the file's entries, with nil for one that was gc's alone and for a place
	// that the layer before has left empty.
	type place struct {
		entry any
		slot  hookSlot
	}
	var places []place
	sums, calls := make(map[string]bool), make(map[placedCall]bool) // of what stays
	empty := r.left[event]
	for i, entry := range base {
		for ; len(empty) > 0 && empty[0].at <= i; empty = empty[1:] {
			places = append(places, place{slot: empty[0].slot})
		}
		slot, ok := r.slotOf(event, entry)
		if !ok || !covered[slot] {
			places = append(places, place{entry: entry})
			continue
		}
		stays := r.hooksLeft(event, entry, func(sum string, hook any) bool {
			if r.sums[sum] > 0 {
				r.sums[sum]--
				return false
			}
			if r.earlierLine(event, slot, sum, entry, hook, of) {
				return false
			}
			if call, _, ok := r.gcCall(event, hook); !ok {
				sums[sum] = true
			} else if !call.isPrime() {
				calls[placedCall{slot, call.arguments}] = true
			}
			return true
		})
		places = append(places, place{stays, slot})
	}
	for _, last := range empty {
		places = append(places, place{slot: last.slot})
	}

	// The layer's entries without what already stands, by their place.
	var needed []any
	next := make(map[hookSlot][]int)
	for _, entry := range layer {
		slot, ok := r.slotOf(event, entry)
		if ok {
			hooks := 0
			left := r.hooksLeft(event, entry, func(sum string, hook any) bool {
				hooks++
				call, _, isCall := r.gcCall(event, hook)
				return !sums[sum] && (!isCall || !calls[placedCall{slot, call.arguments}])
			})
			if left == nil && hooks > 0 {
				continue
			}
			if left != nil {
				entry = left
			}
			next[slot] = append(next[slot], len(needed))
		}
		needed = append(needed, entry)
		for _, sum := range r.sumsOf(event, entry) {
			r.sums[sum]++
		}
	}

	// Each entry that was gc's gives its place to the layer's next one there, or to one of
	// the layer after it. So nothing moves when no layer has changed.
	merged := make([]any, 0, len(places)+len(needed))
	placed := make([]bool, len(needed))
	var left []emptyPlace
	for _, place := range places {
		entry := place.entry
		if entry == nil {
			if len(next[place.slot]) == 0 {
				left = append(left, emptyPlace{place.slot, len(merged)})
				continue
			}
			first := next[place.slot][0]
			next[place.slot] = next[place.slot][1:]
			entry, placed[first] = needed[first], true
		}
		merged = append(merged, entry)
	}
	r.left[event] = left
	for i, entry := range needed {
		if !placed[i] {
			merged = append(merged, entry)
		}
	}
	return merged
}

// earlierLine reports whether a hook that no record names is an earlier line of gc's for
// a call of the layer's: a call that gc ships, the same words after what gc writes before
// it, and no field but the layer's, neither on the hook nor on the entry around it. A gc
// that kept no record yet has put it there.
func (r *stagedRecord) earlierLine(event string, slot hookSlot, sum string, entry, hook any, of layerHooks) bool {
	call, field, ok := r.gcCall(event, hook)
	if !ok || !call.isShipped() {
		return false
	}
	written, ok := of.calls[placedCall{slot, call.arguments}]
	if !ok || written != call.written {
		return false
	}
	if of.sums[sum] {
		return true
	}
	wrapper := toMapStringAny(entry)
	if _, wraps := wrapper["hooks"]; wraps && hasFieldBeside(wrapper, "matcher", "hooks") {
		return false
	}
	return !hasFieldBeside(toMapStringAny(hook), "type", field)
}

func hasFieldBeside(object map[string]any, names ...string) bool {
	for name := range object {
		if !slices.Contains(names, name) {
			return true
		}
	}
	return false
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

// guardEachLine is guardLines for a file that a person writes too: each line gets its
// guard by itself, so none goes because another one has it.
func guardEachLine(base, layer []any) []any {
	guarded := make([]any, 0, len(base))
	for i := range base {
		line, _ := guardLines(base[i:i+1], layer)
		guarded = append(guarded, line...)
	}
	return guarded
}
