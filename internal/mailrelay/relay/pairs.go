package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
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

// readPairs reads one complete operator copy of the list at path. A missing
// file in an existing directory, or a file with no pair, permits only hub
// pairs. Any other failure, a missing directory included, is a bad copy,
// which replaces nothing.
func readPairs(path string) pairsCopy {
	// Match the trust directory's signing-key rules. Only the operator
	// may supply this file, and it must stay inside its directory.
	root, err := os.OpenRoot(filepath.Dir(path))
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
	name := filepath.Base(path)
	info, err := root.Lstat(name)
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
	file, err := root.Open(name)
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

// pairsOnSameKeys returns the pairs whose two cities hold the same key, or
// the same absence of one, in after as in before.
func pairsOnSameKeys(pairs map[cityPair]bool, before, after cityKeys) map[cityPair]bool {
	kept := make(map[cityPair]bool, len(pairs))
	for pair := range pairs {
		if bytes.Equal(before[pair[0]], after[pair[0]]) && bytes.Equal(before[pair[1]], after[pair[1]]) {
			kept[pair] = true
		}
	}
	return kept
}

func (s *Server) setPairs(pairs map[cityPair]bool) {
	set := *s.trusted.Load()
	set.pairs = pairs
	s.publish(&set)
}

// openPairs puts the list read at Open in force. Open's reads of the keys
// are whole and hold no retired key, so no new pair is held. A relay that
// finds no file logs nothing, as a relay before the list did.
func (s *Server) openPairs() {
	s.pairsLogged = pairsMissing
	copied := readPairs(s.config.AllowedPairs)
	if copied.file != pairsBad {
		s.setPairs(copied.pairs)
	}
	s.logPairs(copied, nil)
}

// refreshTrust re-reads the pair list, the pinned keys and the registry, in
// that order. Pairs the new copy drops close first, before any key changes.
// While the keys change, swapKeys keeps a pair only between the keys its
// two cities held before the swap, so no request joins one city's new key
// to the other's old one, and the list in force comes back whole when the
// reload ends. New pairs open last, and only when the pin scan and the
// registry copy were both whole: a read that is not whole may retain a
// retiring key, and no new pair may join a key whose absence is unconfirmed.
// Otherwise every new pair is held, also when the fault is in another city's
// pin or in the registry, and the log line counts the held pairs, until a
// reload whose reads are whole.
func (s *Server) refreshTrust(ctx context.Context) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	current := s.trusted.Load().pairs
	copied := readPairs(s.config.AllowedPairs)
	next := copied.pairs
	if copied.file == pairsBad {
		next = current
	}
	kept := maps.Clone(current)
	maps.DeleteFunc(kept, func(pair cityPair, _ bool) bool { return !next[pair] })
	if len(kept) < len(current) {
		s.setPairs(kept)
	}
	pinsWhole := s.refreshKeys()
	registryWhole := s.copyRegistry(ctx, pinsWhole)
	if pinsWhole && registryWhole {
		kept = next
	}
	s.setPairs(kept)
	s.logPairs(copied, current)
}

// logPairs writes one line for a bad copy, and one for a good copy that
// opened, closed or held a pair or found the file in a new state. The line
// holds counts and fixed words only, never a city ID. before is the pairs
// in force before this read; held counts listed pairs not yet in force.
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
	held := len(copied.pairs) - len(after)
	if copied.file == s.pairsLogged && added == 0 && removed == 0 && held == 0 {
		return
	}
	s.pairsLogged = copied.file
	if copied.file != pairsListed {
		s.logger.Printf("allowed pairs copy none file=%q removed=%d", copied.file, removed)
		return
	}
	s.logger.Printf("allowed pairs copy good listed=%d added=%d removed=%d held=%d", len(copied.pairs), added, removed, held)
}
