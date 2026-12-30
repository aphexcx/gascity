package beadstest

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
)

func TestNextSeriesVersion(t *testing.T) {
	for in, want := range map[string]string{
		"v1.4.0":                           "1.5.0",
		"1.3.2":                            "1.4.0",
		"v1.4.0-rc.4":                      "1.5.0",
		"v1.9.3":                           "1.10.0",
		"v0.59.1-0.20261219144507-4b7a02d": "0.60.0",
		"dev":                              "",
		"":                                 "",
	} {
		if got := nextSeriesVersion(in); got != want {
			t.Errorf("nextSeriesVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

// The fixture means what bd_series decides: a newer series than the library.
func TestNewerSeriesBDVersionIsNewerThanTheLinkedLibrary(t *testing.T) {
	v := contract.ClassifyBDSeries("bd version "+NewerSeriesBDVersion(), beads.PinnedLibraryVersion)
	if !v.Known || !v.Newer || v.BDSeries != NewerSeriesBDSeries() {
		t.Fatalf("ClassifyBDSeries(%q, %q) = %+v, want a known newer series %s", NewerSeriesBDVersion(), beads.PinnedLibraryVersion, v, NewerSeriesBDSeries())
	}
}

func TestAheadSchemaCursorsArePastTheLinkedLibrary(t *testing.T) {
	main, ignored := AheadSchemaCursors()
	libMain, libIgnored := beads.PinnedSchemaCursors()
	if main != libMain+1 || ignored != libIgnored+1 {
		t.Fatalf("AheadSchemaCursors() = %d, %d, want %d, %d", main, ignored, libMain+1, libIgnored+1)
	}
}

func TestPreviousSeriesVersion(t *testing.T) {
	for in, want := range map[string]string{
		"v1.4.0":      "1.3.0",
		"1.3.2":       "1.2.0",
		"v1.4.0-rc.4": "1.3.0",
		"v1.10.3":     "1.9.0",
		"v2.0.0":      "",
		"dev":         "",
		"":            "",
	} {
		if got := previousSeriesVersion(in); got != want {
			t.Errorf("previousSeriesVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

// The fixtures mean what bd_series decides: the library's own series, and an
// older one.
func TestLinkedAndOlderSeriesBDVersionsClassifyAsTheirNames(t *testing.T) {
	linked := contract.ClassifyBDSeries("bd version "+LinkedSeriesBDVersion(), beads.PinnedLibraryVersion)
	if !linked.Known || linked.Newer || linked.Older {
		t.Fatalf("ClassifyBDSeries(%q) = %+v, want the library's own series", LinkedSeriesBDVersion(), linked)
	}
	older := contract.ClassifyBDSeries("bd version "+OlderSeriesBDVersion(), beads.PinnedLibraryVersion)
	if !older.Known || !older.Older {
		t.Fatalf("ClassifyBDSeries(%q) = %+v, want an older series", OlderSeriesBDVersion(), older)
	}
}
