package relay

import (
	"bufio"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"strings"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

type cityPair [2]string

func unorderedPair(a, b string) cityPair {
	if a > b {
		a, b = b, a
	}
	return cityPair{a, b}
}

// readPairs reads one complete operator copy. A missing or empty file
// permits only hub pairs. An unreadable or malformed copy replaces nothing.
func readPairs(dir string) (map[cityPair]bool, error) {
	// Match the trust directory's signing-key rules. Only the operator
	// may supply this file, and it must stay inside the directory.
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close() //nolint:errcheck // Read-only directory handle.
	parent, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	if parent.Mode().Perm()&0o002 != 0 {
		return nil, errors.New("world-writable keys directory")
	}
	const name = "allowed-pairs"
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close() //nolint:errcheck // Read-only pair list.
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) || opened.Mode().Perm()&0o002 != 0 {
		return nil, errors.New("file changed during open or is world-writable")
	}
	return parsePairs(file)
}

func parsePairs(file io.Reader) (map[cityPair]bool, error) {
	pairs := make(map[cityPair]bool)
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		ids := strings.Fields(lines.Text())
		if len(ids) == 0 {
			continue
		}
		if len(ids) != 2 || !envelope.ValidCityID(ids[0]) || !envelope.ValidCityID(ids[1]) || ids[0] == ids[1] {
			return nil, errors.New("invalid city pair")
		}
		pairs[unorderedPair(ids[0], ids[1])] = true
	}
	return pairs, lines.Err()
}

func (s *Server) loadPairs() map[cityPair]bool {
	pairs, err := readPairs(s.config.KeysDir)
	if err != nil {
		kept := s.trusted.Load().pairs
		s.logger.Printf("allowed pairs copy bad kept=%d", len(kept))
		return kept
	}
	return pairs
}

func (s *Server) setPairs(pairs map[cityPair]bool) {
	set := *s.trusted.Load()
	set.pairs = pairs
	s.trusted.Store(&set)
}

// refreshTrust closes removed pairs before admitting keys and opens new
// pairs only after key removals. Requests during the registry read can
// use only pairs present in both copies.
func (s *Server) refreshTrust(ctx context.Context) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	current := s.trusted.Load().pairs
	next := s.loadPairs()
	changed := !maps.Equal(current, next)
	if changed {
		kept := maps.Clone(current)
		maps.DeleteFunc(kept, func(pair cityPair, _ bool) bool { return !next[pair] })
		s.setPairs(kept)
	}
	// An incomplete scan may retain a retiring pin. Do not grant that
	// key a new pair while its absence is unconfirmed.
	admit := s.refreshKeys()
	s.copyRegistry(ctx, admit)
	if changed && admit {
		s.setPairs(next)
	}
}
