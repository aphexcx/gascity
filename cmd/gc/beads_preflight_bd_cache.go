package main

import "sync"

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

// read returns the slot's answer kept under key, or runs read and keeps what it
// returns. Two callers that miss at once both run; the later answer is kept,
// and both are answers read under the same key.
func (c *bdProbeCache) read(slot, key string, read func() (string, error)) (string, error) {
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
	c.entries[slot] = bdProbeEntry{key: key, value: value}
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
