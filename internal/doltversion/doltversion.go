// Package doltversion centralizes Dolt version requirements.
package doltversion

import (
	"errors"
	"fmt"
	"math"

	"github.com/gastownhall/gascity/internal/deps"
)

// ManagedMin is the minimum Dolt version required for managed bd/Dolt operation.
const ManagedMin = "2.1.0"

var (
	// ErrPreRelease reports a Dolt version that is not a final release.
	ErrPreRelease = errors.New("dolt version is a pre-release")
	// ErrBelowMinimum reports a Dolt version below the configured minimum.
	ErrBelowMinimum = errors.New("dolt version is below minimum")
)

// Info is the parsed semantic version of the installed `dolt` binary.
type Info struct {
	Major, Minor, Patch int
	Raw                 string
	PreRelease          bool
}

// Parse parses a bare version or the banner in `dolt version` output.
// Build metadata after patch, such as "+build.5", is ignored. Pre-release
// suffixes, such as "-rc1", are preserved so callers can fail closed.
func Parse(out string) (Info, error) {
	version, err := deps.CommandVersion("dolt", out)
	if err != nil {
		return Info{}, err
	}
	if version.Major() > math.MaxInt || version.Minor() > math.MaxInt || version.Patch() > math.MaxInt {
		return Info{}, fmt.Errorf("dolt version component exceeds integer range in %q", version.Original())
	}
	info := Info{
		Major:      int(version.Major()),
		Minor:      int(version.Minor()),
		Patch:      int(version.Patch()),
		PreRelease: version.Prerelease() != "",
	}
	info.Raw = fmt.Sprintf("%d.%d.%d", info.Major, info.Minor, info.Patch)
	if info.PreRelease {
		info.Raw = version.Original()
	}
	return info, nil
}

// Compare returns -1 if a < b, 0 if a == b, and 1 if a > b.
func Compare(a, b Info) int {
	switch {
	case a.Major != b.Major:
		if a.Major < b.Major {
			return -1
		}
		return 1
	case a.Minor != b.Minor:
		if a.Minor < b.Minor {
			return -1
		}
		return 1
	case a.Patch != b.Patch:
		if a.Patch < b.Patch {
			return -1
		}
		return 1
	}
	return 0
}

// CheckFinalMinimum parses output and verifies it names a final Dolt release
// at or above minimum.
func CheckFinalMinimum(out, minimum string) (Info, error) {
	info, err := Parse(out)
	if err != nil {
		return Info{}, err
	}
	minInfo, err := Parse(minimum)
	if err != nil {
		return info, fmt.Errorf("parse minimum dolt version %q: %w", minimum, err)
	}
	if info.PreRelease {
		return info, ErrPreRelease
	}
	if Compare(info, minInfo) < 0 {
		return info, ErrBelowMinimum
	}
	return info, nil
}
