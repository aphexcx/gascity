package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/gastownhall/gascity/internal/beads/contract"
)

// The process-wide answers of the two bd commands every store open's preflight
// runs. A long-lived gc process (a session's nudge poller, the API server, the
// control dispatcher) opens stores again and again, and each open builds a
// fresh checker; these keep each answer until what it depends on changes.
var (
	preflightBDVersions = newBDProbeCache[string]()
	preflightBDContexts = newBDProbeCache[contract.PreflightBDContext]()
)

// bdProbeCache keeps one answer per slot (a city for bd version, a store for bd
// context) together with the key it was read under. A read under the same key
// returns the kept answer and runs nothing; a read under another key runs and
// replaces it, so a slot holds at most one answer however often its key
// changes. A read with an empty key — no identity to key it on — always runs,
// and a read that fails is never kept.
type bdProbeCache[T any] struct {
	mu      sync.Mutex
	entries map[string]bdProbeEntry[T]
}

type bdProbeEntry[T any] struct {
	key   string
	value T
}

func newBDProbeCache[T any]() *bdProbeCache[T] {
	return &bdProbeCache[T]{entries: map[string]bdProbeEntry[T]{}}
}

// read returns the slot's answer kept under key, or runs read and keeps what it
// returns. Two callers that miss at once both run; the later answer is kept,
// and both are answers read under the same key.
func (c *bdProbeCache[T]) read(slot, key string, read func() (T, error)) (T, error) {
	if key == "" {
		return read()
	}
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
	c.entries[slot] = bdProbeEntry[T]{key: key, value: value}
	c.mu.Unlock()
	return value, nil
}

// bdProbeBinaryKey keys an answer that only the bd binary decides (bd
// version) on the binary's identity without executing it: its resolved path,
// size and mtime, as the native stand-down monitor reads it. A binary that
// could not be resolved or stat'ed has no key.
func bdProbeBinaryKey(path string, resolveErr error) string {
	if resolveErr != nil || path == "" {
		return ""
	}
	fingerprint, err := bdBinaryFingerprintAt(path)
	if err != nil {
		return ""
	}
	return fingerprint
}

// bdProbeContextKey keys a scope's bd context answer. The fields gc reads
// (backend, dolt_mode, bd_version, schema_version) are decided by the bd
// binary, by the scope's .beads/metadata.json and .beads/config.yaml, and by
// the backend gc projects into bd's environment for the provider; each is in
// the key, the files by their size and mtime. A file that is absent is part
// of the key as absent; one that cannot be stat'ed leaves no key.
func bdProbeContextKey(path string, resolveErr error, provider, scope string) string {
	binary := bdProbeBinaryKey(path, resolveErr)
	if binary == "" {
		return ""
	}
	key := binary + "|provider=" + provider
	for _, name := range []string{"metadata.json", "config.yaml"} {
		stat, err := bdProbeFileStat(filepath.Join(scope, ".beads", name))
		if err != nil {
			return ""
		}
		key += "|" + name + "=" + stat
	}
	return key
}

func bdProbeFileStat(path string) (string, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "absent", nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d@%d", info.Size(), info.ModTime().UnixNano()), nil
}
