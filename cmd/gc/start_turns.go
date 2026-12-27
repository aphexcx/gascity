package main

import (
	"fmt"
	"io"
	"slices"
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
	startTurnTaken    // by this pass
	startTurnUnderWay // an earlier pass started it, and that start still runs
	startTurnPassedOver
)

// startTurns collects the turns of one reconciler pass. Only the pass's own
// goroutine uses it. A nil receiver records nothing.
type startTurns struct {
	bySession map[string]startTurn
	refused   map[string]bool
	wanted    map[string][]string // by template
	up        map[string][]string // by template, the names of the sessions that ran at the first look
	awaited   map[string]bool     // the templates that a create waits for and that this pass did not see up
	misses    *dependencyMisses
}

func newStartTurns(misses *dependencyMisses) *startTurns {
	if misses == nil {
		misses = &dependencyMisses{}
	}
	return &startTurns{
		bySession: make(map[string]startTurn), refused: make(map[string]bool), wanted: make(map[string][]string),
		up: make(map[string][]string), awaited: make(map[string]bool), misses: misses,
	}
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

// want notes that a pass looks at a session of template that should run.
func (t *startTurns) want(sessionID, template string) {
	t.wanted[template] = append(t.wanted[template], sessionID)
}

// sawUp notes that a session of template runs at the pass's first look at it, or
// ran since the last pass. The pass or the session itself may end it before the
// pass comes to the creates that wait for it. That is no sign that it stays away.
func (t *startTurns) sawUp(template, sessionName string) {
	t.up[template] = append(t.up[template], sessionName)
}

// A dependency can be started again in every pass and never come up, and a create
// that waits for it must not hold its alias and its pool slot for good. Time alone
// does not show that: over a large city a healthy dependency can wait for hours
// for its own turn. So the wait ends when the dependency has missed
// dependencyMissLimit passes and the create is older than dependencyWaitLimit. A
// dependency that comes up misses the pass that starts it, and the one before it
// when an ended session of it had to be closed first.
const (
	dependencyMissLimit = 5
	dependencyWaitLimit = 2 * time.Hour
)

// dependencyMisses remembers how many passes each dependency has missed since a
// pass last saw it up. It misses a pass that does not see it up, unless that pass
// only leaves it in the queue or sees a start of it still running. One that no
// create waits for is forgotten. Only passes over all sessions may share it: any
// other would forget what it does not see.
type dependencyMisses struct {
	byTemplate map[string]int
}

func withDependencyMisses(misses *dependencyMisses) startExecutionOption {
	return func(opts *startExecutionOptions) {
		opts.dependencyMisses = misses
	}
}

// countMisses ends the pass for the dependencies that a create waits for.
func (t *startTurns) countMisses() {
	missed := make(map[string]int, len(t.awaited))
	for template := range t.awaited {
		missed[template] = t.misses.byTemplate[template]
		if !t.stillToCome(template) {
			missed[template]++
		}
	}
	t.misses.byTemplate = missed
}

// stillToCome reports whether the pass started no session of template and left one
// in the queue, or found a start of one still running.
func (t *startTurns) stillToCome(template string) bool {
	result := false
	for _, id := range t.wanted[template] {
		switch t.bySession[id] {
		case startTurnTaken:
			return false
		case startTurnQueued, startTurnUnderWay:
			result = true
		}
	}
	return result
}

// dependencyOutlook is what a pass can say about everything a template depends on:
// the worst it can say about one of them.
type dependencyOutlook uint8

const (
	dependenciesUp      dependencyOutlook = iota
	dependenciesComing                    // not up, but on its way
	dependenciesFailing                   // on its way, but it has missed too many passes
	dependenciesDown                      // not up, and nothing brings it up
)

// passOverBlocked ends the wait of the never-started candidates that something
// other than their turn holds back: a dependency that is down, or one that keeps
// failing. A dependency is down when the pass passed over every wanted session of
// it, or when it has none and is suspended. One the pass decided nothing about may
// still come, and so may one that has none for another reason: while an ended
// session holds the name, only a later pass can make another. One that has ended
// since the first look comes too, whatever ended it. It judges all candidates
// before the first start, because a pass that has spent its starts does not look at
// the others.
func (t *startTurns) passOverBlocked(
	candidates []startCandidate, cfg *config.City, clk clock.Clock,
	alive func(template string) bool, running func(sessionName string) bool, suspended func(*config.Agent) bool,
) {
	if t == nil {
		return
	}
	known := make(map[string]dependencyOutlook)
	var outlook func(template string) dependencyOutlook
	// of one dependency that is not up: the best its wanted sessions allow
	prospect := func(template string, agent *config.Agent) dependencyOutlook {
		if slices.ContainsFunc(t.up[template], func(name string) bool { return !running(name) }) {
			return dependenciesComing
		}
		t.awaited[template] = true
		result := dependenciesDown
		if len(t.wanted[template]) == 0 && !suspended(agent) {
			result = dependenciesComing
		}
		for _, id := range t.wanted[template] {
			switch t.bySession[id] {
			case startTurnPassedOver:
			case startTurnQueued:
				result = min(result, max(outlook(template), dependenciesComing))
			default:
				result = min(result, dependenciesComing)
			}
		}
		if result == dependenciesComing && t.misses.byTemplate[template] >= dependencyMissLimit {
			result = dependenciesFailing
		}
		return result
	}
	outlook = func(template string) dependencyOutlook {
		if result, ok := known[template]; ok {
			return result
		}
		known[template] = dependenciesDown // what a cycle finds: it never comes up
		result := dependenciesUp
		if cfgAgent := findAgentByTemplate(cfg, template); cfgAgent != nil {
			for _, dep := range cfgAgent.DependsOn {
				depAgent := findAgentByTemplate(cfg, dep)
				if depAgent == nil || alive(dep) {
					continue
				}
				result = max(result, prospect(dep, depAgent))
			}
		}
		known[template] = result
		return result
	}
	var blocked []string
	for _, c := range candidates {
		if !c.info.PendingCreateClaim || strings.TrimSpace(c.info.LastWokeAt) != "" {
			continue
		}
		result := outlook(c.logicalTemplate(cfg))
		if result == dependenciesDown || result == dependenciesFailing && queuedLongerThan(c.info, dependencyWaitLimit, clk) {
			blocked = append(blocked, c.info.ID)
		}
	}
	for _, id := range blocked {
		t.record(id, startTurnPassedOver)
	}
}

// queuedLongerThan reports whether a create has waited in the queue for more than
// limit. A mark that cannot be read counts as too old, or it would never end.
func queuedLongerThan(info sessionpkg.Info, limit time.Duration, clk clock.Clock) bool {
	if strings.TrimSpace(info.StartQueuedAt) == "" {
		return false
	}
	queuedAt, ok := parseRFC3339Metadata(info.StartQueuedAt)
	return !ok || clk.Now().Sub(queuedAt) > limit
}

// judgedByAge returns a session without its place in the queue. Only a pass ends
// that wait. A reader outside the passes cannot know that one will come, and the
// pool's demand must not come from the waiting create itself, so for both the age
// of the create decides.
func judgedByAge(info sessionpkg.Info) sessionpkg.Info {
	info.StartQueuedAt = ""
	return info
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
