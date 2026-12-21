package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sync/singleflight"

	"github.com/gastownhall/gascity/internal/fsys"
)

// preflightBDVersions keeps the answer of `bd version`, which every store
// open's preflight runs. A long-lived gc process (a session's nudge poller,
// the API server, the control dispatcher) opens stores again and again, and
// each open builds a fresh checker; this keeps the answer until the bd binary
// changes. `bd context` is not kept (see preflightBDContextReader).
var preflightBDVersions = newBDProbeCache()

// bdProbeCache keeps one answer per slot (a city) together with the key it
// was read under. A read under the same key returns the kept answer and runs
// nothing; a read under another key runs and replaces it, so a slot holds at
// most one answer however often its key changes. A read with an empty key —
// no identity to key it on — always runs, and a read that fails is never kept.
type bdProbeCache struct {
	flights singleflight.Group
	mu      sync.Mutex
	entries map[string]bdProbeEntry
}

type bdProbeEntry struct {
	key   string
	value string
}

func newBDProbeCache() *bdProbeCache {
	return &bdProbeCache{entries: map[string]bdProbeEntry{}}
}

// read shares a probe only among callers for the same city and binary.
// Neither filesystem path can contain NUL, so it separates the two keys.
func (c *bdProbeCache) read(slot, key string, read func() (string, error)) (string, error) {
	if key == "" {
		return read()
	}
	value, err, _ := c.flights.Do(slot+"\x00"+key, func() (any, error) {
		return c.readOnce(slot, key, read)
	})
	return value.(string), err
}

// Check the cache inside the flight so a caller arriving just after a
// completed probe sees its result. Only successful reads survive the flight.
func (c *bdProbeCache) readOnce(slot, key string, read func() (string, error)) (string, error) {
	c.mu.Lock()
	entry, ok := c.entries[slot]
	c.mu.Unlock()
	if ok && entry.key == key {
		return entry.value, nil
	}
	value, err := read()
	if err != nil {
		return value, err
	}
	c.mu.Lock()
	c.entries[slot] = bdProbeEntry{key: key, value: value}
	c.mu.Unlock()
	return value, nil
}

// bdProbeBinaryKey identifies a replacement by device and inode, and an
// in-place rewrite by ctime, even when the installer preserves size and mtime.
// Without a reliable identity the caller runs the probe uncached.
func bdProbeBinaryKey(path string, resolveErr error) string {
	if resolveErr != nil || path == "" {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return ""
	}
	return bdProbeFileKey(resolved, info)
}

func bdProbeFileKey(resolved string, info os.FileInfo) string {
	dev, ino, ok := fsys.DeviceAndInode(info)
	ctime, hasChangeTime := fsys.ChangeTimeNanos(info)
	if !ok || !hasChangeTime {
		return ""
	}
	// A chmod can change executability within one filesystem ctime tick.
	return fmt.Sprintf("%s|%d|%d|%d|%d|%d|%d", resolved, dev, ino, info.Size(), info.ModTime().UnixNano(), ctime, info.Mode())
}
