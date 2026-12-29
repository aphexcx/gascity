package nudgequeue

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/fsys"
)

// A nudge set aside has a file of its own beside the queue file, which its
// sender can write without the queue's lock. The files lie in the queue's own
// folder, where a new one wakes the pollers that watch it.
const (
	setAsidePrefix = "aside-"
	setAsideSuffix = ".json"
)

// SetAside keeps a nudge whose sender could not have the queue's lock
// (ErrLockTimeout). Every reader of the queue sees it as pending from then on,
// and the next change of the queue takes it in.
func SetAside(cityPath string, item Item) error {
	name := setAsidePrefix + item.ID + setAsideSuffix
	if item.ID == "" || filepath.Base(name) != name {
		return fmt.Errorf("setting a nudge aside: %q cannot name a file", item.ID)
	}
	data, err := json.Marshal(item)
	if err != nil {
		return fmt.Errorf("marshal nudge %s: %w", item.ID, err)
	}
	dir := filepath.Dir(StatePath(cityPath))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating nudge queue dir: %w", err)
	}
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, filepath.Join(dir, name), data, 0o600); err != nil {
		return fmt.Errorf("setting nudge %s aside: %w", item.ID, err)
	}
	return nil
}

// loadSetAside returns the nudges set aside, and the files to remove once the
// queue has them.
func loadSetAside(cityPath string) (items []Item, files []string, err error) {
	dir := filepath.Dir(StatePath(cityPath))
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("listing nudges set aside: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), setAsidePrefix) || !strings.HasSuffix(entry.Name(), setAsideSuffix) {
			continue
		}
		file := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			// A change of the queue has taken it in since the folder was listed.
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read nudge set aside: %w", err)
		}
		files = append(files, file)
		if len(data) == 0 {
			// The machine stopped before the text reached the disk.
			continue
		}
		var item Item
		if err := json.Unmarshal(data, &item); err != nil {
			return nil, nil, fmt.Errorf("parse nudge set aside in %s: %w", file, err)
		}
		items = append(items, item)
	}
	return items, files, nil
}

// takeIn adds the nudges set aside to the pending ones. One the queue has
// already is left out: a process can end after it wrote the queue and before it
// removed the file.
func (state *State) takeIn(items []Item) {
	if len(items) == 0 {
		return
	}
	known := make(map[string]bool)
	for _, bucket := range [][]Item{state.Pending, state.InFlight, state.Dead} {
		for _, item := range bucket {
			known[item.ID] = true
		}
	}
	for _, item := range state.Tombstones {
		known[item.ID] = true
	}
	for _, item := range items {
		if !known[item.ID] {
			state.Pending = append(state.Pending, item)
		}
	}
}

// removeSetAside removes the files of nudges that the queue file has now. An
// error stops the change that took them in: a file that stays would have its
// nudge delivered again after every delivery.
func removeSetAside(files []string) error {
	for _, file := range files {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing nudge set aside: %w", err)
		}
	}
	return nil
}
