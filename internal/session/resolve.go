package session

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

// Resolution errors returned by ResolveSessionID.
var (
	ErrSessionNotFound = errors.New("session not found")
	ErrAmbiguous       = errors.New("ambiguous session identifier")
	// ErrSessionLookupIncomplete reports a metadata lookup whose ownership
	// re-read did not return every candidate it found. The lookup fails
	// closed: an unread holder is never treated as absent.
	ErrSessionLookupIncomplete = errors.New("session lookup incomplete")
)

// ResolveSessionID resolves a user-provided identifier to a bead ID.
// It first attempts a direct store lookup; if the identifier exists as
// a session bead, it is returned immediately. Otherwise, it resolves against
// live identifiers: open exact session_name matches first, then open exact
// current alias matches. Normal session targeting does not fall through to
// template, agent_name, or historical alias compatibility identifiers.
// When a bead has both alias and session_name equal to the identifier, a
// separate session_name-only bead owns the identifier; the dual bead remains
// the session_name match only when no other session_name match exists.
//
// Returns ErrSessionNotFound if no live match is found, or ErrAmbiguous
// (wrapped with details) if multiple sessions match the identifier.
func ResolveSessionID(store beads.Store, identifier string) (string, error) {
	return resolveSessionID(store, identifier, false)
}

// ResolveSessionIDAllowClosed is the read-only variant of ResolveSessionID.
// When no live identifier claims the requested identifier, it falls back to
// closed exact alias and session_name matches so closed sessions remain
// inspectable by their stable current handles.
func ResolveSessionIDAllowClosed(store beads.Store, identifier string) (string, error) {
	return resolveSessionID(store, identifier, true)
}

// ResolveSessionIDByExactID resolves only direct bead ID matches.
func ResolveSessionIDByExactID(store beads.Store, identifier string) (string, error) {
	_, id, err := ResolveSessionBeadByExactID(store, identifier)
	return id, err
}

// ResolveSessionBeadByExactID is like ResolveSessionIDByExactID but also
// returns the loaded session bead, so callers that immediately need it can
// avoid a second store.Get.
func ResolveSessionBeadByExactID(store beads.Store, identifier string) (beads.Bead, string, error) {
	if store == nil {
		return beads.Bead{}, "", fmt.Errorf("session store unavailable")
	}
	b, err := store.Get(identifier)
	if err == nil && IsSessionBeadOrRepairable(b) {
		normalizeEmptyType(&b)
		return b, b.ID, nil
	}
	if err != nil && !errors.Is(err, beads.ErrNotFound) {
		return beads.Bead{}, "", fmt.Errorf("looking up session %q: %w", identifier, err)
	}
	return beads.Bead{}, "", fmt.Errorf("%w: %q", ErrSessionNotFound, identifier)
}

// ResolveSessionRecordByExactID is the domain-object twin of
// ResolveSessionBeadByExactID: it performs the SAME single store.Get, the same
// IsSessionBeadOrRepairable acceptance, the same in-memory empty-type normalize,
// and the same error contract (wrapped "looking up session %q" for a hard store
// error, ErrSessionNotFound for an absent or non-session id) — but projects the
// resolved bead onto the typed session record (Info + PersistedResponse) instead
// of returning a raw beads.Bead. It keeps the worker-boundary resolve+construct
// path (cmd/gc/worker_handle.go) at a single store Get while removing the raw
// bead from the interior. Pair it with worker.Factory.SessionByRecord.
func ResolveSessionRecordByExactID(store beads.Store, identifier string) (Info, PersistedResponse, error) {
	if store == nil {
		return Info{}, PersistedResponse{}, fmt.Errorf("session store unavailable")
	}
	b, err := store.Get(identifier)
	if err == nil && IsSessionBeadOrRepairable(b) {
		normalizeEmptyType(&b)
		return infoFromPersistedBead(b), PersistedResponseFromBead(b), nil
	}
	if err != nil && !errors.Is(err, beads.ErrNotFound) {
		return Info{}, PersistedResponse{}, fmt.Errorf("looking up session %q: %w", identifier, err)
	}
	return Info{}, PersistedResponse{}, fmt.Errorf("%w: %q", ErrSessionNotFound, identifier)
}

// ResolveSessionRecordByExactIDReadOnly is ResolveSessionRecordByExactID using
// beads.GetReadOnly so per-prompt hooks perform one strict read-only lookup by
// exact bead ID without touching bd's write-side startup maintenance or
// querying the issues table by metadata.
func ResolveSessionRecordByExactIDReadOnly(store beads.Store, identifier string) (Info, PersistedResponse, error) {
	if store == nil {
		return Info{}, PersistedResponse{}, fmt.Errorf("session store unavailable")
	}
	b, err := beads.GetReadOnly(store, identifier)
	if err == nil && IsSessionBeadOrRepairable(b) {
		normalizeEmptyType(&b)
		return infoFromPersistedBead(b), PersistedResponseFromBead(b), nil
	}
	if err != nil && !errors.Is(err, beads.ErrNotFound) {
		return Info{}, PersistedResponse{}, fmt.Errorf("looking up session %q: %w", identifier, err)
	}
	return Info{}, PersistedResponse{}, fmt.Errorf("%w: %q", ErrSessionNotFound, identifier)
}

func resolveSessionID(store beads.Store, identifier string, allowClosed bool) (string, error) {
	if id, err := ResolveSessionIDByExactID(store, identifier); err == nil {
		return id, nil
	} else if !errors.Is(err, ErrSessionNotFound) {
		return "", err
	}

	lookupIdentifier := strings.TrimSpace(identifier)
	if lookupIdentifier == "" {
		return "", fmt.Errorf("%w: %q", ErrSessionNotFound, identifier)
	}

	bySessionName, err := listSessionBeadsByMetadata(store, "session_name", lookupIdentifier, false)
	if err != nil {
		return "", fmt.Errorf("listing sessions by session_name: %w", err)
	}
	bySessionName = filterOutAliasMatches(bySessionName, lookupIdentifier)
	if len(bySessionName) > 0 {
		return chooseSessionMatch(identifier, bySessionName)
	}

	byAlias, err := listSessionBeadsByMetadata(store, "alias", lookupIdentifier, false)
	if err != nil {
		return "", fmt.Errorf("listing sessions by alias: %w", err)
	}
	if len(byAlias) > 0 {
		return chooseSessionMatch(identifier, byAlias)
	}
	if !allowClosed {
		return "", fmt.Errorf("%w: %q", ErrSessionNotFound, identifier)
	}

	bySessionName, err = listSessionBeadsByMetadata(store, "session_name", lookupIdentifier, true)
	if err != nil {
		return "", fmt.Errorf("listing closed sessions by session_name: %w", err)
	}
	bySessionName = filterOutAliasMatches(bySessionName, lookupIdentifier)
	openSessionName, closedSessionName := splitOpen(bySessionName)
	if len(openSessionName) > 0 {
		return chooseSessionMatch(identifier, openSessionName)
	}
	if len(closedSessionName) > 0 {
		return chooseSessionMatch(identifier, closedSessionName)
	}

	byAlias, err = listSessionBeadsByMetadata(store, "alias", lookupIdentifier, true)
	if err != nil {
		return "", fmt.Errorf("listing closed sessions by alias: %w", err)
	}
	openAlias, closedAlias := splitOpen(byAlias)
	if len(openAlias) > 0 {
		return chooseSessionMatch(identifier, openAlias)
	}
	if len(closedAlias) > 0 {
		return chooseSessionMatch(identifier, closedAlias)
	}
	return "", fmt.Errorf("%w: %q", ErrSessionNotFound, identifier)
}

func listSessionBeadsByMetadata(store beads.Store, key, value string, allowClosed bool) ([]beads.Bead, error) {
	base := beads.ListQuery{
		IncludeClosed: allowClosed,
		TierMode:      beads.TierBoth,
	}
	if !allowClosed {
		// Session bead status is open/closed; richer lifecycle states live in
		// metadata. Treat any other raw status as invalid for live resolution.
		base.Status = "open"
	}
	return listSessionBeadsByTypedMetadata(store, base, key, value, false)
}

// Each ID takes one SQLite variable. Leave room below 32,766 for other
// predicates on the live read, as in the convoy ownership probe.
const sessionOwnershipBatch = 30000

// listSessionBeadsByTypedMetadata queries session beads matching metadata
// key=value in two narrowed legs across both tiers:
//  1. empty-type records carrying the gc:session label (EmptyType: true, Label: LabelSession)
//  2. typed session records (Type: BeadType)
//
// Reading empty-type rows before typed rows ensures a concurrent "" -> "session"
// repair between the two legs cannot drop a holder from both queries. Any
// candidate IDs are then re-read in bounded live ID-scoped lists so
// canonical ownership uses the exact same freshness and cross-tier precedence
// as List itself (never a stale cache Get or single-tier Get).
//
// A single batch keeps the store's order. Across batches we restore list
// order over the union of both legs. Every candidate must come back
// from the re-read; a candidate it omits is a read that did not finish, so the
// lookup fails with ErrSessionLookupIncomplete rather than treating that holder
// as gone.
func listSessionBeadsByTypedMetadata(store beads.Store, base beads.ListQuery, key, value string, repair bool) ([]beads.Bead, error) {
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	if store == nil || key == "" || value == "" {
		return nil, nil
	}
	base.Metadata = map[string]string{key: value}
	if base.TierMode == beads.TierIssues {
		base.TierMode = beads.TierBoth
	}
	if base.Status == "open" {
		base.ExactStatus = true
	}

	if !base.Live && !base.IncludesClosed() {
		if cached, ok := store.(cachedListStore); ok {
			if rows, hit := cached.CachedList(base); hit {
				return finishSessionMetadataMatches(store, rows, repair), nil
			}
		}
	}

	emptyQuery := base
	emptyQuery.Type = ""
	emptyQuery.EmptyType = true
	emptyQuery.Label = LabelSession
	empty, err := store.List(emptyQuery)
	if err != nil {
		return nil, err
	}

	typedQuery := base
	typedQuery.Type = BeadType
	typedQuery.EmptyType = false
	typedQuery.Label = ""
	typed, err := store.List(typedQuery)
	if err != nil {
		return nil, err
	}

	if len(empty) == 0 && len(typed) == 0 {
		return nil, nil
	}

	candidateIDs := make(map[string]struct{}, len(empty)+len(typed))
	ids := make([]string, 0, len(empty)+len(typed))
	for _, group := range [][]beads.Bead{empty, typed} {
		for _, b := range group {
			if _, dup := candidateIDs[b.ID]; dup {
				continue
			}
			candidateIDs[b.ID] = struct{}{}
			ids = append(ids, b.ID)
		}
	}

	ownerQuery := beads.ListQuery{
		IncludeClosed:    true,
		TierMode:         base.TierMode,
		Live:             true,
		Sort:             base.Sort,
		SkipDependencies: base.SkipDependencies,
	}
	live := beads.HandlesFor(store).Live
	returned := make(map[string]struct{}, len(ids))
	matched := make([]beads.Bead, 0, len(ids))
	for batch := range slices.Chunk(ids, sessionOwnershipBatch) {
		ownerQuery.IDs = batch
		owners, err := live.List(ownerQuery)
		if err != nil {
			return nil, err
		}
		for _, b := range owners {
			if _, ok := candidateIDs[b.ID]; !ok {
				continue
			}
			returned[b.ID] = struct{}{}
			if base.Matches(b) {
				matched = append(matched, b)
			}
		}
	}
	if missing := unreadSessionCandidates(ids, returned); len(missing) > 0 {
		return nil, fmt.Errorf("session lookup %s=%q: ownership re-read did not return candidate(s) %s: %w",
			key, value, strings.Join(missing, ", "), ErrSessionLookupIncomplete)
	}
	if len(ids) > sessionOwnershipBatch {
		beads.SortMergedList(matched, base.Sort)
	}
	return finishSessionMetadataMatches(store, matched, repair), nil
}

// unreadSessionCandidates lists, in candidate order, the ids the ownership
// re-read did not return.
func unreadSessionCandidates(ids []string, returned map[string]struct{}) []string {
	var missing []string
	for _, id := range ids {
		if _, ok := returned[id]; !ok {
			missing = append(missing, id)
		}
	}
	return missing
}

func finishSessionMetadataMatches(store beads.Store, rows []beads.Bead, repair bool) []beads.Bead {
	if len(rows) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rows))
	out := make([]beads.Bead, 0, len(rows))
	for _, b := range rows {
		if _, dup := seen[b.ID]; dup || !IsSessionBeadOrRepairable(b) {
			continue
		}
		seen[b.ID] = struct{}{}
		if repair {
			RepairEmptyType(store, &b)
		} else {
			normalizeEmptyType(&b)
		}
		out = append(out, b)
	}
	return out
}

func filterOutAliasMatches(in []beads.Bead, identifier string) []beads.Bead {
	hasSessionNameOnlyMatch := false
	for _, b := range in {
		if strings.TrimSpace(b.Metadata["alias"]) != identifier {
			hasSessionNameOnlyMatch = true
			break
		}
	}
	if !hasSessionNameOnlyMatch {
		return in
	}
	// Demote dual alias/session_name beads only when another session_name
	// match can own the identifier; otherwise session_name still wins.
	out := in[:0]
	for _, b := range in {
		if strings.TrimSpace(b.Metadata["alias"]) == identifier {
			continue
		}
		out = append(out, b)
	}
	return out
}

func splitOpen(in []beads.Bead) (open, closed []beads.Bead) {
	for _, b := range in {
		if b.Status == "closed" {
			closed = append(closed, b)
			continue
		}
		open = append(open, b)
	}
	return open, closed
}

func chooseSessionMatch(identifier string, matches []beads.Bead) (string, error) {
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w: %q", ErrSessionNotFound, identifier)
	case 1:
		return matches[0].ID, nil
	default:
		var ids []string
		for _, m := range matches {
			ids = append(ids, fmt.Sprintf("%s (%s)", m.ID, sessionIdentifierLabel(m)))
		}
		return "", fmt.Errorf("%w: %q matches %d sessions: %s", ErrAmbiguous, identifier, len(matches), strings.Join(ids, ", "))
	}
}

// hasSessionLabel returns true if the bead carries the gc:session label.
func hasSessionLabel(b beads.Bead) bool {
	for _, l := range b.Labels {
		if l == LabelSession {
			return true
		}
	}
	return false
}

// IsSessionBeadOrRepairable returns true if the bead is either a proper
// session bead (Type == "session") or a broken session bead (empty type
// but carries the gc:session label). The latter can occur after crashes
// or schema migrations that leave partially-written records.
func IsSessionBeadOrRepairable(b beads.Bead) bool {
	if b.Type == BeadType {
		return true
	}
	return b.Type == "" && hasSessionLabel(b)
}

// hasSessionLabelInfo is the Info mirror of hasSessionLabel: it reports whether
// the projected labels carry the gc:session marker.
func hasSessionLabelInfo(i Info) bool {
	for _, l := range i.Labels {
		if l == LabelSession {
			return true
		}
	}
	return false
}

// IsSessionBeadOrRepairableInfo is the session.Info mirror of
// IsSessionBeadOrRepairable: a proper session bead (Type == BeadType) or a
// crash/migration-damaged bead (empty Type carrying the gc:session label).
// Info.Type and Info.Labels project both inputs verbatim, so the two agree.
func IsSessionBeadOrRepairableInfo(i Info) bool {
	if i.Type == BeadType {
		return true
	}
	return i.Type == "" && hasSessionLabelInfo(i)
}

// RepairEmptyType fixes a session bead with an empty type field by
// setting it to "session". Only call it from paths that already mutate
// or materialize the bead; read-only resolution normalizes in memory
// instead. This is a best-effort repair — if the store update fails,
// the failure is logged and the in-memory bead is still patched so the
// current operation can proceed.
func RepairEmptyType(store beads.Store, b *beads.Bead) {
	if b.Type != "" {
		return
	}
	t := BeadType
	if err := store.Update(b.ID, beads.UpdateOpts{Type: &t}); err != nil {
		log.Printf("session %s: repairing empty bead type: %v", b.ID, err)
	}
	b.Type = BeadType
}

// normalizeEmptyType patches an empty session bead type in memory only,
// so read-only resolution paths can select repairable beads exactly as
// before without writing to the store. Persisting the repair is the job
// of RepairEmptyType, called from explicitly-mutating paths.
func normalizeEmptyType(b *beads.Bead) {
	if b.Type == "" {
		b.Type = BeadType
	}
}

func sessionIdentifierLabel(b beads.Bead) string {
	for _, field := range []string{
		b.Metadata["alias"],
		b.Metadata["session_name"],
	} {
		if field != "" {
			return field
		}
	}
	if b.Metadata["template"] != "" {
		return b.Metadata["template"]
	}
	return b.Title
}
