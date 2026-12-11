package main

import (
	"bytes"
	"context"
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

// slingGroupWorkItem pairs a work bead with its owning store so store-local IDs
// remain distinct across multiple stores during group load accounting.
type slingGroupWorkItem struct {
	Store beads.Store
	Bead  beads.Bead
}

// slingGroupPickInput holds the read-only inputs for picking a lane from a
// configured [[lane_group]].
type slingGroupPickInput struct {
	Cfg                 *config.City
	CityPath            string
	CityName            string
	RigContext          string
	WorkStoreDir        string
	Group               config.LaneGroup
	Bead                beads.Bead
	BeadID              string
	HasSourceStoreOwner bool
	Force               bool
	ConvoyChildren      []beads.Bead
	Now                 time.Time
	SessionStore        beads.Store
	WorkStore           beads.Store
	RigStores           map[string]beads.Store
	Sessions            []sessionpkg.Info
	AllSessions         []sessionpkg.Info
	WorkBeads           []beads.Bead
	WorkItems           []slingGroupWorkItem
	ListWorktrees       func(dir string) ([]git.Worktree, error)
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

func acquireSlingGroupLock(cityPath, _ string) *slingGroupLock {
	cityPath = canonicalizeGroupPath(cityPath)
	if cityPath == "" {
		return nil
	}
	lockDir := filepath.Join(cityPath, ".gc", dispatchDirName)
	lockPath := filepath.Join(lockDir, "lane-group.lock")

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
	isFormula, force, dryRun, jsonOutput bool,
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

	var openSessions []sessionpkg.Info
	if sessStore != nil {
		list, err := sessionFrontDoor(sessStore).List("", "")
		if err != nil {
			res := slingGroupPickResult{
				GroupName:     strings.TrimSpace(group.Name),
				Refused:       true,
				RefusalReason: "session_read_error",
				Line:          fmt.Sprintf("not slung: could not list sessions for group %s: %v", strings.TrimSpace(group.Name), err),
			}
			return config.Agent{}, false, emitSlingGroupRefusal(res, beadID, jsonOutput, stdout, stderr), noop
		}
		for _, s := range list {
			if !s.Closed {
				openSessions = append(openSessions, s)
			}
		}
	}

	workItems, err := loadLaneGroupWorkItemsMulti(allWorkStores)
	if err != nil {
		res := slingGroupPickResult{
			GroupName:     strings.TrimSpace(group.Name),
			Refused:       true,
			RefusalReason: "store_read_error",
			Line:          fmt.Sprintf("not slung: could not list work beads for group %s: %v", strings.TrimSpace(group.Name), err),
		}
		return config.Agent{}, false, emitSlingGroupRefusal(res, beadID, jsonOutput, stdout, stderr), noop
	}
	workBeads := make([]beads.Bead, len(workItems))
	for i, item := range workItems {
		workBeads[i] = item.Bead
	}

	res := pickSlingLaneGroup(slingGroupPickInput{
		Cfg:                 cfg,
		CityPath:            cityPath,
		CityName:            cityName,
		RigContext:          rigCtx,
		WorkStoreDir:        workStoreDir,
		Group:               group,
		Bead:                bead,
		BeadID:              beadID,
		HasSourceStoreOwner: sourceBead.exists || bead.ID != "",
		Force:               force,
		ConvoyChildren:      convoyChildren,
		Now:                 time.Now().UTC(),
		SessionStore:        sessStore,
		WorkStore:           workStore,
		RigStores:           rigStores,
		Sessions:            openSessions,
		WorkBeads:           workBeads,
		WorkItems:           workItems,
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

func ticketRigNameForSling(cfg *config.City, cityPath, workStoreDir, beadID string, hasSourceStoreOwner bool) string {
	if cfg == nil {
		return ""
	}
	if beadID != "" {
		if rig, ok := bdRigForArg(cfg, beadID); ok && strings.TrimSpace(rig.Name) != "" {
			return rig.Name
		}
	}
	if !hasSourceStoreOwner {
		return ""
	}
	return rigNameForStoreDir(cfg, cityPath, workStoreDir)
}

func loadLaneGroupWorkItemsMulti(stores []beads.Store) ([]slingGroupWorkItem, error) {
	type storeBeadKey struct {
		store beads.Store
		id    string
	}
	seen := make(map[storeBeadKey]bool)
	var out []slingGroupWorkItem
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
				out = append(out, slingGroupWorkItem{Store: ws, Bead: b})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Bead.CreatedAt.Equal(out[j].Bead.CreatedAt) {
			return out[i].Bead.CreatedAt.Before(out[j].Bead.CreatedAt)
		}
		return out[i].Bead.ID < out[j].Bead.ID
	})
	return out, nil
}

func loadLaneGroupWorkBeadsMulti(stores []beads.Store) ([]beads.Bead, error) {
	items, err := loadLaneGroupWorkItemsMulti(stores)
	if err != nil {
		return nil, err
	}
	out := make([]beads.Bead, len(items))
	for i, item := range items {
		out[i] = item.Bead
	}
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

	openSessions := make([]sessionpkg.Info, 0, len(in.Sessions))
	for _, s := range in.Sessions {
		if !s.Closed {
			openSessions = append(openSessions, s)
		}
	}

	workByID := make(map[string]beads.Bead, len(in.WorkBeads)+1)
	if len(in.WorkItems) > 0 {
		for _, wi := range in.WorkItems {
			if in.WorkStore == nil || wi.Store == in.WorkStore {
				workByID[wi.Bead.ID] = wi.Bead
			}
		}
	} else {
		for _, wb := range in.WorkBeads {
			workByID[wb.ID] = wb
		}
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
		Sessions:     openSessions,
		WorkByID:     workByID,
	}

	// Preserve any existing claim holder (live or asleep) on an in-progress
	// ticket, and refuse when the holder is outside the group, closed, or
	// missing so repeat group slings never move an in-progress ticket's route.
	if in.Bead.Status == "in_progress" && beadID != "" {
		if res, handled := preserveGroupInProgressTicketHolder(explainIn, openSessions, in.Bead, groupName, beadID, orderedMembers, memberAgents); handled {
			return res
		}
	}

	// Rule 3 for convoys: apply claim-holder and branch affinity to every open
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
				if childRes, handled := preserveGroupInProgressTicketHolder(explainIn, openSessions, child, groupName, child.ID, orderedMembers, memberAgents); handled {
					if childRes.Refused {
						childRes.Line = fmt.Sprintf("not slung: convoy %s child %s is held in progress by %s (not available in group %s)", beadID, child.ID, childRes.BranchHolder, groupName)
						return childRes
					}
					if convoyLane != "" && convoyLane != childRes.PickedLane {
						return slingGroupPickResult{
							GroupName:     groupName,
							Refused:       true,
							RefusalReason: "branch_conflict",
							Line:          fmt.Sprintf("not slung: convoy %s children span multiple lanes (%s and %s)", beadID, convoyLane, childRes.PickedLane),
						}
					}
					convoyLane = childRes.PickedLane
					convoyChild = child.ID
				}
			}
			childIn := in
			childIn.Bead = child
			childIn.BeadID = child.ID
			childMatch := findTicketBranchWorktreeHolder(childIn, orderedMembers, memberAgents, openSessions, child.ID)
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
	branchRes := findTicketBranchWorktreeHolder(in, orderedMembers, memberAgents, openSessions, beadID)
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

	// Filter candidate pick lanes to members eligible for an existing source
	// ticket's rig and reachable store. Inline work without an existing source
	// owner is not pinned to the provisional store's rig, and --force allows
	// cross-rig members that can reach the source store (including custom
	// sling_query lanes).
	hasSourceStoreOwner := in.HasSourceStoreOwner || strings.TrimSpace(in.Bead.ID) != ""
	ticketRig := ticketRigNameForSling(in.Cfg, in.CityPath, in.WorkStoreDir, beadID, hasSourceStoreOwner)
	sourceStoreRef := ""
	if in.Cfg != nil && hasSourceStoreOwner && strings.TrimSpace(in.WorkStoreDir) != "" {
		sourceStoreRef = workflowStoreRefForDir(in.WorkStoreDir, in.CityPath, in.CityName, in.Cfg)
	}
	eligibleMembers := make([]string, 0, len(orderedMembers))
	for _, m := range orderedMembers {
		a := memberAgents[m]
		if !in.Force && ticketRig != "" && strings.TrimSpace(a.Dir) != "" && strings.TrimSpace(a.Dir) != ticketRig {
			continue
		}
		if in.Cfg != nil && hasSourceStoreOwner && sourceStoreRef != "" && !sling.IsCustomSlingQuery(a) {
			if !agentutil.AgentReachesWorkflowStore(sourceStoreRef, &a, in.CityPath, in.Cfg) {
				continue
			}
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
		heldID, hasInProgress, waitingID, load := laneGroupMemberWork(explainIn, in.Cfg, openSessions, in.WorkItems, in.WorkBeads, member, in.WorkStore, beadID)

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
	workItems []slingGroupWorkItem,
	workBeads []beads.Bead,
	member string,
	currentStore beads.Store,
	currentBeadID string,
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

	type loadKey struct {
		store beads.Store
		idx   int
		id    string
	}
	seenLoad := make(map[loadKey]bool)
	var liveClaimKey loadKey
	liveClaimCollapsed := false
	if hasInProgress && inProgressID != "" {
		liveClaimKey = loadKey{store: explainIn.WorkStore, idx: -1, id: inProgressID}
		seenLoad[liveClaimKey] = true
	}

	processBead := func(store beads.Store, idx int, wb beads.Bead, hasStore bool) {
		if wb.Status == "closed" || wb.Type == "session" || wb.Type == "message" {
			return
		}
		if wb.ID == currentBeadID && (!hasStore || currentStore == nil || store == currentStore) {
			return
		}
		routed := normalizeLaneGroupRoute(cfg, wb.Metadata[beadmeta.RoutedToMetadataKey])
		matchesMember := routed != "" && (routed == member || (normMember != "" && routed == normMember))
		assignee := strings.TrimSpace(wb.Assignee)
		assigneeMatches := assigneeMatchesLaneMember(assignee, member, normMember, sessions)

		key := loadKey{store: store, idx: -1, id: wb.ID}
		if !hasStore {
			if hasInProgress && !liveClaimCollapsed && wb.ID == inProgressID {
				key = liveClaimKey
				liveClaimCollapsed = true
			} else {
				key = loadKey{idx: idx, id: wb.ID}
			}
		}

		if wb.Status == "in_progress" && (matchesMember || assigneeMatches) {
			if !hasInProgress {
				inProgressID = wb.ID
				hasInProgress = true
			}
			seenLoad[key] = true
			return
		}
		if matchesMember {
			// A ticket routed to this lane but explicitly assigned/parked on
			// another owner (for example, mayor) is not waiting for this lane
			// to claim it. Blocked and deferred tickets routed here without an
			// outside assignee still hold the lane busy so it is not double-stacked.
			if assignee != "" && !assigneeMatches {
				return
			}
			if waitingID == "" {
				waitingID = wb.ID
			}
			seenLoad[key] = true
		}
	}

	if len(workItems) > 0 {
		for i, item := range workItems {
			processBead(item.Store, i, item.Bead, true)
		}
	} else {
		for i, wb := range workBeads {
			processBead(nil, i, wb, false)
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
	openSessions []sessionpkg.Info,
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

	worktrees, err := collectCandidateWorktrees(in, orderedMembers, memberAgents, openSessions, beadID, listWorktrees, injected)
	if err != nil {
		return branchWorktreeMatchResult{err: err}
	}
	if len(worktrees) == 0 {
		return branchWorktreeMatchResult{}
	}

	var (
		worktreeToLanes map[string][]string
		closedLoaded    bool
		closedSessions  []sessionpkg.Info
	)
	ensureLaneMap := func() map[string][]string {
		if worktreeToLanes == nil {
			worktreeToLanes = mapWorktreePathsToLanes(in.Cfg, in.CityPath, in.CityName, openSessions)
		}
		return worktreeToLanes
	}
	loadClosedSessions := func() []sessionpkg.Info {
		if closedLoaded {
			return closedSessions
		}
		closedLoaded = true
		if len(in.AllSessions) > 0 {
			for _, s := range in.AllSessions {
				if s.Closed {
					closedSessions = append(closedSessions, s)
				}
			}
			return closedSessions
		}
		if in.SessionStore != nil {
			if listed, listErr := sessionFrontDoor(in.SessionStore).List("closed", ""); listErr == nil {
				for _, s := range listed {
					if s.Closed {
						closedSessions = append(closedSessions, s)
					}
				}
			}
		}
		return closedSessions
	}

	matchWorktree := func(wt git.Worktree) []ticketBranchHolder {
		canon := canonicalizeGroupPath(wt.Path)
		lane, ambiguous := matchWorktreePathToLane(canon, ensureLaneMap())
		if len(ambiguous) > 1 {
			holders := make([]ticketBranchHolder, 0, len(ambiguous))
			for _, l := range ambiguous {
				holders = append(holders, ticketBranchHolder{
					lane:         l,
					branch:       wt.Branch,
					worktreePath: wt.Path,
				})
			}
			return holders
		}
		if lane == "" {
			// Lazily recognize a retained worktree owned by a closed session
			// using pure canonical path matching (no git subprocess calls).
			closedLane, closedAmb := matchWorktreePathToClosedSessions(canon, in.Cfg, in.CityPath, loadClosedSessions())
			if len(closedAmb) > 1 {
				holders := make([]ticketBranchHolder, 0, len(closedAmb))
				for _, l := range closedAmb {
					holders = append(holders, ticketBranchHolder{
						lane:         l,
						branch:       wt.Branch,
						worktreePath: wt.Path,
					})
				}
				return holders
			}
			lane = closedLane
		}
		return []ticketBranchHolder{{
			lane:         lane,
			branch:       wt.Branch,
			worktreePath: wt.Path,
		}}
	}

	resolveMatches := func(matchedWTs []git.Worktree) branchWorktreeMatchResult {
		if len(matchedWTs) == 0 {
			return branchWorktreeMatchResult{}
		}
		var matches []ticketBranchHolder
		for _, wt := range matchedWTs {
			matches = append(matches, matchWorktree(wt)...)
		}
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
		var matchedWTs []git.Worktree
		for _, cwt := range worktrees {
			if !isGenericDefaultBranch(workBranch, cwt.defaults) && cwt.wt.Branch == workBranch {
				matchedWTs = append(matchedWTs, cwt.wt)
			}
		}
		if res := resolveMatches(matchedWTs); res.matched || len(res.ambiguous) > 1 {
			return res
		}
	}

	// Tier 2: exact ticket ID match (`gc-1` or `.../gc-1`) across ALL
	// worktrees before any whole-token match so a stacked branch carrying two
	// ticket IDs never beats the exact branch holder.
	if beadID != "" {
		var exactWTs []git.Worktree
		for _, cwt := range worktrees {
			b := cwt.wt.Branch
			if b != "" && (b == beadID || strings.HasSuffix(b, "/"+beadID)) {
				exactWTs = append(exactWTs, cwt.wt)
			}
		}
		if res := resolveMatches(exactWTs); res.matched || len(res.ambiguous) > 1 {
			return res
		}

		// Tier 3: whole-token bead ID match on checked-out branch names.
		re := regexp.MustCompile(`(^|[^[:alnum:].])(` + regexp.QuoteMeta(beadID) + `)([^[:alnum:].]|$)`)
		var tokenWTs []git.Worktree
		for _, cwt := range worktrees {
			if cwt.wt.Branch != "" && re.MatchString(cwt.wt.Branch) {
				tokenWTs = append(tokenWTs, cwt.wt)
			}
		}
		if res := resolveMatches(tokenWTs); res.matched || len(res.ambiguous) > 1 {
			return res
		}
	}

	return branchWorktreeMatchResult{}
}

func collectCandidateWorktrees(
	in slingGroupPickInput,
	orderedMembers []string,
	memberAgents map[string]config.Agent,
	openSessions []sessionpkg.Info,
	beadID string,
	listWorktrees func(dir string) ([]git.Worktree, error),
	injected bool,
) ([]candidateWorktree, error) {
	hasSourceStoreOwner := in.HasSourceStoreOwner || strings.TrimSpace(in.Bead.ID) != ""
	ticketRig := ticketRigNameForSling(in.Cfg, in.CityPath, in.WorkStoreDir, beadID, hasSourceStoreOwner)

	type candidateRepo struct {
		dir      string
		canonDir string
		defaults map[string]bool
	}
	var candidates []candidateRepo
	seenCandDirs := make(map[string]bool)
	addDir := func(dir string, rigName string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		if _, err := os.Stat(dir); err != nil {
			return
		}
		canonDir := canonicalizeGroupPath(dir)
		if canonDir != "" && seenCandDirs[canonDir] {
			return
		}
		if canonDir != "" {
			seenCandDirs[canonDir] = true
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
		candidates = append(candidates, candidateRepo{dir: dir, canonDir: canonDir, defaults: defaults})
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
		for _, s := range openSessions {
			if s.Closed {
				continue
			}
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
		for _, s := range openSessions {
			if s.Closed {
				continue
			}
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
	var listedRoots []string
	alreadyCovered := func(canonDir string) bool {
		if canonDir == "" {
			return false
		}
		if seenPaths[canonDir] {
			return true
		}
		for _, root := range listedRoots {
			if pathWithinDir(canonDir, root) {
				return true
			}
		}
		return false
	}

	var worktrees []candidateWorktree
	for _, cand := range candidates {
		canonDir := cand.canonDir
		if alreadyCovered(canonDir) {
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
			if canonWT != "" {
				listedRoots = append(listedRoots, canonWT)
			}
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

func mapWorktreePathsToLanes(cfg *config.City, cityPath, cityName string, sessions []sessionpkg.Info) map[string][]string {
	out := make(map[string][]string)
	sharedRoots := make(map[string]bool)
	if cityPath != "" {
		sharedRoots[canonicalizeGroupPath(cityPath)] = true
	}
	topLevelCache := make(map[string]string)
	addOwner := func(canonPath, lane string) {
		if canonPath == "" || lane == "" || sharedRoots[canonPath] {
			return
		}
		for _, existing := range out[canonPath] {
			if existing == lane {
				return
			}
		}
		out[canonPath] = append(out[canonPath], lane)
	}
	register := func(rawDir, lane string) {
		canon := canonicalizeGroupPath(rawDir)
		if canon == "" || sharedRoots[canon] {
			return
		}
		addOwner(canon, lane)
		// If work_dir sits in a subdirectory of a real git worktree, also map
		// the worktree's top-level root to this lane (unless it is a shared root).
		top, cached := topLevelCache[canon]
		if !cached {
			top = slingGroupGitTopLevel(rawDir)
			topLevelCache[canon] = top
		}
		if top != "" {
			canonTop := canonicalizeGroupPath(top)
			addOwner(canonTop, lane)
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
	// Secondary signal: open session rows whose worktree path is recorded on the
	// session bead.
	for _, s := range sessions {
		if s.Closed {
			continue
		}
		wd := strings.TrimSpace(s.WorkDir)
		if wd == "" {
			continue
		}
		lane := groupSessionLaneName(s)
		if lane != "" {
			register(resolveAgentDirPath(cityPath, wd), lane)
		}
	}
	return out
}

func groupSessionLaneName(s sessionpkg.Info) string {
	if t := strings.TrimSpace(s.Template); t != "" {
		return t
	}
	if a := strings.TrimSpace(s.Alias); a != "" {
		return a
	}
	return strings.TrimSpace(s.AgentName)
}

func matchWorktreePathToLane(canonWT string, worktreeToLanes map[string][]string) (string, []string) {
	if canonWT == "" {
		return "", nil
	}
	seen := make(map[string]bool)
	var owners []string
	addLanes := func(lanes []string) {
		for _, l := range lanes {
			if l == "" || seen[l] {
				continue
			}
			seen[l] = true
			owners = append(owners, l)
		}
	}
	addLanes(worktreeToLanes[canonWT])

	// Subdirectory fallback: if lane work_dirs lie strictly underneath this
	// worktree root (e.g. `<wt>/packages/app`), collect all distinct owners.
	prefix := canonWT + string(filepath.Separator)
	var subDirs []string
	for mappedDir := range worktreeToLanes {
		if strings.HasPrefix(mappedDir, prefix) {
			subDirs = append(subDirs, mappedDir)
		}
	}
	sort.Strings(subDirs)
	for _, mappedDir := range subDirs {
		addLanes(worktreeToLanes[mappedDir])
	}

	if len(owners) == 1 {
		return owners[0], nil
	}
	if len(owners) > 1 {
		return "", owners
	}
	return "", nil
}

func matchWorktreePathToClosedSessions(canonWT string, cfg *config.City, cityPath string, closedSessions []sessionpkg.Info) (string, []string) {
	if canonWT == "" || len(closedSessions) == 0 {
		return "", nil
	}
	sharedRoots := make(map[string]bool)
	if cityPath != "" {
		sharedRoots[canonicalizeGroupPath(cityPath)] = true
	}
	if cfg != nil {
		for _, r := range cfg.Rigs {
			if strings.TrimSpace(r.Path) != "" {
				sharedRoots[canonicalizeGroupPath(resolveAgentDirPath(cityPath, r.Path))] = true
			}
		}
	}
	if sharedRoots[canonWT] {
		return "", nil
	}
	prefix := canonWT + string(filepath.Separator)
	seen := make(map[string]bool)
	var owners []string
	for _, s := range closedSessions {
		wd := strings.TrimSpace(s.WorkDir)
		if wd == "" {
			continue
		}
		canonWD := canonicalizeGroupPath(resolveAgentDirPath(cityPath, wd))
		if canonWD == "" || sharedRoots[canonWD] {
			continue
		}
		if canonWD != canonWT && !strings.HasPrefix(canonWD, prefix) {
			continue
		}
		lane := groupSessionLaneName(s)
		if lane == "" || seen[lane] {
			continue
		}
		seen[lane] = true
		owners = append(owners, lane)
	}
	if len(owners) == 1 {
		return owners[0], nil
	}
	if len(owners) > 1 {
		return "", owners
	}
	return "", nil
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

func preserveGroupInProgressTicketHolder(
	explainIn dispatchExplainInput,
	sessions []sessionpkg.Info,
	bead beads.Bead,
	groupName, beadID string,
	orderedMembers []string,
	memberAgents map[string]config.Agent,
) (slingGroupPickResult, bool) {
	if bead.Status != "in_progress" || strings.TrimSpace(bead.ID) == "" {
		return slingGroupPickResult{}, false
	}
	binding, err := resolveBoundDispatchScope(dispatchScopeRequest{
		TargetCityPath:     explainIn.CityPath,
		Cfg:                explainIn.Cfg,
		SessionStore:       explainIn.SessionStore,
		Sessions:           sessions,
		ResolveHolder:      true,
		Ticket:             &bead,
		AllowNonLiveHolder: true,
	})
	if err != nil {
		return slingGroupPickResult{}, false
	}
	if binding.HasHolderSession {
		if binding.HolderSession.Closed {
			holderLabel := binding.HolderLabel
			if holderLabel == "" {
				holderLabel = groupSessionDisplayName(binding.HolderSession)
			}
			return slingGroupPickResult{
				GroupName:     groupName,
				Refused:       true,
				RefusalReason: "assigned",
				BranchHolder:  holderLabel,
				Line:          fmt.Sprintf("not slung: %s is held in progress by closed session %s", beadID, holderLabel),
			}, true
		}
		holderLane := matchSessionToGroupMember(binding.HolderSession, orderedMembers, explainIn.Cfg)
		if holderLane != "" {
			claimKind := "holds claim"
			if binding.HolderSessionLive {
				claimKind = "holds active claim"
			}
			return slingGroupPickResult{
				GroupName:   groupName,
				PickedLane:  holderLane,
				PickedAgent: memberAgents[holderLane],
				Line:        fmt.Sprintf("picked: lane %s of %s (%s on %s)", holderLane, groupName, claimKind, beadID),
			}, true
		}
		holderLabel := binding.HolderLabel
		if holderLabel == "" {
			holderLabel = groupSessionDisplayName(binding.HolderSession)
		}
		return slingGroupPickResult{
			GroupName:     groupName,
			Refused:       true,
			RefusalReason: "assigned",
			BranchHolder:  holderLabel,
			Line:          fmt.Sprintf("not slung: %s is held in progress by %s (not in group %s)", beadID, holderLabel, groupName),
		}, true
	}
	if binding.HolderUnresolved {
		holderLabel := binding.HolderLabel
		if holderLabel == "" {
			holderLabel = strings.TrimSpace(bead.Assignee)
		}
		return slingGroupPickResult{
			GroupName:     groupName,
			Refused:       true,
			RefusalReason: "assigned",
			BranchHolder:  holderLabel,
			Line:          fmt.Sprintf("not slung: %s is held in progress by %s (session unavailable)", beadID, holderLabel),
		}, true
	}
	return slingGroupPickResult{}, false
}

func findLiveGroupTicketHolder(explainIn dispatchExplainInput, sessions []sessionpkg.Info, bead beads.Bead) (sessionpkg.Info, bool) {
	if bead.Status != "in_progress" || strings.TrimSpace(bead.ID) == "" {
		return sessionpkg.Info{}, false
	}
	binding, err := resolveBoundDispatchScope(dispatchScopeRequest{
		TargetCityPath: explainIn.CityPath,
		Cfg:            explainIn.Cfg,
		SessionStore:   explainIn.SessionStore,
		Sessions:       sessions,
		ResolveHolder:  true,
		Ticket:         &bead,
	})
	if err != nil || !binding.HasHolderSession || !binding.HolderSessionLive {
		return sessionpkg.Info{}, false
	}
	return binding.HolderSession, true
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
