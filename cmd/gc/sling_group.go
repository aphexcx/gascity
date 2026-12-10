package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/agentutil"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/git"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sling"
	"github.com/gastownhall/gascity/internal/suspensionstate"
)

// slingGroupPickInput holds the read-only inputs for picking a lane from a
// configured [[lane_group]].
type slingGroupPickInput struct {
	Cfg            *config.City
	CityPath       string
	CityName       string
	RigContext     string
	WorkStoreDir   string
	Group          config.LaneGroup
	Bead           beads.Bead
	BeadID         string
	ConvoyChildren []beads.Bead
	Now            time.Time
	SessionStore   beads.Store
	WorkStore      beads.Store
	RigStores      map[string]beads.Store
	Sessions       []sessionpkg.Info
	AllSessions    []sessionpkg.Info
	WorkBeads      []beads.Bead
	ListWorktrees  func(dir string) ([]git.Worktree, error)
}

// slingGroupPickResult captures the outcome of resolving a [[lane_group]]
// target for gc sling.
type slingGroupPickResult struct {
	GroupName     string
	PickedLane    string
	PickedAgent   config.Agent
	AllBusy       bool
	Refused       bool
	RefusalReason string
	Branch        string
	BranchHolder  string
	BusyEntries   []string
	BehindIDs     []string
	Line          string
}

type slingGroupLock struct {
	mu   *sync.Mutex
	file *os.File
	once sync.Once
}

func (l *slingGroupLock) release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.file != nil {
			_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
			_ = l.file.Close()
		}
		if l.mu != nil {
			l.mu.Unlock()
		}
	})
}

type slingGroupResolutionState struct {
	active bool
	token  uint64
	result slingGroupPickResult
	lock   *slingGroupLock
}

var (
	slingGroupResolutionMu     sync.Mutex
	activeSlingGroupResolution slingGroupResolutionState
	slingGroupResolutionSeq    atomic.Uint64
	slingGroupPathLocks        sync.Map // map[string]*sync.Mutex

	// slingGroupGitTimeout bounds every git subprocess invoked during group
	// branch-affinity resolution so a hung git repo never stalls gc sling.
	slingGroupGitTimeout = 5 * time.Second
)

func lockMutexForGroupPath(lockPath string) *sync.Mutex {
	if existing, ok := slingGroupPathLocks.Load(lockPath); ok {
		return existing.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := slingGroupPathLocks.LoadOrStore(lockPath, mu)
	return actual.(*sync.Mutex)
}

func acquireSlingGroupLock(cityPath, groupName string) *slingGroupLock {
	cityPath = strings.TrimSpace(cityPath)
	if cityPath == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(groupName)))
	lockDir := filepath.Join(cityPath, ".gc", dispatchDirName)
	lockPath := filepath.Join(lockDir, "group-"+hex.EncodeToString(sum[:8])+".lock")

	mu := lockMutexForGroupPath(lockPath)
	mu.Lock()

	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		return &slingGroupLock{mu: mu}
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return &slingGroupLock{mu: mu}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return &slingGroupLock{mu: mu}
	}
	return &slingGroupLock{mu: mu, file: f}
}

func setSlingGroupResolutionWithLock(res slingGroupPickResult, lk *slingGroupLock) func() {
	tok := slingGroupResolutionSeq.Add(1)
	slingGroupResolutionMu.Lock()
	activeSlingGroupResolution = slingGroupResolutionState{
		active: true,
		token:  tok,
		result: res,
		lock:   lk,
	}
	slingGroupResolutionMu.Unlock()
	return func() {
		var toRelease *slingGroupLock
		slingGroupResolutionMu.Lock()
		if activeSlingGroupResolution.token == tok {
			toRelease = activeSlingGroupResolution.lock
			activeSlingGroupResolution = slingGroupResolutionState{}
		}
		slingGroupResolutionMu.Unlock()
		toRelease.release()
	}
}

func consumeSlingGroupResolution() slingGroupResolutionState {
	slingGroupResolutionMu.Lock()
	st := activeSlingGroupResolution
	toRelease := st.lock
	activeSlingGroupResolution = slingGroupResolutionState{}
	slingGroupResolutionMu.Unlock()
	st.lock = nil
	toRelease.release()
	return st
}

// slingGroupDryRunOutput emits the group selection preview line during
// `gc sling --dry-run` against a [[lane_group]]. When no group was resolved, it
// returns (0, false) with zero output so non-group dry runs stay byte-identical.
func slingGroupDryRunOutput(result sling.SlingResult, jsonOutput bool, humanStdout, jsonStdout, stderr io.Writer) (int, bool) {
	groupCtx := consumeSlingGroupResolution()
	if !groupCtx.active {
		return 0, false
	}
	if jsonOutput {
		payload := slingJSONFromResult(result)
		payload.Queued = groupCtx.result.AllBusy
		state := "picked"
		reason := string(dispatchReasonGroupPicked)
		if groupCtx.result.AllBusy {
			state = "queued"
			reason = string(dispatchReasonLaneBusy)
		}
		payload.Claim = &slingJSONClaim{
			State:      state,
			Reason:     reason,
			Behind:     strings.Join(groupCtx.result.BehindIDs, ","),
			Group:      groupCtx.result.GroupName,
			PickedLine: groupCtx.result.Line,
		}
		if err := writeCLIJSONLine(jsonStdout, payload); err != nil {
			fmt.Fprintf(stderr, "gc sling: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1, true
		}
		return 0, true
	}
	fmt.Fprintln(humanStdout, groupCtx.result.Line) //nolint:errcheck // best-effort stdout
	return 0, false
}

// resolveSlingLaneGroupTarget checks whether target names a configured
// [[lane_group]] after resolveAgentIdentity has already failed (so a sling to
// a configured lane by name is never moved). When no group matches, it returns
// ok=false, exitCode=0 without opening stores, creating lock files, or
// performing git I/O.
func resolveSlingLaneGroupTarget(
	cfg *config.City,
	cityPath, cityName, target, beadOrFormula string,
	sourceBead existingSlingSourceBead,
	isFormula, dryRun, jsonOutput bool,
	stdout, stderr io.Writer,
) (config.Agent, bool, int, func()) {
	noop := func() {}
	rigCtx := currentRigContext(cfg)
	group, found := config.FindLaneGroup(cfg, target, rigCtx)
	if !found {
		return config.Agent{}, false, 0, noop
	}

	firstAgent, hasMember := firstResolvedLaneGroupMember(cfg, group, rigCtx)
	if !hasMember {
		res := slingGroupPickResult{
			GroupName:     strings.TrimSpace(group.Name),
			Refused:       true,
			RefusalReason: "invalid_group",
			Line:          fmt.Sprintf("not slung: lane group %s has no configured lanes", strings.TrimSpace(group.Name)),
		}
		return config.Agent{}, false, emitSlingGroupRefusal(res, beadOrFormula, jsonOutput, stdout, stderr), noop
	}

	// Coordinate concurrent group slings across pick and route so two slings
	// started at the same instant do not both pick the same free lane.
	var lk *slingGroupLock
	keepLock := false
	if !dryRun {
		lk = acquireSlingGroupLock(cityPath, group.Name)
		defer func() {
			if !keepLock {
				lk.release()
			}
		}()
	}

	workStoreDir, workStore, errCode, errMsg := openSlingStore(cfg, cityPath, beadOrFormula, sourceBead, firstAgent)
	if errCode != "" {
		if jsonOutput {
			return config.Agent{}, false, writeJSONError(stdout, stderr, errCode, errMsg, 1), noop
		}
		fmt.Fprintln(stderr, errMsg) //nolint:errcheck // best-effort stderr
		return config.Agent{}, false, 1, noop
	}
	defer func() { _ = closeBeadStoreHandle(workStore) }()

	var (
		cityStore  beads.Store
		closeCity  = func() {}
		extraClose []beads.Store
	)
	if samePath(workStoreDir, cityPath) || strings.TrimSpace(cityPath) == "" {
		cityStore = workStore
	} else {
		cs, err := slingOpenCityStore(cityPath)
		if err != nil || cs == nil {
			res := slingGroupPickResult{
				GroupName:     strings.TrimSpace(group.Name),
				Refused:       true,
				RefusalReason: "store_read_error",
				Line:          fmt.Sprintf("not slung: could not open city store for group %s: %v", strings.TrimSpace(group.Name), err),
			}
			return config.Agent{}, false, emitSlingGroupRefusal(res, beadOrFormula, jsonOutput, stdout, stderr), noop
		}
		cityStore = cs
		closeCity = func() { _ = closeBeadStoreHandle(cs) }
	}
	defer closeCity()
	defer func() {
		for _, s := range extraClose {
			_ = closeBeadStoreHandle(s)
		}
	}()

	sessStore := cliSessionStore(cityStore, cfg, cityPath)

	rigStores := make(map[string]beads.Store)
	if rigName := rigNameForStoreDir(cfg, cityPath, workStoreDir); rigName != "" {
		rigStores[rigName] = workStore
	}
	// Open every other non-suspended rig store so cross-store busyness is never missed.
	var suspState suspensionstate.State
	if cityPath != "" {
		suspState, _ = loadSuspensionState(fsys.OSFS{}, cityPath)
	}
	var allWorkStores []beads.Store
	seenStoreDirs := make(map[string]bool)
	addWorkStore := func(dir string, s beads.Store) {
		if s == nil {
			return
		}
		canon := canonicalizeGroupPath(dir)
		if canon != "" && seenStoreDirs[canon] {
			return
		}
		if canon != "" {
			seenStoreDirs[canon] = true
		}
		allWorkStores = append(allWorkStores, s)
	}
	addWorkStore(workStoreDir, workStore)
	addWorkStore(cityPath, cityStore)
	if cfg != nil && cityPath != "" {
		for _, r := range cfg.Rigs {
			if strings.TrimSpace(r.Path) == "" || suspensionstate.EffectiveRigSuspended(suspState, r.Name, r.EffectiveSuspendedOnStart()) {
				continue
			}
			rigRoot := resolveStoreScopeRoot(cityPath, r.Path)
			if seenStoreDirs[canonicalizeGroupPath(rigRoot)] {
				if _, ok := rigStores[r.Name]; !ok && samePath(rigRoot, workStoreDir) {
					rigStores[r.Name] = workStore
				}
				continue
			}
			rs, err := openStoreAtForCityWithConfig(rigRoot, cityPath, cfg)
			if err != nil {
				res := slingGroupPickResult{
					GroupName:     strings.TrimSpace(group.Name),
					Refused:       true,
					RefusalReason: "store_read_error",
					Line:          fmt.Sprintf("not slung: could not open rig %s store for group %s: %v", r.Name, strings.TrimSpace(group.Name), err),
				}
				return config.Agent{}, false, emitSlingGroupRefusal(res, beadOrFormula, jsonOutput, stdout, stderr), noop
			}
			rigStores[r.Name] = rs
			extraClose = append(extraClose, rs)
			addWorkStore(rigRoot, rs)
		}
	}

	var (
		bead           beads.Bead
		beadID         string
		convoyChildren []beads.Bead
	)
	if !isFormula {
		trimmed := strings.TrimSpace(beadOrFormula)
		if sourceBead.exists || (trimmed != "" && !looksLikeInlineText(cfg, trimmed)) {
			beadID = trimmed
			if b, err := readSlingConfirmBeadLive(workStore, trimmed); err == nil {
				bead = b
				beadID = b.ID
			}
			if bead.Type == "convoy" && bead.ID != "" {
				children, err := workStore.List(beads.ListQuery{ParentID: bead.ID, IncludeClosed: false})
				if err != nil {
					res := slingGroupPickResult{
						GroupName:     strings.TrimSpace(group.Name),
						Refused:       true,
						RefusalReason: "store_read_error",
						Line:          fmt.Sprintf("not slung: could not list convoy %s children for group %s: %v", bead.ID, strings.TrimSpace(group.Name), err),
					}
					return config.Agent{}, false, emitSlingGroupRefusal(res, beadID, jsonOutput, stdout, stderr), noop
				}
				convoyChildren = children
			}
		}
	}

	var (
		allSessions  []sessionpkg.Info
		openSessions []sessionpkg.Info
	)
	if sessStore != nil {
		list, err := sessionFrontDoor(sessStore).List("all", "")
		if err != nil {
			res := slingGroupPickResult{
				GroupName:     strings.TrimSpace(group.Name),
				Refused:       true,
				RefusalReason: "session_read_error",
				Line:          fmt.Sprintf("not slung: could not list sessions for group %s: %v", strings.TrimSpace(group.Name), err),
			}
			return config.Agent{}, false, emitSlingGroupRefusal(res, beadID, jsonOutput, stdout, stderr), noop
		}
		allSessions = list
		for _, s := range list {
			if !s.Closed {
				openSessions = append(openSessions, s)
			}
		}
	}

	workBeads, err := loadLaneGroupWorkBeadsMulti(allWorkStores)
	if err != nil {
		res := slingGroupPickResult{
			GroupName:     strings.TrimSpace(group.Name),
			Refused:       true,
			RefusalReason: "store_read_error",
			Line:          fmt.Sprintf("not slung: could not list work beads for group %s: %v", strings.TrimSpace(group.Name), err),
		}
		return config.Agent{}, false, emitSlingGroupRefusal(res, beadID, jsonOutput, stdout, stderr), noop
	}

	res := pickSlingLaneGroup(slingGroupPickInput{
		Cfg:            cfg,
		CityPath:       cityPath,
		CityName:       cityName,
		RigContext:     rigCtx,
		WorkStoreDir:   workStoreDir,
		Group:          group,
		Bead:           bead,
		BeadID:         beadID,
		ConvoyChildren: convoyChildren,
		Now:            time.Now().UTC(),
		SessionStore:   sessStore,
		WorkStore:      workStore,
		RigStores:      rigStores,
		Sessions:       openSessions,
		AllSessions:    allSessions,
		WorkBeads:      workBeads,
	})
	if res.Refused {
		return config.Agent{}, false, emitSlingGroupRefusal(res, beadID, jsonOutput, stdout, stderr), noop
	}
	releaseFn := setSlingGroupResolutionWithLock(res, lk)
	keepLock = true
	return res.PickedAgent, true, 0, releaseFn
}

func emitSlingGroupRefusal(res slingGroupPickResult, _ string, jsonOutput bool, stdout, stderr io.Writer) int {
	if jsonOutput {
		code := strings.TrimSpace(res.RefusalReason)
		if code == "" {
			code = "not_slung"
		}
		return writeJSONError(stdout, stderr, code, res.Line, 2)
	}
	fmt.Fprintln(stdout, res.Line) //nolint:errcheck // best-effort stdout
	return 2
}

func firstResolvedLaneGroupMember(cfg *config.City, group config.LaneGroup, rigCtx string) (config.Agent, bool) {
	for _, raw := range group.Lanes {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if a, ok := resolveAgentIdentity(cfg, name, rigCtx); ok {
			return a, true
		}
	}
	return config.Agent{}, false
}

func rigNameForStoreDir(cfg *config.City, cityPath, storeDir string) string {
	if cfg == nil || strings.TrimSpace(storeDir) == "" || samePath(storeDir, cityPath) {
		return ""
	}
	for _, r := range cfg.Rigs {
		if strings.TrimSpace(r.Path) == "" {
			continue
		}
		if samePath(resolveStoreScopeRoot(cityPath, r.Path), storeDir) {
			return r.Name
		}
	}
	return ""
}

func ticketRigNameForSling(cfg *config.City, cityPath, workStoreDir, beadID string) string {
	if cfg == nil {
		return ""
	}
	if beadID != "" {
		if rig, ok := bdRigForArg(cfg, beadID); ok && strings.TrimSpace(rig.Name) != "" {
			return rig.Name
		}
	}
	return rigNameForStoreDir(cfg, cityPath, workStoreDir)
}

func loadLaneGroupWorkBeadsMulti(stores []beads.Store) ([]beads.Bead, error) {
	type storeBeadKey struct {
		store beads.Store
		id    string
	}
	seen := make(map[storeBeadKey]bool)
	var out []beads.Bead
	for _, ws := range stores {
		if ws == nil {
			continue
		}
		for _, status := range []string{"open", "in_progress", "blocked", "deferred"} {
			items, err := beads.HandlesFor(ws).Live.List(beads.ListQuery{
				Status:   status,
				TierMode: beads.FederatedReadTier,
			})
			if err != nil {
				return nil, fmt.Errorf("listing %s work: %w", status, err)
			}
			for _, b := range items {
				if b.Type == "session" || b.Type == "message" {
					continue
				}
				key := storeBeadKey{store: ws, id: b.ID}
				if seen[key] {
					continue
				}
				seen[key] = true
				out = append(out, b)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// pickSlingLaneGroup selects the lane for a group-targeted sling:
//  1. Preserve existing live claim holder on in_progress tickets (never move).
//  2. If any lane worktree holds the ticket's (or convoy child's) branch, route
//     back to that lane when it belongs to the group, or refuse naming that
//     lane when it does not (or on ambiguity / read failure).
//  3. Otherwise pick the first eligible group lane with no ticket in progress
//     and none routed and waiting (and not suspended, rig-suspended, held, or
//     workspace-bound).
//  4. When every eligible lane in the group is busy, queue on the least-loaded
//     available lane (ties broken by declaration order) and mark AllBusy=true;
//     if every eligible lane is unavailable, refuse with exit 2.
func pickSlingLaneGroup(in slingGroupPickInput) slingGroupPickResult {
	groupName := strings.TrimSpace(in.Group.Name)
	now := in.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var orderedMembers []string
	memberAgents := make(map[string]config.Agent, len(in.Group.Lanes))
	for _, raw := range in.Group.Lanes {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		a, ok := resolveAgentIdentity(in.Cfg, name, in.RigContext)
		if !ok {
			continue
		}
		qn := a.QualifiedName()
		if _, dup := memberAgents[qn]; dup {
			continue
		}
		orderedMembers = append(orderedMembers, qn)
		memberAgents[qn] = a
	}
	if len(orderedMembers) == 0 {
		return slingGroupPickResult{
			GroupName:     groupName,
			Refused:       true,
			RefusalReason: "invalid_group",
			Line:          fmt.Sprintf("not slung: lane group %s has no configured lanes", groupName),
		}
	}

	beadID := strings.TrimSpace(in.BeadID)
	if beadID == "" {
		beadID = strings.TrimSpace(in.Bead.ID)
	}

	allSessions := in.AllSessions
	if len(allSessions) == 0 {
		allSessions = in.Sessions
	}

	workByID := make(map[string]beads.Bead, len(in.WorkBeads)+1)
	for _, wb := range in.WorkBeads {
		workByID[wb.ID] = wb
	}
	if in.Bead.ID != "" {
		workByID[in.Bead.ID] = in.Bead
	}
	explainIn := dispatchExplainInput{
		Bead:         in.Bead,
		Now:          now,
		Cfg:          in.Cfg,
		CityPath:     in.CityPath,
		SessionStore: in.SessionStore,
		WorkStore:    in.WorkStore,
		RigStores:    in.RigStores,
		Sessions:     in.Sessions,
		WorkByID:     workByID,
	}

	// Preserve existing live claim holder before picking a free sibling so a
	// repeat group sling of an in-progress ticket never moves its route while
	// its holder keeps the claim.
	if in.Bead.Status == "in_progress" && beadID != "" {
		if holderSess, hasHolder := findLiveGroupTicketHolder(explainIn, in.Sessions, in.Bead); hasHolder {
			holderLane := matchSessionToGroupMember(holderSess, orderedMembers, in.Cfg)
			if holderLane != "" {
				return slingGroupPickResult{
					GroupName:   groupName,
					PickedLane:  holderLane,
					PickedAgent: memberAgents[holderLane],
					Line:        fmt.Sprintf("picked: lane %s of %s (holds active claim on %s)", holderLane, groupName, beadID),
				}
			}
			holderLabel := groupSessionDisplayName(holderSess)
			return slingGroupPickResult{
				GroupName:     groupName,
				Refused:       true,
				RefusalReason: "assigned",
				BranchHolder:  holderLabel,
				Line:          fmt.Sprintf("not slung: %s is held in progress by %s (not in group %s)", beadID, holderLabel, groupName),
			}
		}
	}

	// Rule 3 for convoys: apply live-claim and branch affinity to every open
	// convoy child before picking a lane for the convoy.
	if in.Bead.Type == "convoy" && len(in.ConvoyChildren) > 0 {
		var (
			convoyLane   string
			convoyBranch string
			convoyChild  string
		)
		for _, child := range in.ConvoyChildren {
			if child.Status == "closed" {
				continue
			}
			if child.Status == "in_progress" {
				if holderSess, hasHolder := findLiveGroupTicketHolder(explainIn, in.Sessions, child); hasHolder {
					holderLane := matchSessionToGroupMember(holderSess, orderedMembers, in.Cfg)
					if holderLane == "" {
						holderLabel := groupSessionDisplayName(holderSess)
						return slingGroupPickResult{
							GroupName:     groupName,
							Refused:       true,
							RefusalReason: "assigned",
							BranchHolder:  holderLabel,
							Line:          fmt.Sprintf("not slung: convoy %s child %s is held in progress by %s (not in group %s)", beadID, child.ID, holderLabel, groupName),
						}
					}
					if convoyLane != "" && convoyLane != holderLane {
						return slingGroupPickResult{
							GroupName:     groupName,
							Refused:       true,
							RefusalReason: "branch_conflict",
							Line:          fmt.Sprintf("not slung: convoy %s children span multiple lanes (%s and %s)", beadID, convoyLane, holderLane),
						}
					}
					convoyLane = holderLane
					convoyChild = child.ID
				}
			}
			childIn := in
			childIn.Bead = child
			childIn.BeadID = child.ID
			childMatch := findTicketBranchWorktreeHolder(childIn, orderedMembers, memberAgents, allSessions, child.ID)
			if childMatch.err != nil {
				return slingGroupPickResult{
					GroupName:     groupName,
					Refused:       true,
					RefusalReason: "git_read_error",
					Line:          fmt.Sprintf("not slung: could not inspect git worktrees for convoy %s child %s: %v", beadID, child.ID, childMatch.err),
				}
			}
			if len(childMatch.ambiguous) > 1 {
				return ambiguousBranchRefusal(groupName, child.ID, childMatch.ambiguous)
			}
			if childMatch.matched {
				m := childMatch.holder
				if m.lane == "" {
					return slingGroupPickResult{
						GroupName:     groupName,
						Refused:       true,
						RefusalReason: "branch_held",
						Branch:        m.branch,
						BranchHolder:  m.worktreePath,
						Line:          fmt.Sprintf("not slung: convoy %s child %s branch %s is checked out in worktree %s (not in group %s)", beadID, child.ID, m.branch, m.worktreePath, groupName),
					}
				}
				if _, inGroup := memberAgents[m.lane]; !inGroup {
					return slingGroupPickResult{
						GroupName:     groupName,
						Refused:       true,
						RefusalReason: "branch_held",
						Branch:        m.branch,
						BranchHolder:  m.lane,
						Line:          fmt.Sprintf("not slung: convoy %s child %s branch %s is checked out in lane %s (not in group %s)", beadID, child.ID, m.branch, m.lane, groupName),
					}
				}
				if convoyLane != "" && convoyLane != m.lane {
					return slingGroupPickResult{
						GroupName:     groupName,
						Refused:       true,
						RefusalReason: "branch_conflict",
						Line:          fmt.Sprintf("not slung: convoy %s children have branches on multiple lanes (%s and %s)", beadID, convoyLane, m.lane),
					}
				}
				convoyLane = m.lane
				convoyBranch = m.branch
				convoyChild = child.ID
			}
		}
		if convoyLane != "" {
			detail := fmt.Sprintf("holds %s", convoyChild)
			if convoyBranch != "" {
				detail = fmt.Sprintf("holds branch %s for %s", convoyBranch, convoyChild)
			}
			return slingGroupPickResult{
				GroupName:    groupName,
				PickedLane:   convoyLane,
				PickedAgent:  memberAgents[convoyLane],
				Branch:       convoyBranch,
				BranchHolder: convoyLane,
				Line:         fmt.Sprintf("picked: lane %s of %s (%s)", convoyLane, groupName, detail),
			}
		}
	}

	// Rule 3: A ticket whose branch is checked out in a lane's worktree goes
	// back to that lane or is refused naming that lane when it is outside the group.
	branchRes := findTicketBranchWorktreeHolder(in, orderedMembers, memberAgents, allSessions, beadID)
	if branchRes.err != nil {
		return slingGroupPickResult{
			GroupName:     groupName,
			Refused:       true,
			RefusalReason: "git_read_error",
			Line:          fmt.Sprintf("not slung: could not inspect git worktrees for %s: %v", beadID, branchRes.err),
		}
	}
	if len(branchRes.ambiguous) > 1 {
		return ambiguousBranchRefusal(groupName, beadID, branchRes.ambiguous)
	}
	if branchRes.matched {
		match := branchRes.holder
		if match.lane != "" {
			if a, inGroup := memberAgents[match.lane]; inGroup {
				return slingGroupPickResult{
					GroupName:    groupName,
					PickedLane:   match.lane,
					PickedAgent:  a,
					Branch:       match.branch,
					BranchHolder: match.lane,
					Line:         fmt.Sprintf("picked: lane %s of %s (holds branch %s)", match.lane, groupName, match.branch),
				}
			}
			return slingGroupPickResult{
				GroupName:     groupName,
				Refused:       true,
				RefusalReason: "branch_held",
				Branch:        match.branch,
				BranchHolder:  match.lane,
				Line:          fmt.Sprintf("not slung: %s branch %s is checked out in lane %s (not in group %s)", beadID, match.branch, match.lane, groupName),
			}
		}
		return slingGroupPickResult{
			GroupName:     groupName,
			Refused:       true,
			RefusalReason: "branch_held",
			Branch:        match.branch,
			BranchHolder:  match.worktreePath,
			Line:          fmt.Sprintf("not slung: %s branch %s is checked out in worktree %s (not in group %s)", beadID, match.branch, match.worktreePath, groupName),
		}
	}

	// Filter candidate pick lanes to members eligible for the ticket's rig so
	// a cross-rig group does not pick an incompatible rig lane and fail the
	// cross-rig route guard.
	ticketRig := ticketRigNameForSling(in.Cfg, in.CityPath, in.WorkStoreDir, beadID)
	eligibleMembers := make([]string, 0, len(orderedMembers))
	for _, m := range orderedMembers {
		a := memberAgents[m]
		if ticketRig != "" && strings.TrimSpace(a.Dir) != "" && strings.TrimSpace(a.Dir) != ticketRig {
			continue
		}
		eligibleMembers = append(eligibleMembers, m)
	}
	if len(eligibleMembers) == 0 {
		return slingGroupPickResult{
			GroupName:     groupName,
			Refused:       true,
			RefusalReason: "no_eligible_lanes",
			Line:          fmt.Sprintf("not slung: lane group %s has no lanes eligible for rig %s", groupName, ticketRig),
		}
	}

	var suspState suspensionstate.State
	if in.CityPath != "" {
		suspState, _ = loadSuspensionState(fsys.OSFS{}, in.CityPath)
	}

	type memberState struct {
		lane        string
		busy        bool
		unavailable bool
		load        int
	}

	var (
		picked      string
		busyEntries []string
		behindIDs   []string
		states      = make([]memberState, 0, len(eligibleMembers))
	)
	for _, member := range eligibleMembers {
		agent := memberAgents[member]
		heldID, hasInProgress, waitingID, load := laneGroupMemberWork(explainIn, in.Cfg, in.Sessions, in.WorkBeads, member, beadID)

		// Compute availability independently of current load so a suspended,
		// rig-suspended, held, or workspace-bound lane with queued work can
		// never win the all-busy least-loaded fallback.
		var (
			unavailDesc string
			isUnavail   bool
		)
		switch {
		case agent.Suspended:
			isUnavail = true
			unavailDesc = fmt.Sprintf("%s is suspended", member)
		case isLaneRigSuspended(in.Cfg, suspState, agent):
			isUnavail = true
			unavailDesc = fmt.Sprintf("%s rig %s is suspended", member, agent.Dir)
		default:
			if desc, u := laneGroupMemberUnavailable(explainIn, in.Sessions, member, beadID, now); u {
				isUnavail = true
				unavailDesc = desc
			}
		}

		st := memberState{lane: member, load: load, unavailable: isUnavail}
		switch {
		case isUnavail:
			st.busy = true
			busyEntries = append(busyEntries, unavailDesc)
			if hasInProgress && heldID != "" {
				behindIDs = append(behindIDs, heldID)
			} else if waitingID != "" {
				behindIDs = append(behindIDs, waitingID)
			}
		case hasInProgress:
			st.busy = true
			busyEntries = append(busyEntries, fmt.Sprintf("%s holds %s", member, heldID))
			behindIDs = append(behindIDs, heldID)
		case waitingID != "":
			st.busy = true
			busyEntries = append(busyEntries, fmt.Sprintf("%s holds %s (routed)", member, waitingID))
			behindIDs = append(behindIDs, waitingID)
		default:
			if picked == "" {
				picked = member
			}
		}
		states = append(states, st)
	}

	if picked != "" {
		line := fmt.Sprintf("picked: lane %s of %s", picked, groupName)
		if len(busyEntries) > 0 {
			line = fmt.Sprintf("picked: lane %s of %s (%s)", picked, groupName, strings.Join(busyEntries, ", "))
		}
		return slingGroupPickResult{
			GroupName:   groupName,
			PickedLane:  picked,
			PickedAgent: memberAgents[picked],
			BusyEntries: busyEntries,
			BehindIDs:   behindIDs,
			Line:        line,
		}
	}

	// Every eligible lane in the group is busy/unavailable: queue onto the
	// least-loaded AVAILABLE lane (breaking ties by declared group order).
	// If every lane is unavailable (suspended/held/bound), refuse exit 2.
	fallback := ""
	bestLoad := -1
	for _, st := range states {
		if st.unavailable {
			continue
		}
		if bestLoad < 0 || st.load < bestLoad {
			bestLoad = st.load
			fallback = st.lane
		}
	}
	if fallback == "" {
		return slingGroupPickResult{
			GroupName:     groupName,
			Refused:       true,
			RefusalReason: "all_unavailable",
			BusyEntries:   busyEntries,
			Line:          fmt.Sprintf("not slung: all lanes in group %s are unavailable (%s)", groupName, strings.Join(busyEntries, ", ")),
		}
	}
	beadLabel := beadID
	if beadLabel == "" {
		beadLabel = "work"
	}
	return slingGroupPickResult{
		GroupName:   groupName,
		PickedLane:  fallback,
		PickedAgent: memberAgents[fallback],
		AllBusy:     true,
		BusyEntries: busyEntries,
		BehindIDs:   behindIDs,
		Line:        fmt.Sprintf("queued: %s in %s (%s); routed to %s", beadLabel, groupName, strings.Join(busyEntries, ", "), fallback),
	}
}

func isLaneRigSuspended(cfg *config.City, suspState suspensionstate.State, agent config.Agent) bool {
	if cfg == nil || strings.TrimSpace(agent.Dir) == "" {
		return false
	}
	for _, r := range cfg.Rigs {
		if strings.TrimSpace(r.Name) == strings.TrimSpace(agent.Dir) {
			return suspensionstate.EffectiveRigSuspended(suspState, r.Name, r.EffectiveSuspendedOnStart())
		}
	}
	return false
}

func groupSessionDisplayName(s sessionpkg.Info) string {
	if t := strings.TrimSpace(s.Template); t != "" {
		return t
	}
	if a := strings.TrimSpace(s.Alias); a != "" {
		return a
	}
	return strings.TrimSpace(s.ID)
}

func ambiguousBranchRefusal(groupName, beadID string, matches []ticketBranchHolder) slingGroupPickResult {
	parts := make([]string, 0, len(matches))
	for _, m := range matches {
		holder := m.lane
		if holder == "" {
			holder = m.worktreePath
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", holder, m.branch))
	}
	return slingGroupPickResult{
		GroupName:     groupName,
		Refused:       true,
		RefusalReason: "ambiguous_branch",
		Line:          fmt.Sprintf("not slung: %s matches multiple checked-out branches: %s", beadID, strings.Join(parts, ", ")),
	}
}

func laneGroupMemberWork(
	explainIn dispatchExplainInput,
	cfg *config.City,
	sessions []sessionpkg.Info,
	workBeads []beads.Bead,
	member, currentBeadID string,
) (inProgressID string, hasInProgress bool, waitingID string, load int) {
	normMember := normalizeLaneGroupRoute(cfg, member)
	if heldID, busy := dispatchLaneBusyClaim(explainIn, sessions, member); busy && heldID != currentBeadID {
		inProgressID = heldID
		hasInProgress = true
	} else if normMember != "" && normMember != member {
		if heldID, busy := dispatchLaneBusyClaim(explainIn, sessions, normMember); busy && heldID != currentBeadID {
			inProgressID = heldID
			hasInProgress = true
		}
	}

	seenLoad := make(map[string]bool)
	if hasInProgress && inProgressID != "" {
		seenLoad[inProgressID] = true
	}
	for _, wb := range workBeads {
		if wb.ID == currentBeadID || wb.Status == "closed" || wb.Type == "session" || wb.Type == "message" {
			continue
		}
		routed := normalizeLaneGroupRoute(cfg, wb.Metadata[beadmeta.RoutedToMetadataKey])
		matchesMember := routed != "" && (routed == member || (normMember != "" && routed == normMember))
		assignee := strings.TrimSpace(wb.Assignee)
		assigneeMatches := assigneeMatchesLaneMember(assignee, member, normMember, sessions)
		if wb.Status == "in_progress" && (matchesMember || assigneeMatches) {
			if !hasInProgress {
				inProgressID = wb.ID
				hasInProgress = true
			}
			seenLoad[wb.ID] = true
			continue
		}
		if matchesMember {
			// A ticket routed to this lane but explicitly assigned/parked on
			// another owner (for example, mayor) is not waiting for this lane
			// to claim it. Blocked and deferred tickets routed here without an
			// outside assignee still hold the lane busy so it is not double-stacked.
			if assignee != "" && !assigneeMatches {
				continue
			}
			if waitingID == "" {
				waitingID = wb.ID
			}
			seenLoad[wb.ID] = true
		}
	}
	return inProgressID, hasInProgress, waitingID, len(seenLoad)
}

func assigneeMatchesLaneMember(assignee, member, normMember string, sessions []sessionpkg.Info) bool {
	if assignee == "" {
		return false
	}
	if assignee == member || (normMember != "" && assignee == normMember) {
		return true
	}
	for _, s := range matchingTargetSessions(sessions, member) {
		if s.ID == assignee {
			return true
		}
		for _, ident := range sessionpkg.AssigneeIdentities(s) {
			if strings.TrimSpace(ident) == assignee {
				return true
			}
		}
	}
	return false
}

func normalizeLaneGroupRoute(cfg *config.City, routed string) string {
	routed = strings.TrimSpace(routed)
	if routed == "" {
		return ""
	}
	if cfg != nil {
		return agentutil.NormalizePoolRouteTarget(cfg, routed)
	}
	return routed
}

func laneGroupMemberUnavailable(
	explainIn dispatchExplainInput,
	sessions []sessionpkg.Info,
	member, currentBeadID string,
	now time.Time,
) (string, bool) {
	matched := matchingTargetSessions(sessions, member)
	for _, s := range matched {
		if dispatchSessionIsLive(s) {
			return "", false
		}
	}
	for _, s := range matched {
		if wb, ok := detectWorkspaceBoundSession(explainIn, s, currentBeadID); ok {
			return fmt.Sprintf("%s is bound to %s", member, wb.oldID), true
		}
	}
	for _, s := range matched {
		if dispatchSessionIsHeld(s, now) {
			return fmt.Sprintf("%s is held", member), true
		}
	}
	return "", false
}

type ticketBranchHolder struct {
	lane         string
	branch       string
	worktreePath string
}

type candidateWorktree struct {
	wt       git.Worktree
	defaults map[string]bool
}

type branchWorktreeMatchResult struct {
	matched   bool
	holder    ticketBranchHolder
	ambiguous []ticketBranchHolder
	err       error
}

var slingGroupListWorktrees = defaultSlingGroupListWorktrees

func runBoundedSlingGroupGit(dir string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), slingGroupGitTimeout)
	defer cancel()
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 500 * time.Millisecond
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil && ctx.Err() != nil {
		return stdout.String(), stderr.String(), fmt.Errorf("git %s in %s timed out after %s: %w", strings.Join(args, " "), dir, slingGroupGitTimeout, ctx.Err())
	}
	return stdout.String(), stderr.String(), err
}

func defaultSlingGroupListWorktrees(dir string) ([]git.Worktree, error) {
	out, errOut, err := runBoundedSlingGroupGit(dir, "worktree", "list", "--porcelain")
	if err != nil {
		msg := strings.TrimSpace(errOut)
		if msg != "" {
			return nil, fmt.Errorf("git worktree list in %s: %s: %w", dir, msg, err)
		}
		return nil, fmt.Errorf("git worktree list in %s: %w", dir, err)
	}
	return parseSlingGroupWorktreeList(out), nil
}

func parseSlingGroupWorktreeList(out string) []git.Worktree {
	var worktrees []git.Worktree
	var cur git.Worktree
	hasCur := false
	flush := func() {
		if hasCur && cur.Path != "" {
			worktrees = append(worktrees, cur)
		}
		cur = git.Worktree{}
		hasCur = false
	}
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			flush()
			continue
		}
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			cur.Path = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
			hasCur = true
		case strings.HasPrefix(line, "HEAD "):
			cur.Head = strings.TrimSpace(strings.TrimPrefix(line, "HEAD "))
		case strings.HasPrefix(line, "branch "):
			cur.Branch = strings.TrimSpace(strings.TrimPrefix(line, "branch "))
		}
	}
	flush()
	return worktrees
}

func defaultSlingGroupDefaultBranch(dir string) string {
	out, _, err := runBoundedSlingGroupGit(dir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		return ""
	}
	ref := strings.TrimSpace(out)
	if _, branch, ok := strings.Cut(ref, "/"); ok {
		return strings.TrimSpace(branch)
	}
	return ref
}

func slingGroupGitTopLevel(dir string) string {
	out, _, err := runBoundedSlingGroupGit(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func isPlainNonGitDirError(dir string, err error) bool {
	if err == nil {
		return false
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".git")); statErr == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "not a git repository")
}

func findTicketBranchWorktreeHolder(
	in slingGroupPickInput,
	orderedMembers []string,
	memberAgents map[string]config.Agent,
	allSessions []sessionpkg.Info,
	beadID string,
) branchWorktreeMatchResult {
	workBranch := strings.TrimSpace(strings.TrimPrefix(in.Bead.Metadata[beadmeta.WorkBranchMetadataKey], "refs/heads/"))
	if workBranch == "" && beadID == "" {
		return branchWorktreeMatchResult{}
	}

	injected := in.ListWorktrees != nil
	listWorktrees := in.ListWorktrees
	if listWorktrees == nil {
		listWorktrees = slingGroupListWorktrees
	}

	worktreeToLane := mapWorktreePathsToLanes(in.Cfg, in.CityPath, in.CityName, allSessions)
	worktrees, err := collectCandidateWorktrees(in, orderedMembers, memberAgents, allSessions, beadID, listWorktrees, injected)
	if err != nil {
		return branchWorktreeMatchResult{err: err}
	}
	if len(worktrees) == 0 {
		return branchWorktreeMatchResult{}
	}

	matchWorktree := func(wt git.Worktree) ticketBranchHolder {
		canon := canonicalizeGroupPath(wt.Path)
		lane := matchWorktreePathToLane(canon, worktreeToLane)
		return ticketBranchHolder{
			lane:         lane,
			branch:       wt.Branch,
			worktreePath: wt.Path,
		}
	}

	resolveMatches := func(matches []ticketBranchHolder) branchWorktreeMatchResult {
		if len(matches) == 1 {
			return branchWorktreeMatchResult{matched: true, holder: matches[0]}
		}
		if len(matches) > 1 {
			return branchWorktreeMatchResult{ambiguous: matches}
		}
		return branchWorktreeMatchResult{}
	}

	// Tier 1: exact match against bead's explicit gc.work_branch, checked
	// against each worktree's OWN repository default branches (never pooled
	// across unrelated repositories).
	if workBranch != "" {
		var matches []ticketBranchHolder
		for _, cwt := range worktrees {
			if !isGenericDefaultBranch(workBranch, cwt.defaults) && cwt.wt.Branch == workBranch {
				matches = append(matches, matchWorktree(cwt.wt))
			}
		}
		if res := resolveMatches(matches); res.matched || len(res.ambiguous) > 1 {
			return res
		}
	}

	// Tier 2: exact ticket ID match (`gc-1` or `.../gc-1`) across ALL
	// worktrees before any whole-token match so a stacked branch carrying two
	// ticket IDs never beats the exact branch holder.
	if beadID != "" {
		var exactMatches []ticketBranchHolder
		for _, cwt := range worktrees {
			b := cwt.wt.Branch
			if b != "" && (b == beadID || strings.HasSuffix(b, "/"+beadID)) {
				exactMatches = append(exactMatches, matchWorktree(cwt.wt))
			}
		}
		if res := resolveMatches(exactMatches); res.matched || len(res.ambiguous) > 1 {
			return res
		}

		// Tier 3: whole-token bead ID match on checked-out branch names.
		re := regexp.MustCompile(`(^|[^[:alnum:].])(` + regexp.QuoteMeta(beadID) + `)([^[:alnum:].]|$)`)
		var tokenMatches []ticketBranchHolder
		for _, cwt := range worktrees {
			if cwt.wt.Branch != "" && re.MatchString(cwt.wt.Branch) {
				tokenMatches = append(tokenMatches, matchWorktree(cwt.wt))
			}
		}
		if res := resolveMatches(tokenMatches); res.matched || len(res.ambiguous) > 1 {
			return res
		}
	}

	return branchWorktreeMatchResult{}
}

func collectCandidateWorktrees(
	in slingGroupPickInput,
	orderedMembers []string,
	memberAgents map[string]config.Agent,
	allSessions []sessionpkg.Info,
	beadID string,
	listWorktrees func(dir string) ([]git.Worktree, error),
	injected bool,
) ([]candidateWorktree, error) {
	ticketRig := ticketRigNameForSling(in.Cfg, in.CityPath, in.WorkStoreDir, beadID)

	type candidateRepo struct {
		dir      string
		defaults map[string]bool
	}
	var candidates []candidateRepo
	addDir := func(dir string, rigName string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		if _, err := os.Stat(dir); err != nil {
			return
		}
		defaults := map[string]bool{"main": true, "master": true}
		if in.Cfg != nil && rigName != "" {
			for _, r := range in.Cfg.Rigs {
				if r.Name == rigName {
					if db := strings.TrimSpace(r.EffectiveDefaultBranch()); db != "" {
						defaults[db] = true
					}
					break
				}
			}
		}
		candidates = append(candidates, candidateRepo{dir: dir, defaults: defaults})
	}

	if ticketRig != "" {
		// Scope candidate repositories strictly to the ticket's own rig so
		// branches and default-branch names from unrelated rigs never leak in.
		if in.Cfg != nil {
			for _, r := range in.Cfg.Rigs {
				if r.Name == ticketRig && strings.TrimSpace(r.Path) != "" {
					addDir(resolveAgentDirPath(in.CityPath, r.Path), ticketRig)
					break
				}
			}
		}
		addDir(in.WorkStoreDir, ticketRig)
		if in.Cfg != nil {
			for i := range in.Cfg.Agents {
				a := in.Cfg.Agents[i]
				if strings.TrimSpace(a.Dir) != ticketRig || strings.TrimSpace(a.WorkDir) == "" {
					continue
				}
				if dir, err := resolveConfiguredWorkDirPath(in.CityPath, in.CityName, a.QualifiedName(), &a, in.Cfg.Rigs); err == nil {
					addDir(dir, ticketRig)
				}
			}
		}
		for _, s := range allSessions {
			wd := strings.TrimSpace(s.WorkDir)
			if wd == "" {
				continue
			}
			if sessionBelongsToOtherRig(s, ticketRig) {
				continue
			}
			addDir(resolveAgentDirPath(in.CityPath, wd), ticketRig)
		}
	} else {
		for _, member := range orderedMembers {
			a := memberAgents[member]
			if rd := rigDirForAgent(in.Cfg, a); rd != "" {
				addDir(resolveAgentDirPath(in.CityPath, rd), a.Dir)
			}
		}
		addDir(in.WorkStoreDir, "")
		if in.Cfg != nil {
			for i := range in.Cfg.Agents {
				a := in.Cfg.Agents[i]
				if strings.TrimSpace(a.WorkDir) == "" {
					continue
				}
				if dir, err := resolveConfiguredWorkDirPath(in.CityPath, in.CityName, a.QualifiedName(), &a, in.Cfg.Rigs); err == nil {
					addDir(dir, a.Dir)
				}
			}
		}
		for _, s := range allSessions {
			if wd := strings.TrimSpace(s.WorkDir); wd != "" {
				addDir(resolveAgentDirPath(in.CityPath, wd), "")
			}
		}
	}

	// If a test injected a ListWorktrees hook without physical dirs on disk,
	// still invoke it so error-handling and unit tests execute deterministically.
	if injected && len(candidates) == 0 {
		candidates = append(candidates, candidateRepo{
			dir:      "",
			defaults: map[string]bool{"main": true, "master": true},
		})
	}

	seenPaths := make(map[string]bool)
	var worktrees []candidateWorktree
	for _, cand := range candidates {
		canonDir := canonicalizeGroupPath(cand.dir)
		if canonDir != "" && seenPaths[canonDir] {
			continue
		}
		wts, err := listWorktrees(cand.dir)
		if err != nil {
			if !injected && isPlainNonGitDirError(cand.dir, err) {
				if canonDir != "" {
					seenPaths[canonDir] = true
				}
				continue
			}
			return nil, err
		}
		if len(wts) == 0 {
			if canonDir != "" {
				seenPaths[canonDir] = true
			}
			continue
		}
		repoDefaults := make(map[string]bool, len(cand.defaults)+1)
		for k, v := range cand.defaults {
			repoDefaults[k] = v
		}
		if !injected && cand.dir != "" {
			if db := defaultSlingGroupDefaultBranch(cand.dir); db != "" {
				repoDefaults[db] = true
			}
		}
		for _, wt := range wts {
			canonWT := canonicalizeGroupPath(wt.Path)
			if seenPaths[canonWT] {
				continue
			}
			seenPaths[canonWT] = true
			wt.Branch = strings.TrimSpace(strings.TrimPrefix(wt.Branch, "refs/heads/"))
			worktrees = append(worktrees, candidateWorktree{
				wt:       wt,
				defaults: repoDefaults,
			})
		}
	}
	return worktrees, nil
}

func sessionBelongsToOtherRig(s sessionpkg.Info, ticketRig string) bool {
	if ticketRig == "" {
		return false
	}
	for _, name := range []string{s.Template, s.AgentName, s.Alias} {
		if rig, _, qualified := strings.Cut(strings.TrimSpace(name), "/"); qualified && rig != "" {
			return rig != ticketRig
		}
	}
	return false
}

func mapWorktreePathsToLanes(cfg *config.City, cityPath, cityName string, sessions []sessionpkg.Info) map[string]string {
	out := make(map[string]string)
	sharedRoots := make(map[string]bool)
	if cityPath != "" {
		sharedRoots[canonicalizeGroupPath(cityPath)] = true
	}
	register := func(rawDir, lane string) {
		canon := canonicalizeGroupPath(rawDir)
		if canon == "" || sharedRoots[canon] {
			return
		}
		if _, exists := out[canon]; !exists {
			out[canon] = lane
		}
		// If work_dir sits in a subdirectory of a real git worktree, also map
		// the worktree's top-level root to this lane (unless it is a shared root).
		if top := slingGroupGitTopLevel(rawDir); top != "" {
			canonTop := canonicalizeGroupPath(top)
			if canonTop != "" && !sharedRoots[canonTop] {
				if _, exists := out[canonTop]; !exists {
					out[canonTop] = lane
				}
			}
		}
	}

	if cfg != nil {
		for _, r := range cfg.Rigs {
			if strings.TrimSpace(r.Path) != "" {
				sharedRoots[canonicalizeGroupPath(resolveAgentDirPath(cityPath, r.Path))] = true
			}
		}
		for i := range cfg.Agents {
			a := cfg.Agents[i]
			if strings.TrimSpace(a.WorkDir) == "" {
				continue
			}
			dir, err := resolveConfiguredWorkDirPath(cityPath, cityName, a.QualifiedName(), &a, cfg.Rigs)
			if err != nil || strings.TrimSpace(dir) == "" {
				continue
			}
			register(dir, a.QualifiedName())
		}
	}
	// Secondary signal: session rows (open/live first, then closed) for lanes
	// whose worktree path is recorded on the session bead.
	addSession := func(s sessionpkg.Info) {
		wd := strings.TrimSpace(s.WorkDir)
		if wd == "" {
			return
		}
		lane := strings.TrimSpace(s.Template)
		if lane == "" {
			lane = strings.TrimSpace(s.Alias)
		}
		if lane == "" {
			lane = strings.TrimSpace(s.AgentName)
		}
		if lane != "" {
			register(resolveAgentDirPath(cityPath, wd), lane)
		}
	}
	for _, s := range sessions {
		if !s.Closed {
			addSession(s)
		}
	}
	for _, s := range sessions {
		if s.Closed {
			addSession(s)
		}
	}
	return out
}

func matchWorktreePathToLane(canonWT string, worktreeToLane map[string]string) string {
	if lane, ok := worktreeToLane[canonWT]; ok {
		return lane
	}
	if canonWT == "" {
		return ""
	}
	// Subdirectory fallback: if a lane's configured or session work_dir lies
	// strictly underneath this worktree root (e.g. `<wt>/packages/app`), map
	// the worktree back to that lane when unambiguous.
	prefix := canonWT + string(filepath.Separator)
	matchedLane := ""
	for mappedDir, lane := range worktreeToLane {
		if !strings.HasPrefix(mappedDir, prefix) {
			continue
		}
		if matchedLane != "" && matchedLane != lane {
			return ""
		}
		matchedLane = lane
	}
	return matchedLane
}

func isGenericDefaultBranch(branch string, defaults map[string]bool) bool {
	return defaults[strings.TrimSpace(branch)]
}

func canonicalizeGroupPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	// Walk up parent prefixes when the leaf no longer exists (for example, a
	// deleted but unpruned git worktree under a symlinked parent such as /var).
	var tail []string
	cur := path
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return path
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
		cur = parent
	}
}

func groupAllBusyExplanation(beadID, target string, dispatchedAt time.Time, res slingGroupPickResult) dispatchExplanation {
	return dispatchExplanation{
		BeadID:       beadID,
		Target:       target,
		Reason:       dispatchReasonLaneBusy,
		Line:         res.Line,
		ExitCode:     3,
		Action:       "wait",
		Behind:       strings.Join(res.BehindIDs, ","),
		DispatchedAt: dispatchedAt,
		Queued:       true,
	}
}

func findLiveGroupTicketHolder(explainIn dispatchExplainInput, sessions []sessionpkg.Info, bead beads.Bead) (sessionpkg.Info, bool) {
	if bead.Status != "in_progress" || strings.TrimSpace(bead.ID) == "" {
		return sessionpkg.Info{}, false
	}
	holderID := strings.TrimSpace(bead.Metadata[beadmeta.SessionIDMetadataKey])
	assignee := strings.TrimSpace(bead.Assignee)
	// First check explicit session owner by gc.session_id.
	if holderID != "" {
		for _, s := range sessions {
			if s.ID == holderID && dispatchSessionIsLive(s) && claimedWorkStillHeldBy(bead, s.ID) {
				if owns, cid := dispatchSessionLiveClaim(explainIn, s); (owns && cid == bead.ID) || assignee != "" {
					return s, true
				}
			}
		}
	}
	// Next check live sessions whose live claim matches bead.ID and ticket ownership.
	for _, s := range sessions {
		if !dispatchSessionIsLive(s) || !claimedWorkStillHeldBy(bead, s.ID) {
			continue
		}
		if owns, cid := dispatchSessionLiveClaim(explainIn, s); owns && cid == bead.ID {
			return s, true
		}
	}
	// Finally check live session matching bead.Assignee via canonical assignee identities.
	if assignee != "" {
		for _, s := range sessions {
			if !dispatchSessionIsLive(s) {
				continue
			}
			for _, ident := range sessionpkg.AssigneeIdentities(s) {
				if strings.TrimSpace(ident) == assignee {
					return s, true
				}
			}
		}
	}
	return sessionpkg.Info{}, false
}

func matchSessionToGroupMember(s sessionpkg.Info, orderedMembers []string, cfg *config.City) string {
	memberSet := make(map[string]bool, len(orderedMembers))
	for _, m := range orderedMembers {
		memberSet[m] = true
		if norm := normalizeLaneGroupRoute(cfg, m); norm != "" {
			memberSet[norm] = true
		}
	}
	candidates := []string{
		strings.TrimSpace(s.Template),
		strings.TrimSpace(s.Alias),
		strings.TrimSpace(s.AgentName),
		strings.TrimSpace(s.ID),
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		for _, m := range orderedMembers {
			if c == m || normalizeLaneGroupRoute(cfg, c) == normalizeLaneGroupRoute(cfg, m) {
				return m
			}
		}
	}
	return ""
}
