package doctor

import (
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/deps"
)

// bd14SchemaMain is the main schema cursor of the bd 1.4 series (beads
// v1.4.0); a store past it needs a bd newer than 1.4.
//
// Fork patch: 78, the top main migration of this fork's bd 1.4.0, where
// upstream's stops at 74. It moves again whenever a later beads upmerge moves
// the fork's top main migration, together with cmd/gc's constant of the same
// name.
const bd14SchemaMain = 78

// BeadsSchemaScope is one bd scope's schema verdict, as the gc command probed
// it.
type BeadsSchemaScope struct {
	// Label is "city" or the rig's name.
	Label string
	// Root is the scope's directory.
	Root string
	// State is "current", "pending", "ahead", "unverified" (bd 1.3.x: a
	// proxied store's schema cursor could not be read), "unknown" or
	// "not_checked".
	State string
	// DBVersion and BinaryVersion are the store's schema and the schema the
	// city's bd (its workspace pin, else bd on PATH) expects (pending) or
	// knows up to (ahead).
	DBVersion     int
	BinaryVersion int
	// OpenedByNewerBD is an ahead scope the probed bd could not open at all
	// (a newer bd has opened it), so neither version is known.
	OpenedByNewerBD bool
	// Command is the exact operator command for a pending scope.
	Command string
	// Detail is an unclassified or unverified failure, or why the scope was
	// not checked.
	Detail string
}

// BeadsSchemaMigrationReport is the caller's probe of every bd scope. The
// probe (which runs bd) and the operator text live in the gc command; doctor
// only renders them, so this package never executes bd itself.
type BeadsSchemaMigrationReport struct {
	// BDVersion is the city's bd (its workspace pin, else bd on PATH).
	BDVersion string
	// Probed is false when no probe applies (the city's bd is not a 1.3.x or
	// 1.4.x release).
	Probed bool
	// AheadOnly is a probe under bd 1.3.x, which only looks for a store
	// already migrated past what that bd knows.
	AheadOnly bool
	Scopes    []BeadsSchemaScope
	// Guidance is the full operator text for pending and ahead scopes.
	Guidance string
	// BD14Build names the bd 1.4 build a store at the bd 1.4 schema needs
	// ("bd 1.4.0 built from ..."); "" names none.
	BD14Build string
}

// BeadsSchemaMigrationCheck reports bd scopes whose store bd refuses until
// the operator migrates it (bd 1.4 over a bd 1.3 schema), or whose store is
// newer than the city's bd. gc never migrates a store, so it cannot fix.
type BeadsSchemaMigrationCheck struct {
	read func() (BeadsSchemaMigrationReport, error)
}

// NewBeadsSchemaMigrationCheck returns a beads-schema-migration check backed
// by read.
func NewBeadsSchemaMigrationCheck(read func() (BeadsSchemaMigrationReport, error)) *BeadsSchemaMigrationCheck {
	return &BeadsSchemaMigrationCheck{read: read}
}

// Name returns the check identifier.
func (c *BeadsSchemaMigrationCheck) Name() string { return "beads-schema-migration" }

// Run classifies the probe.
func (c *BeadsSchemaMigrationCheck) Run(_ *CheckContext) *CheckResult {
	r := &CheckResult{Name: c.Name()}
	rep, err := c.read()
	if err != nil {
		r.Status = StatusWarning
		r.Message = fmt.Sprintf("could not check beads store schemas: %v", err)
		return r
	}
	if !rep.Probed {
		r.Status = StatusOK
		if rep.BDVersion != "" {
			r.Message = fmt.Sprintf("bd %s: no bd 1.4 schema migration applies", rep.BDVersion)
		} else {
			r.Message = "no bd 1.4 schema migration applies"
		}
		return r
	}
	var pending, ahead, unverified, unknown, notChecked, current []BeadsSchemaScope
	for _, s := range rep.Scopes {
		switch s.State {
		case "pending":
			pending = append(pending, s)
		case "ahead":
			ahead = append(ahead, s)
		case "unverified":
			unverified = append(unverified, s)
		case "current":
			current = append(current, s)
		case "not_checked":
			notChecked = append(notChecked, s)
		default:
			unknown = append(unknown, s)
		}
	}
	switch {
	case len(pending) > 0:
		r.Status = StatusError
		r.Message = fmt.Sprintf("beads store migration pending: bd %s refuses %s (schema v%d -> v%d) until each is migrated; back up first, the migration is one-way",
			rep.BDVersion, scopeLabels(pending), pending[0].DBVersion, pending[0].BinaryVersion)
		r.Details = guidanceLines(rep.Guidance)
		r.FixHint = strings.Join(guidanceLines(rep.Guidance), "\n      ")
	case len(ahead) > 0:
		r.Status = StatusError
		need := storeAheadNeed(rep, ahead[0])
		if ahead[0].OpenedByNewerBD {
			r.Message = fmt.Sprintf("beads store %s was opened by a newer bd, and bd %s cannot open it: %s",
				scopeLabels(ahead), rep.BDVersion, need)
		} else {
			r.Message = fmt.Sprintf("beads store %s is at schema v%d, newer than bd %s knows (v%d): %s",
				scopeLabels(ahead), ahead[0].DBVersion, rep.BDVersion, ahead[0].BinaryVersion, need)
		}
		r.Details = guidanceLines(rep.Guidance)
		r.FixHint = strings.Join(guidanceLines(rep.Guidance), "\n      ")
	case len(unverified) > 0:
		// bd 1.3.x opens a proxied store a newer bd migrated, so the cursor
		// read is the only evidence, and gc start refuses without it.
		r.Status = StatusError
		r.Message = fmt.Sprintf("bd %s: could not read the schema of %s; bd %s opens a proxied store that a newer bd has migrated without refusing it, so gc start refuses until the read succeeds",
			rep.BDVersion, scopeLabels(unverified), rep.BDVersion)
		for _, s := range unverified {
			r.Details = append(r.Details, fmt.Sprintf("%s: %s", s.Label, s.Detail))
		}
	case rep.AheadOnly && len(unknown) == 0:
		// bd 1.3.x: only a store ahead of it matters, and gc start reads every
		// store (stopped ones included) before it starts the city, a proxied
		// one through its schema cursor.
		r.Status = StatusOK
		r.Message = fmt.Sprintf("bd %s: no checked beads store is ahead of it", rep.BDVersion)
		if len(notChecked) > 0 {
			r.Message += " (" + notCheckedSummary(notChecked) + ")"
		}
	case len(notChecked) > 0 && !rep.AheadOnly:
		r.Status = StatusWarning
		r.Message = fmt.Sprintf("bd %s: schema migration not checked for %s: %s; `gc start` checks every store and prints the migration steps if one is pending",
			rep.BDVersion, scopeLabels(notChecked), notChecked[0].Detail)
	case len(unknown) > 0:
		r.Status = StatusWarning
		r.Message = fmt.Sprintf("bd %s: could not read the schema of %s", rep.BDVersion, scopeLabels(unknown))
		for _, s := range unknown {
			r.Details = append(r.Details, fmt.Sprintf("%s: %s", s.Label, s.Detail))
		}
	default:
		r.Status = StatusOK
		// Which store serves each scope (the linked library or the bd CLI) is
		// the beads-store row's to report; this row speaks to the schema only.
		r.Message = fmt.Sprintf("bd %s: all %d beads stores use the bd 1.4 schema", rep.BDVersion, len(current))
	}
	return r
}

// storeAheadNeed says which bd the ahead store s needs, under the city's bd
// (rep.BDVersion): bd 1.4 for a store at or below the bd 1.4 schema while the
// city runs an older bd, or one a newer bd opened; rep.BD14Build for such a
// store under a bd 1.4 that knows an older schema (upstream's); else a bd
// newer than the city's. A bd 1.4 prerelease counts as bd 1.4.
func storeAheadNeed(rep BeadsSchemaMigrationReport, s BeadsSchemaScope) string {
	atBD14Schema := s.OpenedByNewerBD || s.DBVersion <= bd14SchemaMain
	switch {
	case atBD14Schema && (s.OpenedByNewerBD || deps.CompareVersions(rep.BDVersion, "1.4.0") < 0):
		if rep.BD14Build == "" {
			return "the store needs bd >= 1.4"
		}
		return "the store needs bd >= 1.4; that bd is " + rep.BD14Build
	case atBD14Schema && rep.BD14Build != "":
		return "the store needs " + rep.BD14Build
	}
	return fmt.Sprintf("the store needs a newer bd than bd %s", rep.BDVersion)
}

// CanFix returns false: gc never migrates a beads store.
func (c *BeadsSchemaMigrationCheck) CanFix() bool { return false }

// Fix is a no-op.
func (c *BeadsSchemaMigrationCheck) Fix(_ *CheckContext) error { return nil }

// WarmupEligible returns false: the probe runs bd in every scope.
func (c *BeadsSchemaMigrationCheck) WarmupEligible() bool { return false }

func scopeLabels(scopes []BeadsSchemaScope) string {
	labels := make([]string, 0, len(scopes))
	for _, s := range scopes {
		if s.Label == "city" {
			labels = append(labels, "city")
			continue
		}
		labels = append(labels, "rig "+s.Label)
	}
	return strings.Join(labels, ", ")
}

// notCheckedSummary names the scopes that were not checked, grouped by why,
// in report order: "city, rig a: <why>; rig b: <why>".
func notCheckedSummary(scopes []BeadsSchemaScope) string {
	var reasons []string
	byReason := map[string][]BeadsSchemaScope{}
	for _, s := range scopes {
		if _, seen := byReason[s.Detail]; !seen {
			reasons = append(reasons, s.Detail)
		}
		byReason[s.Detail] = append(byReason[s.Detail], s)
	}
	parts := make([]string, 0, len(reasons))
	for _, why := range reasons {
		parts = append(parts, scopeLabels(byReason[why])+": "+why)
	}
	return strings.Join(parts, "; ")
}

func guidanceLines(text string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		out = append(out, strings.TrimRight(line, " "))
	}
	return out
}
