package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/agentutil"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/git"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// slingGroupPickInput holds the read-only inputs for picking a lane from a
// configured [[lane_group]].
type slingGroupPickInput struct {
	Cfg           *config.City
	CityPath      string
	CityName      string
	RigContext    string
	WorkStoreDir  string
	Group         config.LaneGroup
	Bead          beads.Bead
	BeadID        string
	Now           time.Time
	SessionStore  beads.Store
	WorkStore     beads.Store
	RigStores     map[string]beads.Store
	Sessions      []sessionpkg.Info
	WorkBeads     []beads.Bead
	ListWorktrees func(dir string) ([]git.Worktree, error)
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

type slingGroupResolutionState struct {
	active bool
	result slingGroupPickResult
}

var (
	slingGroupResolutionMu     sync.Mutex
	activeSlingGroupResolution slingGroupResolutionState
)

func setSlingGroupResolution(res slingGroupPickResult) {
	slingGroupResolutionMu.Lock()
	activeSlingGroupResolution = slingGroupResolutionState{active: true, result: res}
	slingGroupResolutionMu.Unlock()
}

func currentSlingGroupResolution() slingGroupResolutionState {
	slingGroupResolutionMu.Lock()
	defer slingGroupResolutionMu.Unlock()
	return activeSlingGroupResolution
}

func clearSlingGroupResolution() {
	slingGroupResolutionMu.Lock()
	activeSlingGroupResolution = slingGroupResolutionState{}
	slingGroupResolutionMu.Unlock()
}

// resolveSlingLaneGroupTarget checks whether target names a configured
// [[lane_group]] after resolveAgentIdentity has already failed (so a sling to
// a configured lane by name is never moved). When no group matches, it returns
// ok=false, exitCode=0 without opening stores or performing git I/O.
func resolveSlingLaneGroupTarget(
	cfg *config.City,
	cityPath, cityName, target, beadOrFormula string,
	sourceBead existingSlingSourceBead,
	isFormula, dryRun, jsonOutput bool,
	stdout, stderr io.Writer,
) (config.Agent, bool, int) {
	clearSlingGroupResolution()
	rigCtx := currentRigContext(cfg)
	group, found := config.FindLaneGroup(cfg, target, rigCtx)
	if !found {
		return config.Agent{}, false, 0
	}

	firstAgent, hasMember := firstResolvedLaneGroupMember(cfg, group, rigCtx)
	if !hasMember {
		res := slingGroupPickResult{
			GroupName:     strings.TrimSpace(group.Name),
			Refused:       true,
			RefusalReason: "invalid_group",
			Line:          fmt.Sprintf("not slung: lane group %s has no configured lanes", strings.TrimSpace(group.Name)),
		}
		return config.Agent{}, false, emitSlingGroupRefusal(res, beadOrFormula, jsonOutput, stdout, stderr)
	}

	workStoreDir, workStore, errCode, errMsg := openSlingStore(cfg, cityPath, beadOrFormula, sourceBead, firstAgent)
	if errCode != "" {
		if jsonOutput {
			return config.Agent{}, false, writeJSONError(stdout, stderr, errCode, errMsg, 1)
		}
		fmt.Fprintln(stderr, errMsg) //nolint:errcheck // best-effort stderr
		return config.Agent{}, false, 1
	}
	defer func() { _ = closeBeadStoreHandle(workStore) }()

	var (
		sessStore beads.Store
		closeSess = func() {}
	)
	if !samePath(workStoreDir, cityPath) && cityPath != "" {
		if cityStore, err := slingOpenCityStore(cityPath); err == nil && cityStore != nil {
			sessStore = cliSessionStore(cityStore, cfg, cityPath)
			closeSess = func() { _ = closeBeadStoreHandle(cityStore) }
		}
	}
	if sessStore == nil {
		sessStore = cliSessionStore(workStore, cfg, cityPath)
	}
	defer closeSess()

	var rigStores map[string]beads.Store
	if rigName := rigNameForStoreDir(cfg, cityPath, workStoreDir); rigName != "" {
		rigStores = map[string]beads.Store{rigName: workStore}
	}

	var (
		bead   beads.Bead
		beadID string
	)
	if !isFormula {
		trimmed := strings.TrimSpace(beadOrFormula)
		if sourceBead.exists || (trimmed != "" && !looksLikeInlineText(cfg, trimmed)) {
			beadID = trimmed
			if b, ok := readSlingConfirmBeadLive(workStore, trimmed); ok {
				bead = b
				beadID = b.ID
			}
		}
	}

	var sessions []sessionpkg.Info
	if sessStore != nil {
		if list, err := sessionFrontDoor(sessStore).List("", ""); err == nil {
			sessions = list
		}
	}
	workBeads := loadLaneGroupWorkBeads(workStore)

	res := pickSlingLaneGroup(slingGroupPickInput{
		Cfg:          cfg,
		CityPath:     cityPath,
		CityName:     cityName,
		RigContext:   rigCtx,
		WorkStoreDir: workStoreDir,
		Group:        group,
		Bead:         bead,
		BeadID:       beadID,
		Now:          time.Now().UTC(),
		SessionStore: sessStore,
		WorkStore:    workStore,
		RigStores:    rigStores,
		Sessions:     sessions,
		WorkBeads:    workBeads,
	})
	if res.Refused {
		return config.Agent{}, false, emitSlingGroupRefusal(res, beadID, jsonOutput, stdout, stderr)
	}
	if !dryRun {
		setSlingGroupResolution(res)
	}
	return res.PickedAgent, true, 0
}

func emitSlingGroupRefusal(res slingGroupPickResult, beadID string, jsonOutput bool, stdout, stderr io.Writer) int {
	if jsonOutput {
		action := "inspect lane group"
		if res.BranchHolder != "" {
			action = fmt.Sprintf("sling to %s", res.BranchHolder)
		}
		payload := slingJSONResult{
			SchemaVersion: "1",
			Success:       false,
			Target:        res.GroupName,
			Method:        "bead",
			BeadID:        strings.TrimSpace(beadID),
			Routed:        false,
			Queued:        false,
			DryRun:        false,
			Claim: &slingJSONClaim{
				State:      "not_slung",
				Reason:     res.RefusalReason,
				Action:     action,
				Behind:     res.BranchHolder,
				Group:      res.GroupName,
				PickedLine: res.Line,
			},
		}
		if err := writeCLIJSONLine(stdout, payload); err != nil {
			fmt.Fprintf(stderr, "gc sling: %v\n", err) //nolint:errcheck // best-effort stderr
			return 1
		}
		return 2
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

func loadLaneGroupWorkBeads(workStore beads.Store) []beads.Bead {
	if workStore == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []beads.Bead
	for _, status := range []string{"open", "in_progress"} {
		items, err := beads.HandlesFor(workStore).Live.List(beads.ListQuery{
			Status:   status,
			TierMode: beads.FederatedReadTier,
		})
		if err != nil {
			continue
		}
		for _, b := range items {
			if b.Type == "session" || b.Type == "message" || seen[b.ID] {
				continue
			}
			seen[b.ID] = true
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// pickSlingLaneGroup selects the lane for a group-targeted sling:
//  1. If any lane worktree holds the ticket's branch, route back to that lane
//     when it belongs to the group, or refuse naming that lane when it does not.
//  2. Otherwise pick the first group lane with no ticket in progress and none
//     routed and waiting (and not suspended, held, or workspace-bound).
//  3. When every lane in the group is busy, queue on the least-loaded eligible
//     lane (ties broken by declaration order) and mark AllBusy=true so the sling
//     reports "queued:" naming each lane's ticket and returns immediately.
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

	// Rule 3: A ticket whose branch is checked out in a lane's worktree goes
	// back to that lane or is refused naming that lane when it is outside the group.
	if match, ok := findTicketBranchWorktreeHolder(in, orderedMembers, memberAgents, beadID); ok {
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
		BeforeRoute:  true,
	}

	type memberState struct {
		lane        string
		busy        bool
		unavailable bool
		load        int
	}

	sessions := dispatchSessionsIn(in.SessionStore, in.Sessions)
	explainIn.Scanned = sessions
	var (
		picked      string
		busyEntries []string
		behindIDs   []string
		states      = make([]memberState, 0, len(orderedMembers))
	)
	for _, member := range orderedMembers {
		agent := memberAgents[member]
		heldID, hasInProgress, waitingID, load := laneGroupMemberWork(explainIn, in.Cfg, sessions, in.WorkBeads, member, beadID)
		st := memberState{lane: member, load: load}
		switch {
		case hasInProgress:
			st.busy = true
			busyEntries = append(busyEntries, fmt.Sprintf("%s holds %s", member, heldID))
			behindIDs = append(behindIDs, heldID)
		case waitingID != "":
			st.busy = true
			busyEntries = append(busyEntries, fmt.Sprintf("%s holds %s (routed)", member, waitingID))
			behindIDs = append(behindIDs, waitingID)
		case agent.Suspended:
			st.busy = true
			st.unavailable = true
			busyEntries = append(busyEntries, fmt.Sprintf("%s is suspended", member))
		default:
			if unavailDesc, unavail := laneGroupMemberUnavailable(explainIn, sessions, member, beadID, now); unavail {
				st.busy = true
				st.unavailable = true
				busyEntries = append(busyEntries, unavailDesc)
			} else if picked == "" {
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

	// Every lane in the group is busy/unavailable: queue onto the least-loaded
	// available lane (breaking ties by declared group order) and report queued.
	fallback := orderedMembers[0]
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

func laneGroupMemberWork(
	explainIn dispatchExplainInput,
	cfg *config.City,
	sessions []dispatchSession,
	workBeads []beads.Bead,
	member, currentBeadID string,
) (inProgressID string, hasInProgress bool, waitingID string, load int) {
	if heldID, busy := dispatchLaneBusyClaim(explainIn, sessions, member); busy && heldID != currentBeadID {
		inProgressID = heldID
		hasInProgress = true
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
		matchesMember := routed == member
		if wb.Status == "in_progress" && (matchesMember || strings.TrimSpace(wb.Assignee) == member) {
			if !hasInProgress {
				inProgressID = wb.ID
				hasInProgress = true
			}
			seenLoad[wb.ID] = true
			continue
		}
		if matchesMember {
			if waitingID == "" {
				waitingID = wb.ID
			}
			seenLoad[wb.ID] = true
		}
	}
	return inProgressID, hasInProgress, waitingID, len(seenLoad)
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
	sessions []dispatchSession,
	member, currentBeadID string,
	now time.Time,
) (string, bool) {
	matched := explainIn.lane(sessions, member).sessions
	for _, s := range matched {
		if dispatchSessionIsLive(s.Info) {
			return "", false
		}
	}
	for _, s := range matched {
		if wb, ok := detectWorkspaceBoundSession(explainIn, s, currentBeadID); ok {
			return fmt.Sprintf("%s is bound to %s", member, wb.oldID), true
		}
	}
	for _, s := range matched {
		if dispatchSessionIsHeld(s.Info, now, true) {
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

var slingGroupListWorktrees = func(dir string) ([]git.Worktree, error) {
	return git.New(dir).WorktreeList()
}

func findTicketBranchWorktreeHolder(
	in slingGroupPickInput,
	orderedMembers []string,
	memberAgents map[string]config.Agent,
	beadID string,
) (ticketBranchHolder, bool) {
	workBranch := strings.TrimSpace(strings.TrimPrefix(in.Bead.Metadata[beadmeta.WorkBranchMetadataKey], "refs/heads/"))
	if workBranch == "" && beadID == "" {
		return ticketBranchHolder{}, false
	}

	listWorktrees := in.ListWorktrees
	if listWorktrees == nil {
		listWorktrees = slingGroupListWorktrees
	}

	worktreeToLane := mapWorktreePathsToLanes(in.Cfg, in.CityPath, in.CityName, in.Sessions)
	worktrees, defaultBranches := collectCandidateWorktrees(in, orderedMembers, memberAgents, beadID, listWorktrees)
	if len(worktrees) == 0 {
		return ticketBranchHolder{}, false
	}

	matchWorktree := func(wt git.Worktree) ticketBranchHolder {
		canon := canonicalizeGroupPath(wt.Path)
		return ticketBranchHolder{
			lane:         worktreeToLane[canon],
			branch:       wt.Branch,
			worktreePath: wt.Path,
		}
	}

	// Priority 1: exact match against bead's explicit gc.work_branch (ignoring
	// generic default branches such as main/master so a stale default-branch
	// stamp never collides with the rig root checkout).
	if workBranch != "" && !isGenericDefaultBranch(workBranch, defaultBranches) {
		for _, wt := range worktrees {
			if wt.Branch == workBranch {
				return matchWorktree(wt), true
			}
		}
	}

	// Priority 2: whole-token bead ID match on any worktree's checked-out branch
	// (e.g. "gc-42" or "feat/gc-42", never colliding with "gc-420" or "gc-42.1").
	if beadID != "" {
		re := regexp.MustCompile(`(^|[^[:alnum:].])(` + regexp.QuoteMeta(beadID) + `)([^[:alnum:].]|$)`)
		for _, wt := range worktrees {
			if wt.Branch != "" && re.MatchString(wt.Branch) {
				return matchWorktree(wt), true
			}
		}
	}

	return ticketBranchHolder{}, false
}

func collectCandidateWorktrees(
	in slingGroupPickInput,
	orderedMembers []string,
	memberAgents map[string]config.Agent,
	beadID string,
	listWorktrees func(dir string) ([]git.Worktree, error),
) ([]git.Worktree, map[string]bool) {
	defaultBranches := map[string]bool{"main": true, "master": true}
	if in.Cfg != nil {
		for _, r := range in.Cfg.Rigs {
			if db := strings.TrimSpace(r.EffectiveDefaultBranch()); db != "" {
				defaultBranches[db] = true
			}
		}
	}
	var candidateDirs []string
	addDir := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		if _, err := os.Stat(dir); err != nil {
			return
		}
		candidateDirs = append(candidateDirs, dir)
	}

	if in.Cfg != nil && beadID != "" {
		if rd := rigDirForBead(in.Cfg, beadID); rd != "" {
			addDir(resolveAgentDirPath(in.CityPath, rd))
		}
	}
	for _, member := range orderedMembers {
		a := memberAgents[member]
		if rd := rigDirForAgent(in.Cfg, a); rd != "" {
			addDir(resolveAgentDirPath(in.CityPath, rd))
		}
	}
	addDir(in.WorkStoreDir)
	if in.Cfg != nil {
		for i := range in.Cfg.Agents {
			a := in.Cfg.Agents[i]
			if strings.TrimSpace(a.WorkDir) == "" {
				continue
			}
			if dir, err := resolveConfiguredWorkDirPath(in.CityPath, in.CityName, a.QualifiedName(), &a, in.Cfg.Rigs); err == nil {
				addDir(dir)
			}
		}
	}
	for _, s := range in.Sessions {
		if wd := strings.TrimSpace(s.WorkDir); wd != "" {
			addDir(resolveAgentDirPath(in.CityPath, wd))
		}
	}

	seenPaths := make(map[string]bool)
	var worktrees []git.Worktree
	for _, dir := range candidateDirs {
		canonDir := canonicalizeGroupPath(dir)
		if seenPaths[canonDir] {
			continue
		}
		wts, err := listWorktrees(dir)
		if err != nil || len(wts) == 0 {
			seenPaths[canonDir] = true
			continue
		}
		if db := strings.TrimSpace(defaultBranchFor(dir)); db != "" {
			defaultBranches[db] = true
		}
		for _, wt := range wts {
			canonWT := canonicalizeGroupPath(wt.Path)
			if seenPaths[canonWT] {
				continue
			}
			seenPaths[canonWT] = true
			wt.Branch = strings.TrimSpace(strings.TrimPrefix(wt.Branch, "refs/heads/"))
			worktrees = append(worktrees, wt)
		}
	}
	return worktrees, defaultBranches
}

func mapWorktreePathsToLanes(cfg *config.City, cityPath, cityName string, sessions []sessionpkg.Info) map[string]string {
	out := make(map[string]string)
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
		for i := range cfg.Agents {
			a := cfg.Agents[i]
			if strings.TrimSpace(a.WorkDir) == "" {
				continue
			}
			dir, err := resolveConfiguredWorkDirPath(cityPath, cityName, a.QualifiedName(), &a, cfg.Rigs)
			if err != nil || strings.TrimSpace(dir) == "" {
				continue
			}
			canon := canonicalizeGroupPath(dir)
			if sharedRoots[canon] {
				continue
			}
			out[canon] = a.QualifiedName()
		}
	}
	// Secondary signal: session rows (open/live first, then closed) for lanes
	// whose worktree path is recorded on the session bead.
	addSession := func(s sessionpkg.Info) {
		wd := strings.TrimSpace(s.WorkDir)
		if wd == "" {
			return
		}
		canon := canonicalizeGroupPath(resolveAgentDirPath(cityPath, wd))
		if sharedRoots[canon] {
			return
		}
		if _, exists := out[canon]; exists {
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
			out[canon] = lane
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
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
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
