package beadstest

import (
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/gastownhall/gascity/internal/beads"
)

// Fixtures for "a bd of a newer release series than the linked library" and
// "a store migrated past the linked library", stated relative to the library
// this build links (beads.PinnedLibraryVersion, beads.PinnedSchemaCursors), so
// they keep that meaning when the beads pin moves.

// NewerSeriesBDVersion is the first release of the series after the linked
// library's: "1.5.0" for a v1.4.0 pin. It is "" when the pin names no
// release series, which no caller's comparison can mistake for a version.
func NewerSeriesBDVersion() string {
	return nextSeriesVersion(beads.PinnedLibraryVersion)
}

// NewerSeriesBDSeries is NewerSeriesBDVersion's MAJOR.MINOR ("1.5").
func NewerSeriesBDSeries() string {
	return strings.TrimSuffix(NewerSeriesBDVersion(), ".0")
}

// LinkedSeriesBDVersion is the linked library's own release: "1.4.0" for a
// v1.4.0 pin. It is the one bd the native store serves beside.
func LinkedSeriesBDVersion() string {
	return strings.TrimPrefix(strings.TrimSpace(beads.PinnedLibraryVersion), "v")
}

// OlderSeriesBDVersion is the first release of the series before the linked
// library's: "1.3.0" for a v1.4.0 pin, a bd that refuses a store at the
// library's schema. It is "" when the pin names no series with one before it.
func OlderSeriesBDVersion() string {
	return previousSeriesVersion(beads.PinnedLibraryVersion)
}

// AheadSchemaCursors are cursors one past the linked library's on each lane.
func AheadSchemaCursors() (main, ignored int) {
	main, ignored = beads.PinnedSchemaCursors()
	return main + 1, ignored + 1
}

func nextSeriesVersion(version string) string {
	majorMinor := semver.MajorMinor("v" + strings.TrimPrefix(strings.TrimSpace(version), "v"))
	major, minor, ok := strings.Cut(strings.TrimPrefix(majorMinor, "v"), ".")
	if !ok {
		return ""
	}
	n, err := strconv.Atoi(minor)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s.%d.0", major, n+1)
}

func previousSeriesVersion(version string) string {
	majorMinor := semver.MajorMinor("v" + strings.TrimPrefix(strings.TrimSpace(version), "v"))
	major, minor, ok := strings.Cut(strings.TrimPrefix(majorMinor, "v"), ".")
	if !ok {
		return ""
	}
	n, err := strconv.Atoi(minor)
	if err != nil || n == 0 {
		return ""
	}
	return fmt.Sprintf("%s.%d.0", major, n-1)
}
