package events

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/fsys"
)

// archiveTypesDir is the folder beside the event log that holds one summary per
// .gz archive: the event types in it. An archive never changes once rotation
// has installed it, so a reader that looks for one type can leave an archive
// closed when its summary rules the type out. The folder is disposable: a
// summary that is missing, about another file or damaged, which its checksum
// shows, is never used. The reader that asked for it reads the archive instead
// and writes the summary anew if it can and may (see WithoutSummaryWrites). A
// label that only the lost summary knew about costs one more read when it is
// next asked for.
const archiveTypesDir = "events-archive-types"

// archiveTypesVersion is written into every summary. Raise it when a summary's
// form or meaning changes, or when a line that was skipped as malformed starts
// to count as an event; summaries of another version are not used.
const archiveTypesVersion = 2

// archiveTypes is the summary of one archive that was read to its end without
// an error.
type archiveTypes struct {
	Version int `json:"version"`
	// Size, ModTime (Unix nanoseconds) and Mode identify the archive file the
	// summary was made from.
	Size    int64       `json:"size"`
	ModTime int64       `json:"mod_time"`
	Mode    os.FileMode `json:"mode"`
	// LastSeq maps every event type in the archive to its highest seq.
	LastSeq map[string]uint64 `json:"last_seq"`
	// Unlabeled answers Filter.WithoutLabel. For each label that was asked
	// about, it holds the types with at least one event that does not carry it.
	Unlabeled map[string]map[string]bool `json:"unlabeled,omitempty"`
	// Checksum covers every other field. A summary that was damaged on disk can
	// still be valid JSON about the right file, and would rule out an archive
	// that holds a match.
	Checksum string `json:"checksum"`
}

// checksum returns the Checksum that fits the other fields.
func (s archiveTypes) checksum() (string, error) {
	s.Checksum = ""
	data, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func newArchiveTypes(info os.FileInfo) archiveTypes {
	return archiveTypes{
		Version: archiveTypesVersion,
		Size:    info.Size(),
		ModTime: info.ModTime().UnixNano(),
		Mode:    info.Mode(),
		LastSeq: map[string]uint64{},
	}
}

// describes reports whether the summary was made from the file info belongs to.
func (s archiveTypes) describes(info os.FileInfo) bool {
	return s.Version == archiveTypesVersion && s.LastSeq != nil &&
		s.Size == info.Size() && s.ModTime == info.ModTime().UnixNano() && s.Mode == info.Mode()
}

// rulesOut reports whether the summary proves that no event of the archive
// matches filter, which must name a type.
func (s archiveTypes) rulesOut(filter Filter) bool {
	last, held := s.LastSeq[filter.Type]
	if !held || (filter.AfterSeq > 0 && last <= filter.AfterSeq) {
		return true
	}
	unlabeled, asked := s.Unlabeled[filter.WithoutLabel]
	return asked && !unlabeled[filter.Type]
}

// answers reports whether the summary was made with filter's label in mind, so
// that another whole read of the archive would add nothing to it.
func (s archiveTypes) answers(filter Filter) bool {
	_, asked := s.Unlabeled[filter.WithoutLabel]
	return asked || filter.WithoutLabel == ""
}

// add counts one event of the archive.
func (s archiveTypes) add(e Event) {
	if last, held := s.LastSeq[e.Type]; !held || e.Seq > last {
		s.LastSeq[e.Type] = e.Seq
	}
	for label, types := range s.Unlabeled {
		if !types[e.Type] && !payloadHasLabel(e.Payload, label) {
			types[e.Type] = true
		}
	}
}

// WithoutSummaryWrites returns p for a caller that may only read. Its List
// answers from the archive summaries as p's does, but neither writes nor
// removes one: an archive without a good summary is read on every call, until a
// caller that may write has listed it. Only a FileRecorder keeps summaries; any
// other provider is returned as it is.
func WithoutSummaryWrites(p Provider) Provider {
	if r, ok := p.(*FileRecorder); ok {
		return summaryReader{r}
	}
	return p
}

// summaryReader is a FileRecorder whose List leaves the archive summaries alone.
type summaryReader struct{ *FileRecorder }

// List implements Provider. See WithoutSummaryWrites.
func (r summaryReader) List(filter Filter) ([]Event, error) {
	return r.list(filter, false)
}

// readFilteredByType is ReadFiltered for a filter that names a type. It opens
// an archive only when no summary rules the type out. With keep, it leaves a
// summary of each archive it had to read. A summary that cannot be written
// costs the next reader time, never an event, so it is reported to stderr and
// the read goes on.
func readFilteredByType(path string, filter Filter, keep bool, stderr io.Writer) ([]Event, error) {
	dir := filepath.Join(filepath.Dir(path), archiveTypesDir)
	var wrote bool
	var writeErr error
	result, _, err := readFilteredTracked(path, filter, func(archive string, filter Filter, fn func(Event) bool) error {
		summary, err := streamArchiveByType(dir, archive, filter, keep, fn)
		if err != nil || summary == nil || writeErr != nil {
			return err
		}
		writeErr = writeArchiveTypes(dir, archive, *summary)
		wrote = wrote || writeErr == nil
		return nil
	})
	if wrote {
		writeErr = errors.Join(writeErr, pruneArchiveTypes(dir))
	}
	if writeErr != nil {
		fmt.Fprintf(stderr, "events: archive summaries in %q: %v\n", dir, writeErr) //nolint:errcheck // best-effort stderr
	}
	return result, err
}

// streamArchiveByType is streamArchive for a filter that names a type. It does
// not open an archive whose summary in dir rules the type out. With keep, when
// there is no summary that answers filter, it reads the whole archive and
// returns one.
func streamArchiveByType(dir, archive string, filter Filter, keep bool, fn func(Event) bool) (*archiveTypes, error) {
	before, err := os.Stat(archive)
	if err != nil {
		return nil, streamArchive(archive, filter, fn)
	}
	known, ok := readArchiveTypes(dir, archive, before)
	if ok && known.rulesOut(filter) {
		return nil, nil
	}
	if !keep || (ok && known.answers(filter)) {
		return nil, streamArchive(archive, filter, fn)
	}

	summary := newArchiveTypes(before)
	summary.Unlabeled = map[string]map[string]bool{}
	for label := range known.Unlabeled {
		summary.Unlabeled[label] = map[string]bool{}
	}
	if filter.WithoutLabel != "" {
		summary.Unlabeled[filter.WithoutLabel] = map[string]bool{}
	}
	whole := true
	// The empty filter delivers every event: the summary must count those
	// outside filter's seq window too. fn applies filter itself.
	err = streamArchive(archive, Filter{}, func(e Event) bool {
		summary.add(e)
		whole = fn(e)
		return whole
	})
	if err != nil || !whole {
		return nil, err
	}
	after, err := os.Stat(archive)
	if err != nil || !os.SameFile(before, after) || !summary.describes(after) {
		// Another file took the archive's place during the read. The events
		// delivered are those of the file that was opened, as in streamArchive.
		return nil, nil //nolint:nilerr // an archive that left after its read is no read error
	}
	return &summary, nil
}

func archiveTypesPath(dir, archive string) string {
	return filepath.Join(dir, filepath.Base(archive)+".json")
}

// readArchiveTypes returns the summary of the archive that info describes. ok
// is false when there is none that can be trusted.
func readArchiveTypes(dir, archive string, info os.FileInfo) (summary archiveTypes, ok bool) {
	data, err := os.ReadFile(archiveTypesPath(dir, archive))
	if err != nil {
		return archiveTypes{}, false
	}
	if err := json.Unmarshal(data, &summary); err != nil || !summary.describes(info) {
		return archiveTypes{}, false
	}
	if sum, err := summary.checksum(); err != nil || sum != summary.Checksum {
		return archiveTypes{}, false
	}
	return summary, true
}

func writeArchiveTypes(dir, archive string, summary archiveTypes) error {
	sum, err := summary.checksum()
	if err != nil {
		return fmt.Errorf("computing the checksum of the summary of %q: %w", filepath.Base(archive), err)
	}
	summary.Checksum = sum
	data, err := json.Marshal(summary)
	if err != nil {
		return fmt.Errorf("encoding the summary of %q: %w", filepath.Base(archive), err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating the folder: %w", err)
	}
	return fsys.WriteFileAtomic(fsys.OSFS{}, archiveTypesPath(dir, archive), data, 0o600)
}

// pruneArchiveTypes removes the summaries of archives that are gone.
func pruneArchiveTypes(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("listing summaries: %w", err)
	}
	for _, entry := range entries {
		// Cutting at the suffix covers a temp file of an interrupted write.
		stem, _, isSummary := strings.Cut(entry.Name(), ".gz.json")
		archive := stem + ".gz"
		if _, err := parseArchiveBasename(archive); !isSummary || err != nil {
			continue
		}
		if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), archive)); !os.IsNotExist(err) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("removing a summary without an archive: %w", err)
		}
	}
	return nil
}

// payloadHasLabel reports whether payload is a JSON bead that carries label.
func payloadHasLabel(payload json.RawMessage, label string) bool {
	if len(payload) == 0 {
		return false
	}
	var bead struct {
		Labels []string `json:"labels"`
	}
	if err := json.Unmarshal(payload, &bead); err != nil {
		return false
	}
	for _, l := range bead.Labels {
		if l == label {
			return true
		}
	}
	return false
}
