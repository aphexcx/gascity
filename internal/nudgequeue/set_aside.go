package nudgequeue

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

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

// asideFile is one file beside the queue.
type asideFile struct {
	path  string
	empty bool  // the machine stopped before the text reached the disk
	item  Item  // the nudge in it
	err   error // or why there is none
}

func readSetAside(cityPath string) ([]asideFile, error) {
	dir := filepath.Dir(StatePath(cityPath))
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("listing nudges set aside: %w", err)
	}
	var files []asideFile
	for _, entry := range entries {
		id, isAside := strings.CutPrefix(entry.Name(), setAsidePrefix)
		id, isJSON := strings.CutSuffix(id, setAsideSuffix)
		if !isAside || !isJSON {
			continue
		}
		file := asideFile{path: filepath.Join(dir, entry.Name())}
		data, err := os.ReadFile(file.path)
		if errors.Is(err, os.ErrNotExist) {
			// A change of the queue has taken it in since the folder was listed.
			continue
		}
		file.empty = err == nil && len(data) == 0
		if err == nil && !file.empty {
			err = json.Unmarshal(data, &file.item)
		}
		if err == nil && !file.empty && file.item.ID != id {
			err = fmt.Errorf("it holds the nudge %q", file.item.ID)
		}
		file.err = err
		files = append(files, file)
	}
	return files, nil
}

// asideNews says what a file beside the queue is to the queue.
type asideNews int

const (
	asideNew     asideNews = iota // a nudge the queue does not know
	asideHeld                     // nothing the queue does not hold
	asideRefused                  // nothing the queue can take in; err says why
)

func (state *State) judgeAside(file asideFile) (asideNews, error) {
	if file.err != nil {
		return asideRefused, file.err
	}
	if file.empty {
		return asideHeld, nil
	}
	for _, bucket := range [][]Item{state.Pending, state.InFlight, state.Dead} {
		for _, held := range bucket {
			if held.ID != file.item.ID {
				continue
			}
			// Reminders of different mails can read the same.
			if held.Message == file.item.Message && reflect.DeepEqual(held.Reference, file.item.Reference) {
				return asideHeld, nil
			}
			return asideRefused, errors.New("the queue holds this nudge with another text")
		}
	}
	for _, ended := range state.Tombstones {
		if ended.ID == file.item.ID {
			return asideRefused, errors.New("this nudge has ended, and the queue has kept no text of it")
		}
	}
	return asideNew, nil
}

// takeInSetAside reads the queue file and moves the nudges set aside into it. It
// needs the queue's lock. A file is removed only when it is empty or the queue
// file holds its nudge with the same text. Any other that cannot be taken in is
// moved out of the way and stops nothing: it is one nudge, the queue is the city's.
// What it took in stays in the queue whatever becomes of the change that follows.
func takeInSetAside(cityPath string) (State, []byte, error) {
	files, err := readSetAside(cityPath)
	if err != nil {
		return State{}, nil, err
	}
	state, data, err := readQueue(cityPath)
	if err != nil || len(files) == 0 {
		return state, data, err
	}
	var held []string
	pending := len(state.Pending)
	for _, file := range files {
		switch news, why := state.judgeAside(file); news {
		case asideNew:
			state.Pending = append(state.Pending, file.item)
			held = append(held, file.path)
		case asideHeld:
			held = append(held, file.path)
		case asideRefused:
			refuseSetAside(file.path, why)
		}
	}
	if len(state.Pending) > pending {
		SortState(&state)
		if data, err = writeQueue(cityPath, state, data); err != nil {
			return State{}, nil, err
		}
	}
	for _, path := range held {
		// An error stops the change: a file that stays would have its nudge
		// delivered again after every delivery.
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return State{}, nil, fmt.Errorf("removing nudge set aside: %w", err)
		}
	}
	return state, data, nil
}

// refuseSetAside moves a file into the folder "refused", under a name of its own
// there, and says so in the log. One that cannot be moved stays, and is met again.
func refuseSetAside(path string, why error) {
	dir := filepath.Join(filepath.Dir(path), "refused")
	kept := filepath.Join(dir, time.Now().UTC().Format("20060102T150405.000000000Z")+"-"+filepath.Base(path))
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		err = os.Rename(path, kept)
	}
	if err != nil {
		log.Printf("nudge queue: %s cannot be taken in (%v), nor moved out of the way: %v", path, why, err)
		return
	}
	log.Printf("nudge queue: %s cannot be taken in (%v); it is kept as %s", path, why, kept)
}
