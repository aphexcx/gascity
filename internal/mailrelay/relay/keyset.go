package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"maps"
	"path/filepath"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// cityKeys maps a city ID to its Ed25519 signing public key.
type cityKeys = map[string]ed25519.PublicKey

// A keySource reads one whole set of city signing keys for sign-in. A set it
// returns is new and owned by the caller.
type keySource interface {
	read(ctx context.Context) (cityKeys, error)
}

// A pinSource reads the pinned keys as a keySource reads its keys, and returns
// the directory it read them from with its links resolved, so that a list
// copy read after the pin scan comes from that directory (readAfterPins). It
// returns the directory also with an error, and "" when it could not resolve
// it.
type pinSource interface {
	read(ctx context.Context) (cityKeys, string, error)
}

// keysDirectory is the pinned key source: one <city>.pub file per city. Each
// read resolves the directory's links once and reads every pin from the
// directory they name. One invalid file, including one whose key
// checkSigningKey refuses, fails the whole read.
type keysDirectory string

func (dir keysDirectory) read(context.Context) (cityKeys, string, error) {
	resolved, err := filepath.EvalSymlinks(string(dir))
	if err != nil {
		return nil, "", &pinReadError{reason: "keys directory could not be read", err: fmt.Errorf("resolve keys directory: %w", err)}
	}
	keys, refused, err := supervisor.LoadTrustedKeys(resolved)
	if err != nil {
		return nil, resolved, &pinReadError{reason: "keys directory could not be read", err: fmt.Errorf("read trusted keys: %w", err)}
	}
	invalid := len(refused)
	for _, key := range keys {
		if checkSigningKey(key) != nil {
			invalid++
		}
	}
	if invalid > 0 {
		return nil, resolved, &pinReadError{reason: fmt.Sprintf("trust directory contains %d invalid key files", invalid)}
	}
	return keys, resolved, nil
}

// pinReadError says why a read of the pinned keys is not whole. Its reason is
// a fixed phrase that may be logged; err, when set, carries the detail.
type pinReadError struct {
	reason string
	err    error
}

func (e *pinReadError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return e.reason
}

func (e *pinReadError) Unwrap() error { return e.err }

// keySet builds the key set from the pinned and registry keys, as one whole.
// A pinned key wins over a registry key for the same city. Every verifier
// shares the store's record of spent grants, so a grant used before a swap
// stays spent after it.
func (s *Server) keySet(pinned, registry cityKeys) (*trust, error) {
	keys := make(cityKeys, len(pinned)+len(registry))
	maps.Copy(keys, registry)
	maps.Copy(keys, pinned)
	set := &trust{keys: keys}
	if len(keys) > 0 {
		v, err := envelope.NewGrantVerifier(keys, s.store)
		if err != nil {
			return nil, fmt.Errorf("build grant verifier: %w", err)
		}
		set.verifier = v
	}
	return set, nil
}

// stageKeys makes set, built from pinned and registry, the key set that Open
// or the reload in progress publishes with its pairs when it ends. Requests
// meanwhile keep the set in force, so a reload changes every key in one
// step: no pair joins one city's new key to another's old one, and no pair
// is withheld while both its cities already hold their new keys. After Open
// the caller holds keyMu.
func (s *Server) stageKeys(set *trust, pinned, registry cityKeys) {
	s.staged = set
	s.pinned, s.fromRegistry = pinned, registry
}

// unpinned returns the listed keys of cities that are neither pinned nor the
// hub, and how many it left out. The hub's key never comes from the registry.
func (s *Server) unpinned(listed, pinned cityKeys) (cityKeys, int) {
	keys := make(cityKeys, len(listed))
	for city, key := range listed {
		if city != s.config.Hub && pinned[city] == nil {
			keys[city] = key
		}
	}
	return keys, len(listed) - len(keys)
}

// readRegistry reads one copy of the registry's list, or nothing with no
// registry address set. A reload reads it before the pinned keys, so that the
// slow read ends before the reload decides on any key.
func (s *Server) readRegistry(ctx context.Context) (cityKeys, error) {
	if s.registry == nil {
		return nil, nil
	}
	return s.registry.read(ctx)
}

// copyRegistry applies one copy of the registry's list, as readRegistry
// returned it in listed and err. A good copy stages the registry keys as one
// whole; a bad copy, or an empty list unless empty lists are allowed, changes
// nothing. Either way it logs one line, never a key, once the set it reports
// is published (logAfterPublish). Registry keys are kept without the cities
// they lost to a pin, so removing a pin uncovers nothing from an old copy:
// the city comes from the registry only through a newer good copy, normally
// the one in the interval whose whole read shows the pin gone. It reports
// whether the copy was whole: true with no registry address set, false when
// the registry keys in force may hold a key the registry no longer lists.
func (s *Server) copyRegistry(ctx context.Context, listed cityKeys, err error, admit bool) bool {
	if s.registry == nil {
		return true
	}
	switch {
	case err != nil && ctx.Err() != nil:
		return false // shutting down; not a bad copy
	case err != nil:
		s.logBadCopy(err)
		return false
	case len(listed) == 0 && !s.config.RegistryAllowEmpty:
		s.logBadCopy(&copyError{reason: "empty list"})
		return false
	}
	next, leftOut := s.unpinned(listed, s.pinned)
	if !admit {
		// A changed key revokes the old one. Until the pins read whole,
		// neither its replacement nor any new city may sign in.
		for city, key := range next {
			if !bytes.Equal(s.fromRegistry[city], key) {
				delete(next, city)
			}
		}
		if len(next) == len(s.fromRegistry) {
			return true
		}
	}
	added, removed, changed := countChanges(s.fromRegistry, next)
	set, err := s.keySet(s.pinned, next)
	if err != nil {
		s.logBadCopy(&copyError{reason: "verifier refused the key set", entries: len(listed)})
		return false
	}
	s.stageKeys(set, s.pinned, next)
	s.logAfterPublish("registry copy good entries=%d pinned=%d added=%d removed=%d changed=%d", len(listed), leftOut, added, removed, changed)
	return true
}

func (s *Server) logBadCopy(err error) {
	reason, entries := "request failed", 0
	var bad *copyError
	if errors.As(err, &bad) {
		reason, entries = bad.reason, bad.entries
	}
	s.logAfterPublish("registry copy bad entries=%d kept=%d reason=%q", entries, len(s.fromRegistry), reason)
}

// countChanges compares the registry keys in force before and after a copy.
func countChanges(before, after cityKeys) (added, removed, changed int) {
	for city, key := range after {
		old, ok := before[city]
		switch {
		case !ok:
			added++
		case !bytes.Equal(old, key):
			changed++
		}
	}
	for city := range before {
		if _, ok := after[city]; !ok {
			removed++
		}
	}
	return added, removed, changed
}
