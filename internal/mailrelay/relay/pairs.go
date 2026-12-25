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

// same says whether c and other are the same copy: the same state of the
// file, the same pairs and, for a bad copy, the same reason.
func (c pairsCopy) same(other pairsCopy) bool {
	return c.file == other.file && c.reason == other.reason && maps.Equal(c.pairs, other.pairs)
}

// nextPairs returns the pairs that Open or a reload puts in force, from
// inForce, the pairs in force before it, and the copies of the list it read,
// in the order read: the first before any read of the keys, the last after
// every read of the keys, pinned and registry, and any between them after
// one of those reads. Each good copy closes the pairs it drops. When the
// reads of the keys were whole, the pairs every copy lists open, provided no
// copy is bad: a bad copy on any read opens nothing. A pair thus opens only
// when the list named it before and after every read of the keys, so one
// change of the list, the keys directory or the registry during the reads
// never joins a key of one state to a pair of another. Among the copies read
// after the pin scan is one of the keys directory's own list from the
// directory the pins came from (readAfterPins), so a keys directory link
// switched to another release before the pin scan and back after it, or
// switched any number of times, never joins one release's list to another's
// pins.
// Not closed: changes made in place in one keys directory during the reads,
// such as its list emptied and a pin written, then both put back; the keys
// directory is the operator's own, and the deployed image carries it
// read-only.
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
// system resolves the directory's links before any "..", as the pin scan does
// for the keys directory.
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

// readAfterPins returns the copies of the list that Open and a reload read
// just after the pin scan, in the order read. The keys directory's own list
// is read first in keysRead, the directory that scan read with its links
// resolved, so that a pair opens only when the list of the release the pins
// came from names it, however the keys directory's links change during the
// reads. Then the list is read at pairsAt, as every other read is; when both
// reads found the same copy, as they do while the keys directory stays put,
// it is returned once. A list of its own is outside the keys directory, and
// with no keysRead the scan read no pin, so either is read at pairsAt only.
func (s *Server) readAfterPins(keysRead string) []pairsCopy {
	if s.config.AllowedPairs != "" || keysRead == "" {
		return []pairsCopy{readPairs(s.pairsAt)}
	}
	pinned := readPairs(pairsLocation{dir: keysRead, name: pairsFileName})
	at := readPairs(s.pairsAt)
	if pinned.same(at) {
		return []pairsCopy{at}
	}
	return []pairsCopy{pinned, at}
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

// openPairs publishes Open's keys with the pairs of the copies of the list
// Open read, beforePins and then later: just before its pin scan, just after
// it (readAfterPins), and after its registry copy, which Open reads after the
// pins. Open's reads of the keys are whole and hold no retired key, so every
// pair all the copies list whose two cities hold a key opens (nextPairs). A
// bad copy opens nothing. The line reports the copy read last, after the
// registry, and a bad copy read before a good last copy writes its own line
// ahead of it when it kept a pair from opening (logPairs). A relay that finds
// no file logs nothing, as a relay before the list did.
func (s *Server) openPairs(beforePins pairsCopy, later ...pairsCopy) {
	s.pairsLogged = pairsMissing
	s.publishStaged(nextPairs(nil, true, beforePins, later...))
	s.logPairs(nil, true, append([]pairsCopy{beforePins}, later...)...)
}

// refreshTrust re-reads the pair list, the registry, the pinned keys and the
// pair list again, and publishes the new keys and pairs in one step. Pairs
// the first copy drops close first, before the slow registry read. The keys
// then change at once, after every read, so no request joins one city's new
// key to another's old one, and none is refused a listed pair whose two
// cities already hold their new keys. The registry is read before the pins
// so that the pins published are the freshest the reload can see; the pins
// still decide which registry keys count. The list is read again right after
// the pins, also from the directory the pins came from when it is the keys
// directory's own (readAfterPins), so a pair opens only when the list named
// it on both sides of the pin scan: for one change of state during the reads,
// and for a keys directory link switched any number of times, the pairs are
// checked against the keys directory the pins were read from (nextPairs).
//
// Only pairs that can pass are in force. A pair that could not pass before
// the reload starts passing only when every copy of the list is good and
// lists it, on a reload whose pin scan and registry copy were both whole: a
// read that is not whole may retain a retiring key, no new pair may join a
// key whose absence is unconfirmed, and a bad copy, on any read, changes
// nothing in force. Otherwise such a pair is held, also when the fault is in
// another city's pin or in the registry, and also when it was listed before
// one of its cities held a key. The pair line reports the copy read last,
// after the pins, and when the copies differ in kind, good and bad, each
// earlier copy writes its own line ahead of it when it changed what is in
// force (logPairs).
func (s *Server) refreshTrust(ctx context.Context) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	current := s.trusted.Load().pairs
	before := readPairs(s.pairsAt)
	if kept := before.keep(current); len(kept) < len(current) {
		s.setPairs(kept)
	}
	listed, readErr := s.readRegistry(ctx)
	keysRead, pinsWhole := s.refreshKeys()
	afterPins := s.readAfterPins(keysRead)
	registryWhole := s.copyRegistry(ctx, listed, readErr, pinsWhole)
	whole := pinsWhole && registryWhole
	s.publishStaged(nextPairs(current, whole, before, afterPins...))
	s.logPairs(current, whole, append([]pairsCopy{before}, afterPins...)...)
}

// logPairs writes the pair lines of Open or a reload once its publish is in
// force. before is the pairs in force before it, whole says whether its
// reads of the keys were whole, and copies are the copies of the list it
// read, in the order read. The lines count only the pairs the list decides
// (listDecided): the hub's pairs pass whatever the list says.
//
// The copy read last writes its line as it always has: a bad copy always,
// and a good copy when it opened, closed or held a pair or found the file in
// a new state. A good copy that changes none of these is silent, so a pair
// held for a city with no key logs when it is first held and when it opens,
// not on every reload between.
//
// When the copies differ in kind, a good copy beside a bad one, each earlier
// copy of the other kind that changed what is in force writes its own line
// first, in the order read: a good copy that closed a pair, or a bad copy
// that kept from opening a pair every good copy lists. So the reason of a
// bad copy that held back a pair, and a pair a good copy closed, are logged
// whichever copy was read last. An earlier copy's line counts what that copy
// did (reportEarlier); the last copy's line counts what Open or the reload
// did as a whole.
func (s *Server) logPairs(before map[cityPair]bool, whole bool, copies ...pairsCopy) {
	set := s.trusted.Load()
	hub := s.config.Hub
	before, after := listDecided(before, hub), listDecided(set.pairs, hub)
	last := copies[len(copies)-1]
	for _, copied := range copies[:len(copies)-1] {
		if (copied.file == pairsBad) != (last.file == pairsBad) && changedInForce(copied, before, whole, copies, set, hub) {
			s.logger.Print(reportEarlier(copied, before, after, hub).line())
		}
	}
	report := reportPairs(last, before, after, hub)
	if last.file == pairsBad {
		s.pairsLogged = pairsBad
	} else {
		if last.file == s.pairsLogged && report.added == 0 && report.removed == 0 && maps.Equal(report.held, s.heldLogged) {
			return
		}
		s.pairsLogged, s.heldLogged = last.file, report.held
	}
	s.logger.Print(report.line())
}

// holds says whether city is one of the pair's two cities.
func (p cityPair) holds(city string) bool { return p[0] == city || p[1] == city }

// listDecided returns the pairs of pairs that the list decides: every pair
// but the hub's, which passes whatever the list says (Server.pair). A pair
// line counts only these.
func listDecided(pairs map[cityPair]bool, hub string) map[cityPair]bool {
	decided := maps.Clone(pairs)
	maps.DeleteFunc(decided, func(pair cityPair, _ bool) bool { return pair.holds(hub) })
	return decided
}

// changedInForce says whether copied, a copy read beside copies of the other
// kind, changed what is in force: a good copy that dropped a pair in force
// before, or a bad copy that kept from opening a pair that every good copy
// lists and whose two cities hold a key in set, after reads of the keys that
// were whole. before holds only the pairs the list decides, and a hub pair
// changes nothing in force.
func changedInForce(copied pairsCopy, before map[cityPair]bool, whole bool, copies []pairsCopy, set *trust, hub string) bool {
	if copied.file != pairsBad {
		return closedBy(copied, before) > 0
	}
	good := slices.DeleteFunc(slices.Clone(copies), func(c pairsCopy) bool { return c.file == pairsBad })
	if len(good) == 0 {
		return false
	}
	for pair := range nextPairs(before, whole, good[0], good[1:]...) {
		if !pair.holds(hub) && set.keys[pair[0]] != nil && set.keys[pair[1]] != nil && !set.pairs[pair] {
			return true
		}
	}
	return false
}

// closedBy counts the pairs of before that copied, a good copy, drops. A
// good copy closes each pair it drops, whichever read it is (nextPairs).
func closedBy(copied pairsCopy, before map[cityPair]bool) int {
	closed := 0
	for pair := range before {
		if !copied.pairs[pair] {
			closed++
		}
	}
	return closed
}

// pairsReport is what a pair line says of one copy of the list. It counts
// the pairs the list decides that can pass, never the hub's: kept is the
// pairs in force after the publish, added and removed count the pairs that
// started and stopped passing, and held the pairs the copy lists that cannot
// pass yet.
type pairsReport struct {
	copied         pairsCopy
	kept           int
	added, removed int
	held           map[cityPair]bool
}

// reportPairs reports copied, the copy read last, for Open or the reload as a
// whole: before is the pairs the list decided in force before it, and after
// the pairs it decides in force once it has published. A hub pair the copy
// lists is never held.
func reportPairs(copied pairsCopy, before, after map[cityPair]bool, hub string) pairsReport {
	report := pairsReport{copied: copied, kept: len(after), held: make(map[cityPair]bool)}
	for pair := range after {
		if !before[pair] {
			report.added++
		}
	}
	for pair := range before {
		if !after[pair] {
			report.removed++
		}
	}
	for pair := range copied.pairs {
		if !pair.holds(hub) && !after[pair] {
			report.held[pair] = true
		}
	}
	return report
}

// reportEarlier reports copied, a copy read before the last beside a copy of
// the other kind, for what that copy did itself. Beside a bad copy no pair
// opens, so added is none, and removed counts the pairs a good copy closed:
// those in force before that it drops. A bad copy closes nothing. A pair that
// stopped passing in the same Open or reload because one of its cities lost
// its key is counted on the last copy's line only. kept and held say what is
// in force after the publish, as on the last copy's line.
func reportEarlier(copied pairsCopy, before, after map[cityPair]bool, hub string) pairsReport {
	report := reportPairs(copied, before, after, hub)
	report.added, report.removed = 0, 0
	if copied.file != pairsBad {
		report.removed = closedBy(copied, before)
	}
	return report
}

// line is the report's log line. It holds counts and fixed words only, never
// a city ID: a bad copy's reason is a fixed phrase. listed counts every pair
// the copy names, the hub's among them.
func (r pairsReport) line() string {
	switch r.copied.file {
	case pairsBad:
		return fmt.Sprintf("allowed pairs copy bad kept=%d reason=%q", r.kept, r.copied.reason)
	case pairsListed:
		return fmt.Sprintf("allowed pairs copy good listed=%d added=%d removed=%d held=%d", len(r.copied.pairs), r.added, r.removed, len(r.held))
	default:
		return fmt.Sprintf("allowed pairs copy none file=%q removed=%d", r.copied.file, r.removed)
	}
}
