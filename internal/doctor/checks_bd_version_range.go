package doctor

import (
	"fmt"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
)

// BDVersionRangeReport is the caller's verdict on the bd binary the city runs
// (its workspace pin, else bd on PATH). The version policy (the supported
// range and its messages) lives in the gc command, which reads `bd version`;
// doctor only renders the verdict, so this package never executes bd itself.
type BDVersionRangeReport struct {
	// Raw is the first line of `bd version` as read.
	Raw string
	// Version is the parsed version (e.g. "1.4.0-rc.4"); empty when unparsed.
	Version string
	// Parsed reports whether Raw carried a recognizable version.
	Parsed bool
	// Supported reports whether Version is inside the supported range.
	Supported bool
	// Series is the major.minor of Version (e.g. "1.4").
	Series string
	// Message explains an out-of-range version.
	Message string
	// FixHint is the remedy for an out-of-range version.
	FixHint string
	// GuardOverride names the operator override (e.g.
	// "GC_BD_VERSION_GUARD=warn") that downgrades an out-of-range refusal to
	// a warning; empty when the guard is enforced.
	GuardOverride string
}

// BDVersionRangeCheck reports whether the city's bd is inside the range this
// gc supports.
type BDVersionRangeCheck struct {
	read func() (BDVersionRangeReport, error)
}

// NewBDVersionRangeCheck returns a bd-version-range check backed by read.
func NewBDVersionRangeCheck(read func() (BDVersionRangeReport, error)) *BDVersionRangeCheck {
	return &BDVersionRangeCheck{read: read}
}

// Name returns the check identifier.
func (c *BDVersionRangeCheck) Name() string { return "bd-version-range" }

// Run classifies the bd version verdict.
func (c *BDVersionRangeCheck) Run(_ *CheckContext) *CheckResult {
	r := &CheckResult{Name: c.Name()}
	rep, err := c.read()
	switch {
	case err != nil:
		r.Status = StatusWarning
		r.Message = fmt.Sprintf("could not read bd version: %v", err)
	case !rep.Parsed:
		r.Status = StatusWarning
		r.Message = fmt.Sprintf("bd version not recognized (%q); supported range not checked", rep.Raw)
	case !rep.Supported && rep.GuardOverride != "":
		r.Status = StatusWarning
		r.Message = fmt.Sprintf("%s (allowed by %s)", rep.Message, rep.GuardOverride)
		r.FixHint = rep.FixHint
	case !rep.Supported:
		r.Status = StatusError
		r.Message = rep.Message
		r.FixHint = rep.FixHint
	default:
		r.Status = StatusOK
		r.Message = fmt.Sprintf("bd %s (supported)", rep.Version)
		if note := bdSeriesBackendNote(rep.Version); note != "" {
			r.Message = fmt.Sprintf("bd %s (supported; %s)", rep.Version, note)
		}
	}
	return r
}

// bdSeriesBackendNote states which stores this bd's release series decides,
// from the same decision the native store's bd_series gate makes. Only scopes
// subject to native bd admission are: a city or rig store on the bd provider,
// which a bd of another release series than the linked beads library keeps on
// the bd CLI, and a beads-workspace binding, which it refuses. A store on
// another provider (classes moved to a sqlite-beads binding, a file store)
// never runs bd, and the note does not speak for it. It is empty for the
// library's own series, where the beads-store row reports the selection per
// scope.
func bdSeriesBackendNote(version string) string {
	verdict := contract.ClassifyBDSeries(version, beads.PinnedLibraryVersion)
	switch {
	case !verdict.Known:
		return ""
	case verdict.Older:
		return fmt.Sprintf("an older release series than this gc's linked beads library v%s, so gc serves its bd-provider city and rig stores through the bd CLI and refuses a beads-workspace binding", verdict.LibraryVersion)
	case verdict.Newer:
		return fmt.Sprintf("a newer release series than this gc's linked beads library v%s, so gc serves its bd-provider city and rig stores through the bd CLI and refuses a beads-workspace binding", verdict.LibraryVersion)
	}
	return ""
}

// CanFix returns false: gc never installs or changes bd.
func (c *BDVersionRangeCheck) CanFix() bool { return false }

// Fix is a no-op.
func (c *BDVersionRangeCheck) Fix(_ *CheckContext) error { return nil }

// WarmupEligible returns false.
func (c *BDVersionRangeCheck) WarmupEligible() bool { return false }
