package events_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/events/eventstest"
)

const rareType = events.SessionDialogUnanswered

// history is a city's event log with real archives, made by real rotations.
type history struct {
	t    *testing.T
	dir  string
	path string
}

func newHistory(t *testing.T) history {
	t.Helper()
	dir := t.TempDir()
	return history{t: t, dir: dir, path: filepath.Join(dir, "events.jsonl")}
}

// rotate records evts and rotates them into one archive of their own.
func (h history) rotate(evts ...events.Event) {
	h.t.Helper()
	rec := h.open(&bytes.Buffer{})
	for _, e := range evts {
		rec.Record(e)
	}
	if result, err := rec.ForceRotate(); err != nil || !result.Rotated {
		h.t.Fatalf("ForceRotate = %+v, %v", result, err)
	}
	rec.WaitForRotations()
}

func (h history) record(evts ...events.Event) {
	h.t.Helper()
	rec := h.open(&bytes.Buffer{})
	for _, e := range evts {
		rec.Record(e)
	}
}

// open returns a recorder of its own, as every gc process has one.
func (h history) open(stderr *bytes.Buffer) *events.FileRecorder {
	h.t.Helper()
	rec, err := events.NewFileRecorder(h.path, stderr, events.WithoutStartupSweep())
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { rec.Close() }) //nolint:errcheck // test cleanup
	return rec
}

func (h history) list(filter events.Filter) ([]events.Event, error) {
	h.t.Helper()
	return h.open(&bytes.Buffer{}).List(filter)
}

func (h history) mustList(filter events.Filter) []events.Event {
	h.t.Helper()
	evts, err := h.list(filter)
	if err != nil {
		h.t.Fatalf("List(%+v): %v", filter, err)
	}
	return evts
}

func (h history) archives() []string {
	h.t.Helper()
	paths, err := filepath.Glob(filepath.Join(h.dir, "events.jsonl.archive-*.gz"))
	if err != nil {
		h.t.Fatal(err)
	}
	return paths
}

func (h history) summaries() []string {
	h.t.Helper()
	paths, err := filepath.Glob(filepath.Join(h.dir, "events-archive-types", "*"))
	if err != nil {
		h.t.Fatal(err)
	}
	return paths
}

// summaryFiles returns the contents of the summaries by file name.
func (h history) summaryFiles() map[string]string {
	h.t.Helper()
	files := map[string]string{}
	for _, path := range h.summaries() {
		data, err := os.ReadFile(path)
		if err != nil {
			h.t.Fatal(err)
		}
		files[filepath.Base(path)] = string(data)
	}
	return files
}

// opened returns how many archives one more List(filter) opens.
func (h history) opened(filter events.Filter) int {
	h.t.Helper()
	return eventstest.CountArchiveReads(h.t, h.dir, func() bool {
		_, err := h.list(filter)
		return err != nil
	})
}

func labeled(t *testing.T, labels ...string) json.RawMessage {
	t.Helper()
	payload, err := json.Marshal(map[string][]string{"labels": labels})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func created(subject string) events.Event {
	return events.Event{Type: events.BeadCreated, Actor: "test", Subject: subject}
}

func rare(subject string) events.Event {
	return events.Event{Type: rareType, Actor: "test", Subject: subject}
}

func TestListByTypeOpensNoArchiveTwiceForATypeItDoesNotHold(t *testing.T) {
	h := newHistory(t)
	for range 4 {
		h.rotate(created("a"), created("b"))
	}
	filter := events.Filter{Type: rareType}
	if got := h.mustList(filter); len(got) != 0 {
		t.Fatalf("List = %+v, want nothing", got)
	}

	if n := h.opened(filter); n != 0 {
		t.Errorf("a repeated List opened %d of 4 archives, want 0", n)
	}
	if n := h.opened(events.Filter{Type: events.MailSent}); n != 0 {
		t.Errorf("the first List for another absent type opened %d of 4 archives, want 0", n)
	}
	if n := h.opened(events.Filter{Type: events.BeadCreated}); n != 4 {
		t.Errorf("a List for a type every archive holds opened %d of 4 archives, want 4", n)
	}
}

func TestListByTypeFindsEveryEventAroundARotation(t *testing.T) {
	h := newHistory(t)
	h.rotate(created("a"), rare("before the first list"))
	h.rotate(created("b"))
	filter := events.Filter{Type: rareType}
	h.mustList(filter)
	h.rotate(rare("just before a rotation"))
	h.mustList(filter)
	h.record(rare("in the active log"))

	var got []string
	for _, e := range h.mustList(filter) {
		got = append(got, e.Subject)
	}
	want := "before the first list, just before a rotation, in the active log"
	if strings.Join(got, ", ") != want {
		t.Fatalf("List = %q, want %q", got, want)
	}
}

func TestListByTypeAfterSeqOpensOnlyArchivesWithALaterEvent(t *testing.T) {
	h := newHistory(t)
	// An event before the first of the type, because AfterSeq 0 asks for all.
	h.rotate(created("a"), rare("first"), created("b"))
	h.rotate(created("c"))
	first := h.mustList(events.Filter{Type: rareType})[0].Seq

	// The first archive ends above the cursor, but its last event of the type
	// is the one at the cursor.
	if n := h.opened(events.Filter{Type: rareType, AfterSeq: first}); n != 0 {
		t.Errorf("List after the last event of the type opened %d of 2 archives, want 0", n)
	}
	if n := h.opened(events.Filter{Type: rareType, AfterSeq: first - 1}); n != 1 {
		t.Errorf("List before the last event of the type opened %d of 2 archives, want 1", n)
	}
	h.rotate(rare("second"))
	got := h.mustList(events.Filter{Type: rareType, AfterSeq: first})
	if len(got) != 1 || got[0].Subject != "second" {
		t.Fatalf("List after %d = %+v, want the second event", first, got)
	}
}

func TestListByTypeAfterSeqHidesNoEarlierEventFromALaterList(t *testing.T) {
	h := newHistory(t)
	h.rotate(rare("early"), created("a"), created("b"))
	cursor := h.mustList(events.Filter{})[1].Seq

	if got := h.mustList(events.Filter{Type: events.BeadCreated, AfterSeq: cursor}); len(got) != 1 || got[0].Subject != "b" {
		t.Fatalf("List after %d = %+v, want the last event alone", cursor, got)
	}
	if got := h.mustList(events.Filter{Type: rareType}); len(got) != 1 {
		t.Fatalf("List from the start = %+v, want the event before %d", got, cursor)
	}
}

func TestListWithoutLabelOpensNoArchiveTwiceForLabeledEventsAlone(t *testing.T) {
	h := newHistory(t)
	bookkeeping := events.Event{Type: events.BeadClosed, Actor: "test", Payload: labeled(t, "order-run:x", "order-tracking")}
	work := events.Event{Type: events.BeadClosed, Actor: "test", Subject: "work", Payload: labeled(t, "work")}
	h.rotate(bookkeeping, bookkeeping)
	h.rotate(bookkeeping)
	filter := events.Filter{Type: events.BeadClosed, WithoutLabel: "order-tracking"}

	// A list that does not ask about the label must not settle the question.
	h.mustList(events.Filter{Type: events.BeadClosed})
	if got := h.mustList(filter); len(got) != 0 {
		t.Fatalf("List = %+v, want nothing", got)
	}
	if n := h.opened(filter); n != 0 {
		t.Errorf("a repeated List opened %d of 2 archives, want 0", n)
	}
	if n := h.opened(events.Filter{Type: events.BeadClosed, WithoutLabel: "other"}); n != 2 {
		t.Errorf("the first List for another label opened %d of 2 archives, want 2", n)
	}
	if n := h.opened(filter); n != 0 {
		t.Errorf("List opened %d of 2 archives after a List for another label, want 0", n)
	}

	h.rotate(bookkeeping, work, bookkeeping)
	if got := h.mustList(filter); len(got) != 1 || got[0].Subject != "work" {
		t.Fatalf("List = %+v, want the event without the label", got)
	}
	if n := h.opened(filter); n != 1 {
		t.Errorf("List opened %d of 3 archives, want the one with an event to deliver", n)
	}
	if got := h.mustList(events.Filter{Type: events.BeadClosed}); len(got) != 6 {
		t.Errorf("List without the label filter = %d events, want 6", len(got))
	}
}

func TestListByTypeReportsAnUnreadableArchiveEveryTime(t *testing.T) {
	h := newHistory(t)
	h.rotate(created("a"))
	h.rotate(created("b"), rare("hidden"))
	h.rotate(created("c"))
	damaged := h.archives()[1]
	whole, err := os.ReadFile(damaged)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"cut short": whole[:len(whole)-6],
		"not gzip":  []byte("garbage"),
		"empty":     nil,
	} {
		if err := os.WriteFile(damaged, data, 0o644); err != nil {
			t.Fatal(err)
		}
		for i := range 2 {
			if evts, err := h.list(events.Filter{Type: rareType}); err == nil {
				t.Errorf("%s: List %d = %+v without an error, want the archive's read error", name, i+1, evts)
			} else if !strings.Contains(err.Error(), filepath.Base(damaged)) {
				t.Errorf("%s: List %d error %q does not name the archive", name, i+1, err)
			}
		}
	}

	if err := os.WriteFile(damaged, whole, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := h.mustList(events.Filter{Type: rareType}); len(got) != 1 || got[0].Subject != "hidden" {
		t.Fatalf("List after the repair = %+v, want the hidden event", got)
	}
}

func TestListByTypeReportsAnArchiveThatLostItsPermissions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	h := newHistory(t)
	h.rotate(created("a"))
	h.mustList(events.Filter{Type: rareType})
	if err := os.Chmod(h.archives()[0], 0); err != nil {
		t.Fatal(err)
	}
	if evts, err := h.list(events.Filter{Type: rareType}); err == nil {
		t.Fatalf("List = %+v without an error, want the archive's read error", evts)
	}
}

func TestListByTypeReadsAnArchiveThatChanged(t *testing.T) {
	h := newHistory(t)
	h.rotate(created("a"))
	h.mustList(events.Filter{Type: rareType})

	other := newHistory(t)
	other.rotate(rare("restored"), created("a"))
	data, err := os.ReadFile(other.archives()[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.archives()[0], data, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := h.mustList(events.Filter{Type: rareType}); len(got) != 1 {
		t.Fatalf("List = %+v, want the event of the changed archive", got)
	}
}

func TestListByTypeReadsTheArchiveWhenItsSummaryIsNoGood(t *testing.T) {
	h := newHistory(t)
	h.rotate(rare("kept"))
	filter := events.Filter{Type: rareType}
	h.mustList(filter)
	summaries := h.summaries()
	if len(summaries) != 1 {
		t.Fatalf("summaries = %q, want one", summaries)
	}
	good, err := os.ReadFile(summaries[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sealed(t, good), good) {
		t.Fatalf("summary %q does not carry the checksum of its other fields", good)
	}
	// Whole summaries about this very archive that leave the event out.
	leavesOut := edited(t, good, `"`+rareType+`"`, `"another.type"`)
	otherVersion := sealed(t, edited(t, leavesOut, `"version":2`, `"version":3`))
	noChecksum := checksumField.ReplaceAll(leavesOut, nil)
	for name, data := range map[string][]byte{
		"empty":            nil,
		"cut short":        good[:len(good)/2],
		"no fields":        []byte("{}"),
		"null":             []byte("null"),
		"other version":    otherVersion,
		"no checksum":      noChecksum,
		"before checksums": edited(t, noChecksum, `"version":2`, `"version":1`),
	} {
		if err := os.WriteFile(summaries[0], data, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := h.mustList(filter); len(got) != 1 {
			t.Errorf("%s: List = %+v, want the event", name, got)
		}
		if now, err := os.ReadFile(summaries[0]); err != nil || !bytes.Equal(now, good) {
			t.Errorf("%s: summary = %q, %v; want it written anew", name, now, err)
		}
	}
}

// checksumField is the checksum of a summary, its last field.
var checksumField = regexp.MustCompile(`,"checksum":"[^"]*"`)

// edited replaces the one place where old stands in a summary.
func edited(t *testing.T, summary []byte, old, now string) []byte {
	t.Helper()
	if n := bytes.Count(summary, []byte(old)); n != 1 {
		t.Fatalf("summary %q holds %q %d times, want once", summary, old, n)
	}
	return bytes.Replace(summary, []byte(old), []byte(now), 1)
}

// sealed gives a summary the checksum that fits its other fields.
func sealed(t *testing.T, summary []byte) []byte {
	t.Helper()
	if !checksumField.Match(summary) {
		t.Fatalf("summary %q has no checksum", summary)
	}
	sum := sha256.Sum256(checksumField.ReplaceAll(summary, []byte(`,"checksum":""`)))
	return checksumField.ReplaceAll(summary, []byte(`,"checksum":"`+hex.EncodeToString(sum[:])+`"`))
}

func TestListByTypeFindsTheEventWhenItsSummaryIsDamagedButValidJSON(t *testing.T) {
	h := newHistory(t)
	h.rotate(created("a"), created("b"), rare("kept"))
	filter := events.Filter{Type: rareType, WithoutLabel: "order-tracking"}
	kept := h.mustList(filter)
	if len(kept) != 1 {
		t.Fatalf("List = %+v, want the event", kept)
	}
	last := kept[0].Seq
	filter.AfterSeq = last - 1
	summaries := h.summaries()
	if len(summaries) != 1 {
		t.Fatalf("summaries = %q, want one", summaries)
	}
	good, err := os.ReadFile(summaries[0])
	if err != nil {
		t.Fatal(err)
	}

	lastSeq := fmt.Sprintf(`%q:%d`, rareType, last)
	for _, damage := range []struct{ name, old, now string }{
		{"another type name in last_seq", lastSeq, fmt.Sprintf(`%q:%d`, "session.dialog_unanswereD", last)},
		{"a lower number in last_seq", lastSeq, fmt.Sprintf(`%q:%d`, rareType, last-1)},
		{"a missing entry in unlabeled", `,"` + rareType + `":true`, ``},
	} {
		t.Run(damage.name, func(t *testing.T) {
			h := history{t: t, dir: h.dir, path: h.path}
			if err := os.WriteFile(summaries[0], edited(t, good, damage.old, damage.now), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := h.mustList(filter); len(got) != 1 || got[0].Subject != "kept" {
				t.Errorf("List = %+v, want the event", got)
			}
			if now, err := os.ReadFile(summaries[0]); err != nil || !bytes.Equal(now, good) {
				t.Errorf("summary = %q, %v; want it written anew as %q", now, err, good)
			}
			if n := h.opened(events.Filter{Type: events.MailSent, WithoutLabel: "order-tracking"}); n != 0 {
				t.Errorf("a List for an absent type opened %d of 1 archives after the repair, want 0", n)
			}
		})
	}
}

func TestListWithoutSummaryWritesUsesTheSummariesAndLeavesThemAlone(t *testing.T) {
	h := newHistory(t)
	filter := events.Filter{Type: rareType}
	h.rotate(created("a"))
	h.rotate(created("b"))
	h.rotate(created("c"), rare("behind a damaged summary"))
	h.mustList(filter)
	if err := os.Remove(h.archives()[0]); err != nil {
		t.Fatal(err)
	}
	damaged := h.summaries()[2]
	good, err := os.ReadFile(damaged)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(damaged, edited(t, good, `"`+rareType+`"`, `"another.type"`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.rotate(created("d"), rare("without a summary"))
	before := h.summaryFiles()

	reader := events.WithoutSummaryWrites(h.open(&bytes.Buffer{}))
	got, err := reader.List(filter)
	if err != nil || len(got) != 2 {
		t.Errorf("List = %+v, %v; want both events", got, err)
	}
	if now := h.summaryFiles(); !maps.Equal(now, before) {
		t.Errorf("summaries = %q, want them as they were: %q", now, before)
	}
	n := eventstest.CountArchiveReads(t, h.dir, func() bool {
		_, err := reader.List(filter)
		return err != nil
	})
	if n != 2 {
		t.Errorf("List opened %d of 3 archives, want all but the one with a whole summary", n)
	}

	if got := h.mustList(filter); len(got) != 2 {
		t.Errorf("a List that may write = %+v, want both events", got)
	}
	if now := h.summaryFiles(); len(now) != 3 || now[filepath.Base(damaged)] != string(good) {
		t.Errorf("summaries = %q, want one for each of the 3 archives and %q anew", now, good)
	}
}

func TestWithoutSummaryWritesReturnsAnotherProviderAsItIs(t *testing.T) {
	fake := events.NewFake()
	if got := events.WithoutSummaryWrites(fake); got != events.Provider(fake) {
		t.Errorf("WithoutSummaryWrites(fake) = %v, want the fake", got)
	}
	if got := events.WithoutSummaryWrites(nil); got != nil {
		t.Errorf("WithoutSummaryWrites(nil) = %v, want nil", got)
	}
}

func TestListByTypeKeepsItsProgressWhenALaterArchiveFails(t *testing.T) {
	h := newHistory(t)
	h.rotate(created("a"))
	h.rotate(created("b"))
	h.rotate(created("c"))
	if err := os.WriteFile(h.archives()[2], []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.list(events.Filter{Type: rareType}); err == nil {
		t.Fatal("List succeeded over a damaged archive")
	}
	if got := h.summaries(); len(got) != 2 {
		t.Fatalf("summaries = %q, want one for each archive that was read", got)
	}
}

func TestListByTypeDropsTheSummaryOfARemovedArchive(t *testing.T) {
	h := newHistory(t)
	h.rotate(created("a"))
	h.rotate(created("b"))
	h.mustList(events.Filter{Type: rareType})
	gone := h.archives()[0]
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	h.rotate(created("c"))
	h.mustList(events.Filter{Type: rareType})

	got := h.summaries()
	if len(got) != 2 {
		t.Fatalf("summaries = %q, want one for each of the 2 archives", got)
	}
	for _, path := range got {
		if strings.HasPrefix(filepath.Base(path), filepath.Base(gone)) {
			t.Errorf("summary %q outlived its archive", path)
		}
	}
}

func TestListByTypeAnswersWhenNoSummaryCanBeWritten(t *testing.T) {
	h := newHistory(t)
	h.rotate(created("a"), rare("kept"))
	h.rotate(created("b"))
	if err := os.WriteFile(filepath.Join(h.dir, "events-archive-types"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	got, err := h.open(&stderr).List(events.Filter{Type: rareType})
	if err != nil || len(got) != 1 {
		t.Fatalf("List = %+v, %v; want the event", got, err)
	}
	if n := strings.Count(stderr.String(), "\n"); n != 1 || !strings.Contains(stderr.String(), "events-archive-types") {
		t.Errorf("stderr = %q, want one line that names the folder", stderr.String())
	}
}

func TestListWritesNoSummaryWithoutNeed(t *testing.T) {
	h := newHistory(t)
	h.record(created("a"))
	h.mustList(events.Filter{Type: rareType})
	if _, err := os.Stat(filepath.Join(h.dir, "events-archive-types")); !os.IsNotExist(err) {
		t.Fatalf("a log without archives has a summary folder (stat: %v)", err)
	}

	h.rotate(created("b"))
	reader := events.NewReadOnlyFileProvider(h.path, &bytes.Buffer{})
	defer reader.Close() //nolint:errcheck // test cleanup
	if _, err := reader.List(events.Filter{Type: rareType}); err != nil {
		t.Fatal(err)
	}
	h.mustList(events.Filter{})
	h.mustList(events.Filter{Type: events.BeadCreated, Limit: 1})
	if got := h.summaries(); len(got) != 0 {
		t.Fatalf("summaries = %q, want none from a read-only provider, a list of all types or a limited list", got)
	}
}
