package session

import (
	"errors"
	"fmt"

	"github.com/gastownhall/gascity/internal/beads"
)

const sessionKeyMetadataKey = "session_key"

// CompareAndSwapSessionKey sets the session_key of session id to next only
// while the bead still holds expected, and returns the key the bead holds
// afterwards: next when the swap landed, the newer key when another writer
// changed it first. A lost race is not an error; the newer key stands.
// expected == "" matches an absent or empty key.
//
// The compare and the write are one store operation when the backing store
// offers a metadata compare-and-set (beads.MetadataCASWriter). A store that
// cannot (beads.ErrConditionalWriteUnsupported) gets a read, a compare and a
// plain write: a key written between that read and that write is lost there,
// as it was for every writer of this key before the swap existed.
func (s *Store) CompareAndSwapSessionKey(id, expected, next string) (string, error) {
	if writer, ok := beads.MetadataCASWriterFor(s.store); ok {
		swapped, err := writer.CompareAndSetMetadataKey(id, sessionKeyMetadataKey, expected, next)
		switch {
		case err == nil && swapped:
			return next, nil
		case err == nil:
			return s.currentSessionKey(id)
		case !errors.Is(err, beads.ErrConditionalWriteUnsupported):
			return "", fmt.Errorf("swapping session key of %q: %w", id, err)
		}
	}
	current, err := s.currentSessionKey(id)
	if err != nil {
		return "", err
	}
	if current != expected {
		return current, nil
	}
	if err := s.setMetadataValue(id, sessionKeyMetadataKey, next); err != nil {
		return "", fmt.Errorf("writing session key of %q: %w", id, err)
	}
	return next, nil
}

func (s *Store) currentSessionKey(id string) (string, error) {
	info, err := s.GetLive(id) // the other writer can be another process
	if err != nil {
		return "", fmt.Errorf("reading session key of %q: %w", id, err)
	}
	return info.SessionKey, nil
}
