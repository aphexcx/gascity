package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

const (
	// pairsFileName is the allowed-pairs file's name in the keys directory,
	// where the relay reads it unless Config.AllowedPairs names another path.
	pairsFileName = "allowed-pairs"
	// maxPairsBytes caps the allowed-pairs file. A larger file is a bad copy.
	maxPairsBytes = 64 << 10
)

type cityPair [2]string

func unorderedPair(a, b string) cityPair {
	if a > b {
		a, b = b, a
	}
	return cityPair{a, b}
}

// pairsFile is what one read of the allowed-pairs file found.
type pairsFile string

const (
	pairsListed  pairsFile = "listed"  // a file with at least one pair
	pairsEmpty   pairsFile = "empty"   // a file with no pair
	pairsMissing pairsFile = "missing" // no file in the list's directory
	pairsBad     pairsFile = "bad"     // a copy that changes nothing
)

// pairsCopy is one read of the operator's allowed-pairs file.
type pairsCopy struct {
	file  pairsFile
	pairs map[cityPair]bool
	// reason says why a bad copy is bad. It is a fixed phrase, with at most
	// a line number, so it may be logged: never a city ID.
	reason string
}

func badCopy(reason string) pairsCopy {
	return pairsCopy{file: pairsBad, reason: reason}
}

// keep returns the pairs of inForce that the copy lists. A bad copy changes
// nothing, so it keeps them all.
func (c pairsCopy) keep(inForce map[cityPair]bool) map[cityPair]bool {
	if c.file == pairsBad {
		return inForce
	}
	kept := maps.Clone(inForce)
	maps.DeleteFunc(kept, func(pair cityPair, _ bool) bool { return !c.pairs[pair] })
	return kept
}

// nextPairs returns the pairs that Open or a reload puts in force, from
// inForce, the pairs in force before it, and the copies of the list it read,
// in the order read: the first before any read of the keys, the last after
// every read of the keys, pinned and registry, and any between them after
// one of those reads. Each good copy closes the pairs it drops. When the
// reads of the keys were whole, the pairs every copy lists open, provided no
// copy is bad: a bad copy on any read opens nothing. A pair thus opens only
// when the list named it before and after every read of the keys, so a list
// or keys directory that changes during the reads never joins a key of one
// state to a pair of another.
func nextPairs(inForce map[cityPair]bool, whole bool, first pairsCopy, later ...pairsCopy) map[cityPair]bool {
	copies := append([]pairsCopy{first}, later...)
	next := inForce
	if whole && !slices.ContainsFunc(copies, func(c pairsCopy) bool { return c.file == pairsBad }) {
		next = first.pairs
	}
	for _, c := range copies {
		next = c.keep(next)
	}
	return next
}

// pairsLocation is where the allowed-pairs file is read: a directory as the
// operator spelled it and a file name inside it. Neither is cleaned, so the
// system resolves the directory's links before any "..", as it does for the
// keys directory the pins are read from.
type pairsLocation struct{ dir, name string }

// pairsLocationOf returns where cfg's allowed-pairs file is: allowed-pairs in
// KeysDir, or AllowedPairs split after its last separator. A path that ends
// in a separator names no file.
func pairsLocationOf(cfg Config) pairsLocation {
	if cfg.AllowedPairs == "" {
		return pairsLocation{dir: cfg.KeysDir, name: pairsFileName}
	}
	dir, name := filepath.Split(cfg.AllowedPairs)
	if dir == "" {
		dir = "."
	}
	return pairsLocation{dir: dir, name: name}
}

// readPairs reads one complete operator copy of the list at at. A missing
// file in an existing directory, or a file with no pair, permits only hub
// pairs. Any other failure, a missing directory or a path that names no file
// included, is a bad copy, which replaces nothing.
func readPairs(at pairsLocation) pairsCopy {
	if at.name == "" {
		return badCopy("path names no file")
	}
	// Match the trust directory's signing-key rules. Only the operator
	// may supply this file, and it must stay inside its directory.
	root, err := os.OpenRoot(at.dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return badCopy("directory missing")
	case err != nil:
		return badCopy("directory could not be read")
	}
	defer root.Close() //nolint:errcheck // Read-only directory handle.
	parent, err := root.Stat(".")
	switch {
	case err != nil:
		return badCopy("directory could not be read")
	case parent.Mode().Perm()&0o002 != 0:
		return badCopy("world-writable directory")
	}
	info, err := root.Lstat(at.name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return pairsCopy{file: pairsMissing}
	case err != nil:
		return badCopy("file could not be read")
	case info.Mode()&os.ModeSymlink != 0:
		return badCopy("file is a link")
	case !info.Mode().IsRegular():
		return badCopy("not a regular file")
	}
	file, err := root.Open(at.name)
	if err != nil {
		return badCopy("file could not be read")
	}
	defer file.Close() //nolint:errcheck // Read-only pair list.
	opened, err := file.Stat()
	switch {
	case err != nil:
		return badCopy("file could not be read")
	case !os.SameFile(info, opened):
		return badCopy("file changed during open")
	case opened.Mode().Perm()&0o002 != 0:
		return badCopy("world-writable file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxPairsBytes+1))
	switch {
	case err != nil:
		return badCopy("file could not be read")
	case len(data) > maxPairsBytes:
		return badCopy(fmt.Sprintf("file larger than %d bytes", maxPairsBytes))
	}
	return parsePairs(string(data))
}

// parsePairs reads two city IDs per line, in either order. Blank lines and
// lines whose first word starts with # are skipped. Any other line that is
// not two distinct valid IDs makes the whole copy bad: an uppercase ID, a
// byte order mark or a comment after a pair among them.
func parsePairs(text string) pairsCopy {
	pairs := make(map[cityPair]bool)
	for i, line := range strings.Split(text, "\n") {
		ids := strings.Fields(line)
		switch {
		case len(ids) == 0 || strings.HasPrefix(ids[0], "#"):
			continue
		case len(ids) != 2:
			return badCopy(fmt.Sprintf("line %d: want two city ids", i+1))
		case !envelope.ValidCityID(ids[0]) || !envelope.ValidCityID(ids[1]):
			return badCopy(fmt.Sprintf("line %d: invalid city id", i+1))
		case ids[0] == ids[1]:
			return badCopy(fmt.Sprintf("line %d: a city paired with itself", i+1))
		}
		pairs[unorderedPair(ids[0], ids[1])] = true
	}
	if len(pairs) == 0 {
		return pairsCopy{file: pairsEmpty}
	}
	return pairsCopy{file: pairsListed, pairs: pairs}
}

// setPairs publishes pairs with the keys in force. A reload uses it to close
// the pairs its first copy drops before it reads any key.
func (s *Server) setPairs(pairs map[cityPair]bool) {
	set := *s.trusted.Load()
	set.pairs = pairs
	s.publish(&set)
}

// publishStaged publishes the staged key set with those of pairs whose two
// cities both hold a key in it: the pairs in force are the pairs that can
// pass. A listed pair with a city that holds no key is held, so it starts
// passing only on a reload that may open a new pair. Then it writes the
// lines the reload held back about its reads. After Open the caller holds
// keyMu.
func (s *Server) publishStaged(pairs map[cityPair]bool) {
	set := *s.staged
	set.pairs = make(map[cityPair]bool, len(pairs))
	for pair := range pairs {
		if set.keys[pair[0]] != nil && set.keys[pair[1]] != nil {
			set.pairs[pair] = true
		}
	}
	s.publish(&set)
	for _, line := range s.pending {
		s.logger.Print(line)
	}
	s.pending = nil
}

// openPairs publishes Open's keys with the pairs of the three copies of the
// list Open read: just before its pin scan, just after it, and after its
// registry copy, which Open reads after the pins. Open's reads of the keys
// are whole and hold no retired key, so every pair all three copies list
// whose two cities hold a key opens (nextPairs). A bad copy opens nothing.
// The line reports the copy read last, after the registry. A relay that
// finds no file logs nothing, as a relay before the list did.
func (s *Server) openPairs(beforePins, afterPins, afterRegistry pairsCopy) {
	s.pairsLogged = pairsMissing
	s.publishStaged(nextPairs(nil, true, beforePins, afterPins, afterRegistry))
	s.logPairs(afterRegistry, nil)
}

// refreshTrust re-reads the pair list, the registry, the pinned keys and the
// pair list again, and publishes the new keys and pairs in one step. Pairs
// the first copy drops close first, before the slow registry read. The keys
// then change at once, after every read, so no request joins one city's new
// key to another's old one, and none is refused a listed pair whose two
// cities already hold their new keys. The registry is read before the pins
// so that the pins published are the freshest the reload can see; the pins
// still decide which registry keys count. The list is read again right after
// the pins, so the pairs are checked against the keys directory the pins
// were read from: a pair opens only when the list named it on both sides of
// the pin scan (nextPairs).
//
// Only pairs that can pass are in force. A pair that could not pass before
// the reload starts passing only when both copies of the list are good and
// list it, on a reload whose pin scan and registry copy were both whole: a
// read that is not whole may retain a retiring key, no new pair may join a
// key whose absence is unconfirmed, and a bad copy, on either read, changes
// nothing in force. Otherwise such a pair is held, also when the fault is in
// another city's pin or in the registry, and also when it was listed before
// one of its cities held a key. The pair line reports the copy read after
// the pins.
func (s *Server) refreshTrust(ctx context.Context) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	current := s.trusted.Load().pairs
	before := readPairs(s.pairsAt)
	if kept := before.keep(current); len(kept) < len(current) {
		s.setPairs(kept)
	}
	listed, readErr := s.readRegistry(ctx)
	pinsWhole := s.refreshKeys()
	after := readPairs(s.pairsAt)
	registryWhole := s.copyRegistry(ctx, listed, readErr, pinsWhole)
	s.publishStaged(nextPairs(current, pinsWhole && registryWhole, before, after))
	s.logPairs(after, current)
}

// logPairs writes one line for a bad copy, and one for a good copy that
// opened, closed or held a pair or found the file in a new state. The line
// holds counts and fixed words only, never a city ID. It counts pairs that
// can pass: before is the pairs in force before this read, added and removed
// count the pairs that started and stopped passing, and held counts listed
// pairs that cannot pass yet. A good copy that changes none of these is
// silent, so a pair held for a city with no key logs when it is first held
// and when it opens, not on every reload between.
func (s *Server) logPairs(copied pairsCopy, before map[cityPair]bool) {
	after := s.trusted.Load().pairs
	if copied.file == pairsBad {
		s.pairsLogged = pairsBad
		s.logger.Printf("allowed pairs copy bad kept=%d reason=%q", len(after), copied.reason)
		return
	}
	added, removed := 0, 0
	for pair := range after {
		if !before[pair] {
			added++
		}
	}
	for pair := range before {
		if !after[pair] {
			removed++
		}
	}
	held := make(map[cityPair]bool)
	for pair := range copied.pairs {
		if !after[pair] {
			held[pair] = true
		}
	}
	if copied.file == s.pairsLogged && added == 0 && removed == 0 && maps.Equal(held, s.heldLogged) {
		return
	}
	s.pairsLogged, s.heldLogged = copied.file, held
	if copied.file != pairsListed {
		s.logger.Printf("allowed pairs copy none file=%q removed=%d", copied.file, removed)
		return
	}
	s.logger.Printf("allowed pairs copy good listed=%d added=%d removed=%d held=%d", len(copied.pairs), added, removed, len(held))
}
