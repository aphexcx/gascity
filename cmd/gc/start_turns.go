package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// Whose turn it is to start, and who still waits for one. A pass starts only so
// many sessions, and over a large city it can take longer than a pending create
// is allowed to age. So a create is judged by what the passes did with it and
// not by its age alone: it stays queued (sessionpkg.StartQueuedAtKey) until a
// pass starts it, or reaches it and passes it over for a reason other than its
// turn. From then on its age counts again.

// startTurn is what one pass did with a session that is not running.
type startTurn uint8

const (
	// startTurnUnknown: the pass did not get as far as deciding, for example
	// because the runtime could not be observed. It is no evidence either way.
	startTurnUnknown startTurn = iota
	startTurnQueued
	startTurnTaken
	startTurnPassedOver
)

// startTurns collects the turns of one reconciler pass. Only the pass's own
// goroutine uses it. A nil receiver records nothing.
type startTurns struct {
	bySession map[string]startTurn
	refused   map[string]bool
}

func newStartTurns() *startTurns {
	return &startTurns{bySession: make(map[string]startTurn), refused: make(map[string]bool)}
}

func (t *startTurns) record(sessionID string, turn startTurn) {
	if t != nil {
		t.bySession[sessionID] = turn
	}
}

// refuse keeps a create that nobody wants any more out of the queue for this
// pass. It may still start while it is young, as before.
func (t *startTurns) refuse(sessionID string) {
	t.refused[sessionID] = true
}

// queuedCreateWanted reports whether something besides the create itself still
// asks for a never-started session. An open pool create stays listed as long as
// its pool wants any session, so without this question more of them would wait
// than there is work for. A named or manual session was asked for by name, and
// its row does not always say by whom, so it keeps its place while it is listed.
func queuedCreateWanted(tp TemplateParams, desired bool) bool {
	return desired && !tp.poolCapacityUnselected
}

// settle writes what this pass decided about a never-started pending create and
// returns the session as it is stored afterwards. A create that keeps its place
// costs no write: it was stamped when it was made.
func (t *startTurns) settle(info sessionpkg.Info, sessFront *sessionpkg.Store, clk clock.Clock, stderr io.Writer) sessionpkg.Info {
	if t == nil || sessFront == nil || info.Closed || !info.PendingCreateClaim || strings.TrimSpace(info.LastWokeAt) != "" {
		return info
	}
	queued := strings.TrimSpace(info.StartQueuedAt) != ""
	var stamp string
	switch turn := t.bySession[info.ID]; {
	case turn == startTurnQueued && !queued && !t.refused[info.ID]:
		stamp = clk.Now().UTC().Format(time.RFC3339)
	case turn == startTurnPassedOver && queued:
	default:
		return info
	}
	next, err := sessFront.ApplyPatchInfo(info, sessionpkg.MetadataPatch{sessionpkg.StartQueuedAtKey: stamp})
	if err != nil {
		fmt.Fprintf(stderr, "session reconciler: recording the start queue of %s: %v\n", info.SessionNameMetadata, err) //nolint:errcheck // best-effort stderr
	}
	return next
}

func withStartTurns(turns *startTurns) startExecutionOption {
	return func(opts *startExecutionOptions) {
		opts.turns = turns
	}
}

func withRowsReadAt(readAt time.Time) startExecutionOption {
	return func(opts *startExecutionOptions) {
		opts.rowsReadAt = readAt
	}
}

// sortCandidatesForStart orders the candidates of one dependency wave for a pass
// that may not be able to start them all: configured named sessions first, then
// sessions such a one depends on, then everyone else. Within each group the
// least recently woken goes first.
func sortCandidatesForStart(candidates []startCandidate, seatDependencies map[string]bool, cfg *config.City) {
	sortCandidatesByWakeFairness(candidates)
	rank := func(c startCandidate) int {
		switch {
		case c.configured:
			return 0
		case seatDependencies[c.logicalTemplate(cfg)]:
			return 1
		default:
			return 2
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool { return rank(candidates[i]) < rank(candidates[j]) })
}

// seatDependencyTemplates names the templates the configured named sessions
// among candidates depend on, directly or not. A seat cannot start before them,
// so leaving them in the general queue would leave the seat there too.
func seatDependencyTemplates(candidates []startCandidate, cfg *config.City) map[string]bool {
	deps := buildDepsMap(cfg)
	if len(deps) == 0 {
		return nil
	}
	needed := make(map[string]bool)
	var visit func(template string)
	visit = func(template string) {
		for _, dep := range deps[template] {
			if !needed[dep] {
				needed[dep] = true
				visit(dep)
			}
		}
	}
	for _, c := range candidates {
		if c.configured {
			visit(c.logicalTemplate(cfg))
		}
	}
	return needed
}
