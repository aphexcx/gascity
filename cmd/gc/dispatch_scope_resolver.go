package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gastownhall/gascity/internal/bdflags"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

var errUnboundDispatchScope = errors.New("caller scope or store selector cannot be bound to target city")

// dispatchScopeRequest describes a store, caller, holder, or wake lookup that
// must be bound to one target city and one store before any read, ack, stamp,
// notice, wake, or route decision runs.
type dispatchScopeRequest struct {
	TargetCityPath string
	ScopeRoot      string
	Cfg            *config.City
	WorkStore      beads.Store
	SessionStore   beads.Store
	FallbackStores []beads.Store
	Sessions       []sessionpkg.Info

	// Store-binding checks for bd passthrough and by-ID class-door paths.
	BDArgs                []string
	RequireBdStoreAtScope bool

	// Ambient caller identity resolution bound to TargetCityPath.
	ResolveCaller bool
	Env           []string

	// Ticket holder resolution bound to TargetCityPath.
	ResolveHolder      bool
	Ticket             *beads.Bead
	AllowNonLiveHolder bool

	// Wake-session ownership validation bound to TargetCityPath.
	WakeSessionID string
}

// dispatchScopeBinding is the validated single-city, single-store binding
// returned by resolveBoundDispatchScope.
type dispatchScopeBinding struct {
	CityPath      string
	ScopeRoot     string
	SelectorFlags []string
	WorkStore     beads.Store
	SessionStore  beads.Store

	CallerSession    sessionpkg.Info
	HasCallerSession bool

	HolderSession     sessionpkg.Info
	HasHolderSession  bool
	HolderSessionLive bool
	HolderUnresolved  bool
	HolderLabel       string

	WakeStore      beads.Store
	WakeSession    sessionpkg.Info
	HasWakeSession bool
}

// resolveBoundDispatchScope is the single resolver for store selectors, ambient
// caller session identities, ticket holder identities, and wake targets across
// dispatch confirmation, comment notices, mail ack/send, and lane groups.
//
// It binds every requested handle to one target city and one store and refuses
// selector or storage mismatches rather than mixing stores. An ambient identity
// from another city or an unknown GC_SESSION_ID is treated as a non-session
// caller in TargetCityPath with no alias fallback.
func resolveBoundDispatchScope(req dispatchScopeRequest) (dispatchScopeBinding, error) {
	cityPath := canonicalizeDispatchScopePath(req.TargetCityPath)
	scopeRoot := canonicalizeDispatchScopePath(req.ScopeRoot)
	if scopeRoot == "" {
		scopeRoot = cityPath
	}

	out := dispatchScopeBinding{
		CityPath:     cityPath,
		ScopeRoot:    scopeRoot,
		WorkStore:    req.WorkStore,
		SessionStore: req.SessionStore,
	}

	if req.RequireBdStoreAtScope {
		if err := validateBdStoreAtScope(req.WorkStore, scopeRoot); err != nil {
			return dispatchScopeBinding{}, err
		}
	}

	if len(req.BDArgs) > 0 {
		flags, err := validateBdSelectorFlagsForScope(req.BDArgs, scopeRoot)
		if err != nil {
			return dispatchScopeBinding{}, err
		}
		out.SelectorFlags = flags
	}

	if req.ResolveCaller {
		if info, ok := resolveBoundCallerSession(cityPath, req.Cfg, req.SessionStore, req.Env); ok {
			out.CallerSession = info
			out.HasCallerSession = true
		}
	}

	if req.ResolveHolder && req.Ticket != nil {
		resolveBoundTicketHolder(cityPath, req.Cfg, req.SessionStore, req.Sessions, *req.Ticket, req.AllowNonLiveHolder, &out)
	}

	if wakeID := strings.TrimSpace(req.WakeSessionID); wakeID != "" {
		if store, info, ok := resolveBoundWakeSession(cityPath, req.Cfg, req.SessionStore, req.FallbackStores, wakeID); ok {
			out.WakeStore = store
			out.WakeSession = info
			out.HasWakeSession = true
		}
	}

	return out, nil
}

func unwrapDispatchStore(store beads.Store) beads.Store {
	cur := store
	for i := 0; i < 8 && cur != nil; i++ {
		targeter, ok := cur.(beads.ConditionalWritesResolveTargeter)
		if !ok {
			break
		}
		next := targeter.ConditionalWritesResolveTarget()
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	return cur
}

func validateBdStoreAtScope(store beads.Store, scopeRoot string) error {
	if store == nil || scopeRoot == "" {
		return fmt.Errorf("%w: missing store or scope root", errUnboundDispatchScope)
	}
	bdStore, ok := unwrapDispatchStore(store).(*beads.BdStore)
	if !ok {
		return fmt.Errorf("%w: store is not a bd workspace store at %s", errUnboundDispatchScope, scopeRoot)
	}
	storeDir := canonicalizeDispatchScopePath(bdStore.Dir())
	if storeDir == "" || !sameCleanPath(storeDir, scopeRoot) {
		return fmt.Errorf("%w: bd store dir %q does not match scope %q", errUnboundDispatchScope, storeDir, scopeRoot)
	}
	return nil
}

func validateBdSelectorFlagsForScope(bdArgs []string, scopeRoot string) ([]string, error) {
	globalVals := bdflags.GlobalValueFlags()
	var (
		flags       []string
		dbVal       string
		databaseVal string
		dirVal      string
	)
	for i := 0; i < len(bdArgs); i++ {
		arg := bdArgs[i]
		if arg == "--" {
			break
		}
		switch {
		case strings.HasPrefix(arg, "--db="):
			v := strings.TrimSpace(strings.TrimPrefix(arg, "--db="))
			dbVal = v
			flags = append(flags, arg)
			continue
		case arg == "--db":
			if i+1 < len(bdArgs) {
				dbVal = strings.TrimSpace(bdArgs[i+1])
				flags = append(flags, arg, bdArgs[i+1])
				i++
			}
			continue
		case strings.HasPrefix(arg, "--database="):
			v := strings.TrimSpace(strings.TrimPrefix(arg, "--database="))
			databaseVal = v
			flags = append(flags, arg)
			continue
		case arg == "--database":
			if i+1 < len(bdArgs) {
				databaseVal = strings.TrimSpace(bdArgs[i+1])
				flags = append(flags, arg, bdArgs[i+1])
				i++
			}
			continue
		case strings.HasPrefix(arg, "--directory="):
			v := strings.TrimSpace(strings.TrimPrefix(arg, "--directory="))
			dirVal = v
			flags = append(flags, arg)
			continue
		case strings.HasPrefix(arg, "-C="):
			v := strings.TrimSpace(strings.TrimPrefix(arg, "-C="))
			dirVal = v
			flags = append(flags, arg)
			continue
		case arg == "-C" || arg == "--directory":
			if i+1 < len(bdArgs) {
				dirVal = strings.TrimSpace(bdArgs[i+1])
				flags = append(flags, arg, bdArgs[i+1])
				i++
			}
			continue
		}
		if !strings.Contains(arg, "=") && globalVals[arg] && i+1 < len(bdArgs) {
			i++
		}
	}

	if scopeRoot == "" {
		if dbVal != "" || databaseVal != "" || dirVal != "" {
			return nil, fmt.Errorf("%w: selector flags supplied without scope root", errUnboundDispatchScope)
		}
		return flags, nil
	}

	if dirVal != "" {
		resolvedDir := dirVal
		if !filepath.IsAbs(resolvedDir) {
			resolvedDir = filepath.Join(scopeRoot, resolvedDir)
		}
		canonDir := canonicalizeDispatchScopePath(resolvedDir)
		if !sameCleanPath(canonDir, scopeRoot) {
			return nil, fmt.Errorf("%w: directory selector %q does not match scope %q", errUnboundDispatchScope, dirVal, scopeRoot)
		}
	}

	if dbVal != "" {
		resolvedDB := dbVal
		if !filepath.IsAbs(resolvedDB) {
			resolvedDB = filepath.Join(scopeRoot, resolvedDB)
		}
		canonDB := canonicalizeDispatchScopePath(resolvedDB)
		canonBeadsDir := canonicalizeDispatchScopePath(filepath.Join(scopeRoot, ".beads"))
		if !pathWithinDir(canonDB, canonBeadsDir) {
			return nil, fmt.Errorf("%w: --db %q lies outside %q", errUnboundDispatchScope, dbVal, canonBeadsDir)
		}
	}

	if databaseVal != "" {
		expectedDB := scopeMetadataDoltDatabase(scopeRoot)
		if expectedDB == "" || expectedDB != databaseVal {
			return nil, fmt.Errorf("%w: --database %q does not match scope database %q", errUnboundDispatchScope, databaseVal, expectedDB)
		}
	}

	return flags, nil
}

func scopeMetadataDoltDatabase(scopeRoot string) string {
	raw, err := os.ReadFile(filepath.Join(scopeRoot, ".beads", "metadata.json"))
	if err != nil {
		return ""
	}
	var doc struct {
		DoltDatabase string `json:"dolt_database"`
		Database     string `json:"database"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	if db := strings.TrimSpace(doc.DoltDatabase); db != "" {
		return db
	}
	return strings.TrimSpace(doc.Database)
}

func dispatchEnvLookup(env []string, key string) string {
	if env == nil {
		return strings.TrimSpace(os.Getenv(key))
	}
	return strings.TrimSpace(hookClaimEnvValue(env, key))
}

func ambientEnvBelongsToForeignCity(targetCityPath string, cfg *config.City, env []string) bool {
	if targetCityPath == "" {
		return false
	}
	for _, key := range []string{"GC_CITY", "GC_CITY_PATH"} {
		raw := dispatchEnvLookup(env, key)
		if raw == "" {
			continue
		}
		canon := canonicalizeDispatchScopePath(raw)
		if canon != "" && !sameCleanPath(canon, targetCityPath) {
			return true
		}
	}
	if dir := dispatchEnvLookup(env, "GC_DIR"); dir != "" {
		if dirBelongsToForeignCity(dir, targetCityPath, cfg) {
			return true
		}
	}
	return false
}

func resolveBoundCallerSession(cityPath string, cfg *config.City, sessStore beads.Store, env []string) (sessionpkg.Info, bool) {
	if sessStore == nil {
		return sessionpkg.Info{}, false
	}
	if ambientEnvBelongsToForeignCity(cityPath, cfg, env) {
		return sessionpkg.Info{}, false
	}
	front := sessionFrontDoor(sessStore)

	// When GC_SESSION_ID is present it is authoritative: either it resolves by
	// exact session ID inside the target city's store or the caller is a
	// non-session caller in this city. Never fall back to alias/agent env vars.
	if rawID := dispatchEnvLookup(env, "GC_SESSION_ID"); rawID != "" {
		if info, err := front.Get(rawID); err == nil {
			if !sessionBelongsToForeignCity(info, cityPath, cfg) {
				return info, true
			}
			return sessionpkg.Info{}, false
		}
		if id, err := sessionpkg.ResolveSessionIDByExactID(sessStore, rawID); err == nil {
			if info, err := front.Get(id); err == nil {
				if !sessionBelongsToForeignCity(info, cityPath, cfg) {
					return info, true
				}
			}
		}
		return sessionpkg.Info{}, false
	}

	// Only when GC_SESSION_ID is absent and ambient city matches (or is unset)
	// may GC_ALIAS / GC_AGENT identify a session inside the target city.
	for _, key := range []string{"GC_ALIAS", "GC_AGENT"} {
		cand := dispatchEnvLookup(env, key)
		if cand == "" || strings.EqualFold(cand, "human") {
			continue
		}
		if id, err := resolveSessionIDWithConfig(cityPath, cfg, sessStore, cand); err == nil {
			if info, err := front.Get(id); err == nil {
				if !sessionBelongsToForeignCity(info, cityPath, cfg) {
					return info, true
				}
			}
		}
	}
	return sessionpkg.Info{}, false
}

func resolveBoundTicketHolder(
	cityPath string,
	cfg *config.City,
	sessStore beads.Store,
	preListed []sessionpkg.Info,
	ticket beads.Bead,
	allowNonLive bool,
	out *dispatchScopeBinding,
) {
	if strings.TrimSpace(ticket.ID) == "" {
		return
	}
	if ticketBelongsToForeignCity(ticket, cityPath, cfg) {
		return
	}

	sessions := preListed
	var front *sessionpkg.Store
	if sessStore != nil {
		front = sessionFrontDoor(sessStore)
		if sessions == nil {
			if listed, err := front.List("", ""); err == nil {
				sessions = listed
			}
		}
	}

	ticketSession := strings.TrimSpace(ticket.Metadata[beadmeta.SessionIDMetadataKey])
	if ticketSession != "" {
		for _, s := range sessions {
			if s.ID != ticketSession {
				continue
			}
			if sessionBelongsToForeignCity(s, cityPath, cfg) {
				if allowNonLive {
					out.HolderUnresolved = true
					out.HolderLabel = ticketSession
				}
				return
			}
			live := dispatchSessionIsLive(s)
			if live || allowNonLive {
				out.HolderSession = s
				out.HasHolderSession = true
				out.HolderSessionLive = live
				out.HolderLabel = groupSessionDisplayName(s)
			}
			return
		}
		// O(1) exact-ID lookup catches asleep or closed holders without listing
		// all closed sessions when allowNonLive is requested.
		if allowNonLive && front != nil {
			if info, err := front.Get(ticketSession); err == nil && !sessionBelongsToForeignCity(info, cityPath, cfg) {
				out.HolderSession = info
				out.HasHolderSession = true
				out.HolderSessionLive = dispatchSessionIsLive(info)
				out.HolderLabel = groupSessionDisplayName(info)
				return
			}
		}
		// Never fall back from an explicit gc.session_id to alias/assignee.
		if allowNonLive {
			out.HolderUnresolved = true
			out.HolderLabel = ticketSession
		}
		return
	}

	// No explicit gc.session_id on the ticket: match only sessions bound to the
	// target city, preferring a live reverse-claim match, then a live assignee
	// match, then (when allowNonLive) an open asleep assignee match.
	var (
		liveAssigneeMatch   sessionpkg.Info
		hasLiveAssignee     bool
		asleepAssigneeMatch sessionpkg.Info
		hasAsleepAssignee   bool
	)
	assignee := strings.TrimSpace(ticket.Assignee)
	for _, s := range sessions {
		if sessionBelongsToForeignCity(s, cityPath, cfg) {
			continue
		}
		live := dispatchSessionIsLive(s)
		if live && front != nil {
			if claimed, err := front.CurrentClaimBeadID(s.ID); err == nil && strings.TrimSpace(claimed) == ticket.ID && ticketOwnerMatchesSession(ticket, s) {
				out.HolderSession = s
				out.HasHolderSession = true
				out.HolderSessionLive = true
				out.HolderLabel = groupSessionDisplayName(s)
				return
			}
		}
		if assignee == "" || !ticketOwnerMatchesSession(ticket, s) {
			continue
		}
		if live {
			if !hasLiveAssignee {
				liveAssigneeMatch = s
				hasLiveAssignee = true
			}
		} else if allowNonLive && !s.Closed && !hasAsleepAssignee {
			asleepAssigneeMatch = s
			hasAsleepAssignee = true
		}
	}
	if hasLiveAssignee {
		out.HolderSession = liveAssigneeMatch
		out.HasHolderSession = true
		out.HolderSessionLive = true
		out.HolderLabel = groupSessionDisplayName(liveAssigneeMatch)
		return
	}
	if allowNonLive && hasAsleepAssignee {
		out.HolderSession = asleepAssigneeMatch
		out.HasHolderSession = true
		out.HolderSessionLive = false
		out.HolderLabel = groupSessionDisplayName(asleepAssigneeMatch)
		return
	}
	if allowNonLive && assignee != "" {
		out.HolderUnresolved = true
		out.HolderLabel = assignee
	}
}

func resolveBoundWakeSession(cityPath string, cfg *config.City, primary beads.Store, fallbacks []beads.Store, sessionID string) (beads.Store, sessionpkg.Info, bool) {
	candidates := make([]beads.Store, 0, 1+len(fallbacks))
	if primary != nil {
		candidates = append(candidates, primary)
	}
	for _, fb := range fallbacks {
		if fb != nil && fb != primary {
			candidates = append(candidates, fb)
		}
	}
	for _, st := range candidates {
		info, err := sessionFrontDoor(st).Get(sessionID)
		if err != nil {
			continue
		}
		if sessionBelongsToForeignCity(info, cityPath, cfg) {
			return nil, sessionpkg.Info{}, false
		}
		return st, info, true
	}
	return nil, sessionpkg.Info{}, false
}

func sessionBelongsToForeignCity(info sessionpkg.Info, targetCityPath string, cfg *config.City) bool {
	if targetCityPath == "" {
		return false
	}
	if wd := strings.TrimSpace(info.WorkDir); wd != "" {
		if dirBelongsToForeignCity(wd, targetCityPath, cfg) {
			return true
		}
	}
	return false
}

func ticketBelongsToForeignCity(ticket beads.Bead, targetCityPath string, cfg *config.City) bool {
	if targetCityPath == "" || len(ticket.Metadata) == 0 {
		return false
	}
	for _, key := range []string{beadmeta.CityPathMetadataKey, "city_path"} {
		if raw := strings.TrimSpace(ticket.Metadata[key]); raw != "" {
			canon := canonicalizeDispatchScopePath(raw)
			if canon != "" && !sameCleanPath(canon, targetCityPath) {
				return true
			}
		}
	}
	for _, key := range []string{beadmeta.LegacyWorkDirMetadataKey, beadmeta.WorkDirMetadataKey} {
		if wd := strings.TrimSpace(ticket.Metadata[key]); wd != "" {
			if dirBelongsToForeignCity(wd, targetCityPath, cfg) {
				return true
			}
		}
	}
	return false
}

func dirBelongsToForeignCity(dir, targetCityPath string, cfg *config.City) bool {
	canonTarget := canonicalizeDispatchScopePath(targetCityPath)
	canonDir := canonicalizeDispatchScopePath(dir)
	if canonTarget == "" || canonDir == "" {
		return false
	}
	if pathWithinDir(canonDir, canonTarget) {
		return false
	}
	if cfg != nil {
		for _, r := range cfg.Rigs {
			if strings.TrimSpace(r.Path) == "" {
				continue
			}
			rigRoot := canonicalizeDispatchScopePath(resolveStoreScopeRoot(canonTarget, r.Path))
			if rigRoot != "" && pathWithinDir(canonDir, rigRoot) {
				return false
			}
		}
	}
	// Walk upward from dir looking for an enclosing city.toml; if one exists
	// and does not match targetCityPath, dir belongs to a different city.
	cur := canonDir
	for {
		if hasCityMarker(cur) {
			return !sameCleanPath(cur, canonTarget)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

func hasCityMarker(dir string) bool {
	if info, err := os.Stat(filepath.Join(dir, "city.toml")); err == nil && !info.IsDir() {
		return true
	}
	return false
}

func pathWithinDir(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	if sameCleanPath(path, dir) {
		return true
	}
	prefix := filepath.Clean(dir) + string(filepath.Separator)
	return strings.HasPrefix(filepath.Clean(path), prefix)
}

func canonicalizeDispatchScopePath(path string) string {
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
	// Walk up parent prefixes when the leaf does not yet exist (for example, an
	// explicit --db path inside a symlinked parent directory).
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

// resolveConfirmDefaultMailSender routes default sender resolution through
// resolveBoundDispatchScope when [dispatch] confirm = "on" so an ambient
// session identity from another city never maps to a same-alias session in the
// target city (returning handled=false when confirm is off to preserve base
// switch-off behavior byte-for-byte).
func resolveConfirmDefaultMailSender(cityPath string, cfg *config.City, sessStore beads.Store, resolvedID *string) (string, bool, bool) {
	if !mailConfirmEnabledForConfig(cfg) {
		return "", false, false
	}
	binding, err := resolveBoundDispatchScope(dispatchScopeRequest{
		TargetCityPath: cityPath,
		Cfg:            cfg,
		SessionStore:   sessStore,
		ResolveCaller:  true,
	})
	if err != nil || !binding.HasCallerSession {
		if resolvedID != nil {
			*resolvedID = ""
		}
		return "human", true, true
	}
	if resolvedID != nil {
		*resolvedID = binding.CallerSession.ID
	}
	addr := strings.TrimSpace(sessionpkg.MailboxAddressFromInfo(binding.CallerSession))
	if addr == "" {
		addr = binding.CallerSession.ID
	}
	return addr, true, true
}

// dispatchLoadedConfigEntry holds an in-flight loaded city config pushed by
// upstream callers (doBd by-ID class door and doPrime) so key-gated helpers can
// test [dispatch] confirm without reloading city.toml or re-emitting warnings.
type dispatchLoadedConfigEntry struct {
	cityPath string
	cfg      *config.City
}

var (
	dispatchLoadedConfigMu    sync.Mutex
	dispatchLoadedConfigStack []dispatchLoadedConfigEntry
)

func withDispatchLoadedConfig(cityPath string, cfg *config.City) func() {
	if strings.TrimSpace(cityPath) == "" || cfg == nil {
		return func() {}
	}
	canon := canonicalizeDispatchScopePath(cityPath)
	dispatchLoadedConfigMu.Lock()
	dispatchLoadedConfigStack = append(dispatchLoadedConfigStack, dispatchLoadedConfigEntry{
		cityPath: canon,
		cfg:      cfg,
	})
	idx := len(dispatchLoadedConfigStack) - 1
	dispatchLoadedConfigMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			dispatchLoadedConfigMu.Lock()
			defer dispatchLoadedConfigMu.Unlock()
			if idx < len(dispatchLoadedConfigStack) && dispatchLoadedConfigStack[idx].cfg == cfg && dispatchLoadedConfigStack[idx].cityPath == canon {
				dispatchLoadedConfigStack = append(dispatchLoadedConfigStack[:idx], dispatchLoadedConfigStack[idx+1:]...)
				return
			}
			for i := len(dispatchLoadedConfigStack) - 1; i >= 0; i-- {
				if dispatchLoadedConfigStack[i].cfg == cfg && dispatchLoadedConfigStack[i].cityPath == canon {
					dispatchLoadedConfigStack = append(dispatchLoadedConfigStack[:i], dispatchLoadedConfigStack[i+1:]...)
					return
				}
			}
		})
	}
}

func lookupDispatchLoadedConfig(cityPath string) (*config.City, bool) {
	canon := canonicalizeDispatchScopePath(cityPath)
	if canon == "" {
		return nil, false
	}
	dispatchLoadedConfigMu.Lock()
	defer dispatchLoadedConfigMu.Unlock()
	for i := len(dispatchLoadedConfigStack) - 1; i >= 0; i-- {
		if sameCleanPath(dispatchLoadedConfigStack[i].cityPath, canon) {
			return dispatchLoadedConfigStack[i].cfg, true
		}
	}
	return nil, false
}

func lookupAmbientDispatchLoadedConfig() (string, *config.City, bool) {
	flagCity := strings.TrimSpace(cityFlag)
	var canonFlag string
	if flagCity != "" {
		canonFlag = canonicalizeDispatchScopePath(flagCity)
	}
	dispatchLoadedConfigMu.Lock()
	defer dispatchLoadedConfigMu.Unlock()
	if len(dispatchLoadedConfigStack) == 0 {
		return "", nil, false
	}
	top := dispatchLoadedConfigStack[len(dispatchLoadedConfigStack)-1]
	if canonFlag != "" && !sameCleanPath(top.cityPath, canonFlag) {
		return "", nil, false
	}
	return top.cityPath, top.cfg, true
}
