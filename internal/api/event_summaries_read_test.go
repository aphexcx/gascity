package api

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/orders"
)

const rareEventType = "test.rare"

// summaryCity is a city with one event order. Its event log has an archive
// without a summary, and a summary whose archive is gone: a reader that keeps
// summaries would write the one and remove the other.
type summaryCity struct {
	*fakeState
	log string
}

func newSummaryCity(t *testing.T) summaryCity {
	t.Helper()
	c := summaryCity{fakeState: newFakeState(t), log: filepath.Join(t.TempDir(), "events.jsonl")}
	c.autos = []orders.Order{{Name: "report", Trigger: "event", On: rareEventType, Exec: "scripts/report.sh"}}
	rec, err := events.NewFileRecorder(c.log, io.Discard, events.WithoutStartupSweep())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rec.Close() }) //nolint:errcheck // test cleanup
	c.eventProv = rec
	record := func(types ...string) {
		for _, typ := range types {
			if err := rec.RecordAck(events.Event{Type: typ, Actor: "test"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	rotate := func() {
		if result, err := rec.ForceRotate(); err != nil || !result.Rotated {
			t.Fatalf("ForceRotate = %+v, %v", result, err)
		}
		rec.WaitForRotations()
	}

	record("test.noise")
	rotate()
	if _, err := rec.List(events.Filter{Type: rareEventType}); err != nil {
		t.Fatal(err)
	}
	archives, err := filepath.Glob(c.log + ".archive-*.gz")
	if err != nil || len(archives) != 1 {
		t.Fatalf("archives = %q, %v; want one", archives, err)
	}
	if err := os.Remove(archives[0]); err != nil {
		t.Fatal(err)
	}
	record("test.noise", rareEventType)
	rotate()
	record(rareEventType)
	if got := c.summaries(t); len(got) != 1 {
		t.Fatalf("summaries = %q, want the one whose archive is gone", got)
	}
	return c
}

// summaries returns the summary folder's files with their contents.
func (c summaryCity) summaries(t *testing.T) map[string]string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(c.log), "events-archive-types", "*"))
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string]string, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		files[filepath.Base(path)] = string(data)
	}
	return files
}

// get returns the body of a read that carries no grant, and fails the test when
// the read changed the summary folder.
func (c summaryCity) get(t *testing.T, sm *SupervisorMux, path string) []byte {
	t.Helper()
	before := c.summaries(t)
	w := httptest.NewRecorder()
	wrapTestSupervisorMiddleware(sm).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, %s", path, w.Code, w.Body)
	}
	if after := c.summaries(t); !maps.Equal(after, before) {
		t.Errorf("GET %s changed the summary folder: %q, before %q", path, after, before)
	}
	return w.Body.Bytes()
}

// wantAllCitiesEvents reads the events of all cities.
func (c summaryCity) wantAllCitiesEvents(t *testing.T, sm *SupervisorMux) {
	t.Helper()
	stored, err := events.ReadFiltered(c.log, events.Filter{Type: rareEventType})
	if err != nil || len(stored) != 2 {
		t.Fatalf("ReadFiltered = %+v, %v; want one archived and one active event", stored, err)
	}
	var body struct {
		Items []struct {
			Seq uint64 `json:"seq"`
		} `json:"items"`
	}
	if err := json.Unmarshal(c.get(t, sm, "/v0/events?type="+rareEventType), &body); err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(body.Items, stored, func(got struct {
		Seq uint64 `json:"seq"`
	}, want events.Event,
	) bool {
		return got.Seq == want.Seq
	}) {
		t.Errorf("events of all cities = %+v, want those of %+v", body.Items, stored)
	}
}

// wantOrderDue checks the city's orders.
func (c summaryCity) wantOrderDue(t *testing.T, sm *SupervisorMux) {
	t.Helper()
	want := "event: 2 " + rareEventType + " event(s)"
	if body := c.get(t, sm, cityURL(c.fakeState, "/orders/check")); !strings.Contains(string(body), want) {
		t.Errorf("order check = %s, want %q", body, want)
	}
}

func (c summaryCity) mux(readOnly bool) *SupervisorMux {
	return NewSupervisorMux(&stateCityResolver{state: c.fakeState}, nil, readOnly, "test", "", time.Now())
}

func TestReadWithoutAGrantLeavesTheArchiveSummariesAlone(t *testing.T) {
	t.Run("events of all cities beside reads that need a grant", func(t *testing.T) {
		c := newSummaryCity(t)
		pub, _ := mustKeypair(t)
		c.wantAllCitiesEvents(t, c.mux(false).WithReadAuth(newTestReadVerifier(t, pub, time.Now())))
	})
	t.Run("order check where no read needs a grant", func(t *testing.T) {
		c := newSummaryCity(t)
		c.wantOrderDue(t, c.mux(false))
	})
}

func TestReadOnAReadOnlyListenerLeavesTheArchiveSummariesAlone(t *testing.T) {
	t.Run("events of all cities", func(t *testing.T) {
		c := newSummaryCity(t)
		c.wantAllCitiesEvents(t, c.mux(true))
	})
	t.Run("order check", func(t *testing.T) {
		c := newSummaryCity(t)
		c.wantOrderDue(t, c.mux(true))
	})
	t.Run("events of one city", func(t *testing.T) {
		c := newSummaryCity(t)
		body := c.get(t, c.mux(true), cityURL(c.fakeState, "/events?type="+rareEventType))
		if !strings.Contains(string(body), `"total":2`) {
			t.Errorf("events of one city = %s, want both events", body)
		}
	})
}
