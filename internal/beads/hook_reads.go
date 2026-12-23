package beads

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/go-sql-driver/mysql"
	beadslib "github.com/steveyegge/beads"
)

// ReadOnlyGetter is an optional capability implemented by stores that can
// serve a single-bead Get in strict read-only mode (for BdStore, passing
// `--readonly` to `bd show` so per-prompt hook reads skip bd's write-side
// startup maintenance and Dolt write-lock contention).
type ReadOnlyGetter interface {
	GetReadOnly(id string) (Bead, error)
}

// ReadOnlyLister is an optional capability implemented by stores that can
// serve List queries in strict read-only mode.
type ReadOnlyLister interface {
	ListReadOnly(query ListQuery) ([]Bead, error)
}

// EphemeralLister is an optional capability implemented by stores that can
// query the ephemeral (wisps) plane directly without running the paired
// issues-table list scan. Callers that know a bead class is always written
// ephemeral (such as Gas City mail in the per-prompt hook path) use this to
// drop the issues-side twin when the backing store supports it.
type EphemeralLister interface {
	ListEphemeral(query ListQuery) ([]Bead, error)
}

// ErrReadOnlyUnsupported signals that a Store wrapper implements ReadOnlyGetter
// or ReadOnlyLister only to forward the capability, but its backing store does
// not implement it. Callers fall back to Store.Get / Store.List.
var ErrReadOnlyUnsupported = errors.New("read-only access unsupported by backing store")

// ErrEphemeralListUnsupported signals that a Store wrapper implements
// EphemeralLister only to forward the capability, or the backing bd CLI does
// not support `bd query`. Callers fall back to Store.List.
var ErrEphemeralListUnsupported = errors.New("ephemeral-only list unsupported by backing store")

// GetReadOnly retrieves a single bead by exact ID using ReadOnlyGetter when
// supported by store, falling back transparently to store.Get.
func GetReadOnly(store Store, id string) (Bead, error) {
	if store == nil {
		return Bead{}, fmt.Errorf("getting bead %q: store unavailable", id)
	}
	if ro, ok := store.(ReadOnlyGetter); ok {
		b, err := ro.GetReadOnly(id)
		if !errors.Is(err, ErrReadOnlyUnsupported) {
			return b, err
		}
	}
	return store.Get(id)
}

// ListReadOnly lists beads using ReadOnlyLister when supported by store,
// falling back transparently to store.List.
func ListReadOnly(store Store, query ListQuery) ([]Bead, error) {
	if store == nil {
		return nil, fmt.Errorf("listing beads: store unavailable")
	}
	if ro, ok := store.(ReadOnlyLister); ok {
		bs, err := ro.ListReadOnly(query)
		if !errors.Is(err, ErrReadOnlyUnsupported) {
			return bs, err
		}
	}
	return store.List(query)
}

func (s *BdStore) readonlyUnsupported() bool {
	s.readonlyMu.Lock()
	defer s.readonlyMu.Unlock()
	return s.readonlyLatchedUnsupported
}

func (s *BdStore) latchReadonlyUnsupported() {
	s.readonlyMu.Lock()
	s.readonlyLatchedUnsupported = true
	s.readonlyMu.Unlock()
}

func (s *BdStore) useReadOnlyFlag() bool {
	if s.readonlyUnsupported() {
		return false
	}
	proxied, err := s.persistsProxiedServerMode()
	if err != nil || proxied {
		return false
	}
	return true
}

func prependReadOnly(useReadOnly bool, args ...string) []string {
	if !useReadOnly {
		return args
	}
	out := make([]string, 0, len(args)+1)
	out = append(out, "--readonly")
	out = append(out, args...)
	return out
}

func isBdReadonlyUnsupported(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "unknown flag: --readonly") ||
		strings.Contains(text, "flag provided but not defined: -readonly") ||
		strings.Contains(text, `unknown subcommand "--readonly"`) ||
		strings.Contains(text, `unknown command "--readonly"`) ||
		strings.Contains(text, "proxy.readonly.unsupported") ||
		strings.Contains(text, "readonly is not supported") ||
		strings.Contains(text, "read-only mode is not supported")
}

// GetReadOnly retrieves a bead by exact ID via `bd --readonly show --json <id>`
// when the scope's topology supports strict read-only mode, automatically
// falling back to plain Get when `--readonly` is unsupported.
func (s *BdStore) GetReadOnly(id string) (Bead, error) {
	useRO := s.useReadOnlyFlag()
	b, err := s.getWithReadOnly(id, useRO)
	if useRO && err != nil && isBdReadonlyUnsupported(err) {
		s.latchReadonlyUnsupported()
		return s.getWithReadOnly(id, false)
	}
	return b, err
}

func (s *BdStore) getWithReadOnly(id string, useReadOnly bool) (Bead, error) {
	out, err := s.runBDTransientRead(prependReadOnly(useReadOnly, "show", "--json", id)...)
	if err != nil {
		if !isBdBeadNotFound(err) {
			return Bead{}, fmt.Errorf("getting bead %q: %w", id, err)
		}
		if isWispQueryableID(id) {
			wisps, queryErr := s.getEphemeralByIDWithReadOnly(id, useReadOnly)
			for _, b := range wisps {
				if b.ID == id {
					return b, nil
				}
			}
			if queryErr != nil && !isBdBeadNotFound(queryErr) {
				return Bead{}, fmt.Errorf("getting bead %q: %w", id, queryErr)
			}
		}
		return Bead{}, fmt.Errorf("getting bead %q: %w", id, ErrNotFound)
	}
	var issues []bdIssue
	if err := json.Unmarshal(extractJSON(out), &issues); err != nil {
		return Bead{}, fmt.Errorf("bd show: parsing JSON: %w", err)
	}
	if len(issues) == 0 {
		return Bead{}, fmt.Errorf("getting bead %q: %w", id, ErrNotFound)
	}
	bead := issues[0].toBead()
	if bead.ID != id {
		return Bead{}, &IDCollisionError{Requested: id, Resolved: bead.ID}
	}
	return bead, nil
}

func (s *BdStore) getEphemeralByIDWithReadOnly(id string, useReadOnly bool) ([]Bead, error) {
	clause := "ephemeral=true AND id=" + id
	out, err := s.runBDTransientRead(prependReadOnly(useReadOnly, "query", "--json", clause, "--all", "--limit", "1")...)
	if err != nil {
		if isBdQueryUnsupported(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("bd query (wisp by id): %w", err)
	}
	issues, parseErr := parseIssuesTolerant(extractJSON(out))
	result := make([]Bead, len(issues))
	for i := range issues {
		result[i] = issues[i].toBead()
		result[i].Ephemeral = true
	}
	if parseErr != nil {
		return result, fmt.Errorf("bd query (wisp by id): %w", parseErr)
	}
	return result, nil
}

// ListReadOnly executes a List query using `--readonly` when supported,
// pushing rich assignee and label-exclusion predicates into the wisp leg.
func (s *BdStore) ListReadOnly(query ListQuery) ([]Bead, error) {
	if !query.HasFilter() && !query.AllowScan {
		return nil, fmt.Errorf("bd list: %w", ErrQueryRequiresScan)
	}
	useRO := s.useReadOnlyFlag()
	found, err := s.listByTierWithOptions(query, useRO, true)
	if useRO && err != nil && isBdReadonlyUnsupported(err) {
		s.latchReadonlyUnsupported()
		found, err = s.listByTierWithOptions(query, false, true)
	}
	if err == nil && len(found) == 0 && listReadIsWholeLedger(query) {
		s.noticeIfStoreCannotSeeItsLedger("bd list")
	}
	return found, err
}

// ListEphemeral queries only the ephemeral (wisps) plane via `bd [--readonly]
// query --json "ephemeral=true AND ..."` without issuing the paired issues-side
// `bd list` scan. Multi-route Assignees and ExcludeLabels are pushed into the
// query expression when syntactically safe. Returns ErrEphemeralListUnsupported
// when the installed bd does not support `bd query`.
func (s *BdStore) ListEphemeral(query ListQuery) ([]Bead, error) {
	if !query.HasFilter() && !query.AllowScan {
		return nil, fmt.Errorf("bd query (wisps): %w", ErrQueryRequiresScan)
	}
	useRO := s.useReadOnlyFlag()
	found, unsupported, err := s.listEphemeralDirect(query, useRO, true)
	if useRO && err != nil && isBdReadonlyUnsupported(err) {
		s.latchReadonlyUnsupported()
		found, unsupported, err = s.listEphemeralDirect(query, false, true)
	}
	if unsupported {
		return nil, ErrEphemeralListUnsupported
	}
	return found, err
}

func (s *BdStore) listByTierWithOptions(query ListQuery, useReadOnly, pushRichPredicates bool) ([]Bead, error) {
	if isIDOnlyExactListQuery(query) {
		return s.listByIDsWithReadOnly(query, useReadOnly)
	}
	switch query.TierMode {
	case TierWisps:
		listQ := query
		listQ.TierMode = TierWisps
		listResult, listErr := s.listViaBDListWithReadOnly(listQ, useReadOnly)

		ephemeralQ := query
		ephemeralQ.TierMode = TierWisps
		ephemeralResult, ephemeralErr := s.listEphemeralWithOptions(ephemeralQ, useReadOnly, pushRichPredicates)

		return mergeListTierResults(query, "bd list wisps tier", listResult, listErr, ephemeralResult, ephemeralErr)
	case TierBoth:
		listQ := query
		listQ.TierMode = TierBoth
		listResult, listErr := s.listViaBDListWithReadOnly(listQ, useReadOnly)

		ephemeralQ := query
		ephemeralQ.TierMode = TierWisps
		ephemeralResult, ephemeralErr := s.listEphemeralWithOptions(ephemeralQ, useReadOnly, pushRichPredicates)

		return mergeListTierResults(query, "bd list both tiers", listResult, listErr, ephemeralResult, ephemeralErr)
	}
	return s.listViaBDListWithReadOnly(query, useReadOnly)
}

func (s *BdStore) listEphemeralWithOptions(query ListQuery, useReadOnly, pushRichPredicates bool) ([]Bead, error) {
	found, unsupported, err := s.listEphemeralDirect(query, useReadOnly, pushRichPredicates)
	if unsupported {
		return nil, nil
	}
	return found, err
}

func (s *BdStore) listEphemeralDirect(query ListQuery, useReadOnly, pushRichPredicates bool) ([]Bead, bool, error) {
	clauses := []string{"ephemeral=true"}
	serverFilteredOnly := true

	if pushRichPredicates {
		clauses, serverFilteredOnly = appendBdQueryClause(clauses, serverFilteredOnly, "label", query.Label)
		clauses, serverFilteredOnly = appendBdQueryClause(clauses, serverFilteredOnly, "status", query.Status)
		clauses, serverFilteredOnly = appendBdQueryClause(clauses, serverFilteredOnly, "type", query.Type)
		clauses, serverFilteredOnly = appendBdQueryExcludeLabels(clauses, serverFilteredOnly, query.ExcludeLabels)
		clauses, serverFilteredOnly = appendBdQueryAssignees(clauses, serverFilteredOnly, query)
		clauses, serverFilteredOnly = appendBdQueryClause(clauses, serverFilteredOnly, "parent", query.ParentID)
	} else {
		serverQuery, clientFilteredAssignees := bdServerQueryForAssignees(query)
		serverFilteredOnly = !clientFilteredAssignees
		clauses, serverFilteredOnly = appendBdQueryClause(clauses, serverFilteredOnly, "label", serverQuery.Label)
		clauses, serverFilteredOnly = appendBdQueryClause(clauses, serverFilteredOnly, "status", serverQuery.Status)
		clauses, serverFilteredOnly = appendBdQueryClause(clauses, serverFilteredOnly, "type", serverQuery.Type)
		clauses, serverFilteredOnly = appendBdQueryClause(clauses, serverFilteredOnly, "assignee", serverQuery.Assignee)
		clauses, serverFilteredOnly = appendBdQueryClause(clauses, serverFilteredOnly, "parent", serverQuery.ParentID)
	}

	args := prependReadOnly(useReadOnly, "query", "--json", strings.Join(clauses, " AND "))
	if query.IncludeClosed || query.Status == "closed" {
		args = append(args, "--all")
	}
	wispsLimit := 0
	if query.Limit > 0 && serverFilteredOnly && canApplyWispsServerLimit(query) {
		wispsLimit = query.Limit
	}
	args = append(args, "--limit", strconv.Itoa(wispsLimit))

	out, err := s.runBDTransientRead(args...)
	if err != nil {
		if isBdQueryUnsupported(err) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("bd query (wisps): %w", err)
	}
	issues, parseErr := parseIssuesTolerant(extractJSON(out))
	s.noteServerRows(len(issues))
	result := make([]Bead, len(issues))
	for i := range issues {
		result[i] = issues[i].toBead()
		result[i].Ephemeral = true
		result[i].NoHistory = false
	}
	s.noteInlineDependencyProjection(issues, result)
	filtered := applyListQuery(result, query)
	if parseErr != nil {
		if len(filtered) > 0 {
			return filtered, false, &PartialResultError{Op: "bd query", Err: parseErr}
		}
		return filtered, false, fmt.Errorf("bd query: %w", parseErr)
	}
	return filtered, false, nil
}

func appendBdQueryExcludeLabels(clauses []string, serverFilteredOnly bool, exclude []string) ([]string, bool) {
	for _, label := range exclude {
		label = strings.TrimSpace(label)
		if label == "" {
			continue
		}
		if !isBareBdQueryValue(label) {
			serverFilteredOnly = false
			continue
		}
		clauses = append(clauses, "NOT label="+label)
	}
	return clauses, serverFilteredOnly
}

func appendBdQueryAssignees(clauses []string, serverFilteredOnly bool, query ListQuery) ([]string, bool) {
	var raw []string
	if query.Assignee != "" {
		raw = []string{query.Assignee}
	} else if len(query.Assignees) > 0 {
		raw = query.Assignees
	}
	if len(raw) == 0 {
		return clauses, serverFilteredOnly
	}
	seen := make(map[string]struct{}, len(raw))
	values := make([]string, 0, len(raw))
	for _, v := range raw {
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		if !canFormatBdQueryValue(v) {
			return clauses, false
		}
		seen[v] = struct{}{}
		values = append(values, formatBdQueryValue(v))
	}
	if len(values) == 0 {
		return clauses, serverFilteredOnly
	}
	if len(values) == 1 {
		return append(clauses, "assignee="+values[0]), serverFilteredOnly
	}
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = "assignee=" + v
	}
	return append(clauses, "("+strings.Join(parts, " OR ")+")"), serverFilteredOnly
}

func canFormatBdQueryValue(value string) bool {
	if value == "" {
		return false
	}
	if isBareBdQueryValue(value) {
		return true
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' {
			return false
		}
	}
	return true
}

func formatBdQueryValue(value string) string {
	if isBareBdQueryValue(value) {
		return value
	}
	return `"` + value + `"`
}

func (s *NativeDoltStore) hookReadContext() context.Context {
	if s != nil && s.defaultReadCtx != nil {
		if ctx := s.defaultReadCtx(); ctx != nil {
			return ctx
		}
	}
	return context.Background()
}

// GetReadOnly retrieves a single bead by exact ID without hydrating
// dependencies, honoring the optional hook read context for cancellation.
// For wisp IDs (containing "-wisp-"), it queries only the ephemeral wisps
// plane first so live session reads never touch the durable issues table,
// falling back to a cross-plane lookup only on miss (e.g. a promoted bead).
func (s *NativeDoltStore) GetReadOnly(id string) (Bead, error) {
	var out Bead
	err := s.withReadRetry(s.hookReadContext(), "get", func(ctx context.Context, storage beadslib.Storage) error {
		find := func(ephemeral *bool) (Bead, bool, error) {
			issues, err := storage.SearchIssues(ctx, "", beadslib.IssueFilter{
				IDs:                 []string{id},
				Ephemeral:           ephemeral,
				IncludeDependencies: false,
			})
			if err != nil {
				return Bead{}, false, nativeStoreError(id, err)
			}
			for _, issue := range issues {
				if issue != nil && issue.ID == id {
					bead, err := beadFromNativeIssue(issue)
					if err != nil {
						return Bead{}, false, err
					}
					return bead, true, nil
				}
			}
			return Bead{}, false, nil
		}
		if strings.Contains(id, "-wisp-") {
			ephemeral := true
			if bead, ok, err := find(&ephemeral); err != nil {
				return err
			} else if ok {
				out = bead
				return nil
			}
		}
		if bead, ok, err := find(nil); err != nil {
			return err
		} else if ok {
			out = bead
			return nil
		}
		return fmt.Errorf("bead %q: %w", id, ErrNotFound)
	})
	return out, err
}

// ListReadOnly executes List honoring the optional hook read context for
// immediate cancellation on hook cut-off.
func (s *NativeDoltStore) ListReadOnly(query ListQuery) ([]Bead, error) {
	return s.listWithParentContext(s.hookReadContext(), context.Background(), query)
}

// ListEphemeral queries only the ephemeral (wisps) plane without scanning the
// durable issues table or probing cross-table durable copies. When a direct
// SQL handle is available and the query matches the per-prompt unread-mail
// shape, a single indexed query over wisps + wisp_labels selects matching IDs
// so empty inboxes skip hydration completely.
func (s *NativeDoltStore) ListEphemeral(query ListQuery) ([]Bead, error) {
	if !query.HasFilter() && !query.AllowScan {
		return nil, fmt.Errorf("listing ephemeral beads: %w", ErrQueryRequiresScan)
	}
	var out []Bead
	var decodeErr error
	err := s.withReadRetry(s.hookReadContext(), "list", func(ctx context.Context, storage beadslib.Storage) error {
		decodeErr = nil
		ephemeral := true
		filter := nativeIssueFilterFromListQuery(query)
		filter.Ephemeral = &ephemeral
		if query.ParentID == "" && len(query.ParentIDs) == 0 {
			filter.IncludeDependencies = false
		}

		if ids, handled, err := tryNativeEphemeralRouteIDs(ctx, storage, query); err != nil {
			return err
		} else if handled {
			if len(ids) == 0 {
				out = nil
				return nil
			}
			issues, err := storage.SearchIssues(ctx, "", beadslib.IssueFilter{
				IDs:                 ids,
				Ephemeral:           &ephemeral,
				IncludeDependencies: filter.IncludeDependencies,
			})
			if err != nil {
				return err
			}
			s.noteRows(len(issues))
			rows, derr, err := decodeNativeHookIssues(issues, query)
			if err != nil {
				return err
			}
			decodeErr = derr
			if query.Sort == SortDefault {
				sortBeadsNativeDefaultOrder(rows)
			}
			out = ApplyListQuery(rows, query)
			return nil
		}

		if assignees := nativeAssigneePushdown(query); len(assignees) > 0 {
			issues, err := listNativeEphemeralAssignees(ctx, storage, filter, assignees, s.noteRows)
			if err != nil {
				return err
			}
			rows, derr, err := decodeNativeHookIssues(issues, query)
			if err != nil {
				return err
			}
			decodeErr = derr
			if query.Sort == SortDefault {
				sortBeadsNativeDefaultOrder(rows)
			}
			out = ApplyListQuery(rows, query)
			return nil
		}

		issues, err := storage.SearchIssues(ctx, "", filter)
		if err != nil {
			return err
		}
		s.noteRows(len(issues))
		rows, derr, err := decodeNativeHookIssues(issues, query)
		if err != nil {
			return err
		}
		decodeErr = derr
		out = ApplyListQuery(rows, query)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if decodeErr != nil {
		return out, &PartialResultError{Op: "native ephemeral list", Err: decodeErr}
	}
	return out, nil
}

func decodeNativeHookIssues(issues []*beadslib.Issue, query ListQuery) ([]Bead, error, error) {
	var decodeErr error
	rows := make([]Bead, 0, len(issues))
	for _, issue := range issues {
		if issue == nil {
			continue
		}
		bead, err := beadFromNativeIssue(issue)
		if err != nil {
			if isNativeIssueMetadataParseError(err) {
				if query.Sort == SortCreatedDescIDAsc {
					decodeErr = errors.Join(decodeErr, &RowDecodeError{ID: issue.ID, Err: err})
				}
				continue
			}
			return nil, nil, err
		}
		rows = append(rows, bead)
	}
	return rows, decodeErr, nil
}

func listNativeEphemeralAssignees(
	ctx context.Context,
	storage beadslib.Storage,
	filter beadslib.IssueFilter,
	assignees []string,
	noteRows func(int),
) ([]*beadslib.Issue, error) {
	byID := make(map[string]*beadslib.Issue)
	order := make([]string, 0)
	for _, assignee := range assignees {
		legFilter := filter
		a := assignee
		legFilter.Assignee = &a
		issues, err := storage.SearchIssues(ctx, "", legFilter)
		if err != nil {
			return nil, err
		}
		if noteRows != nil {
			noteRows(len(issues))
		}
		for _, issue := range issues {
			if issue == nil {
				continue
			}
			if _, seen := byID[issue.ID]; !seen {
				order = append(order, issue.ID)
			}
			byID[issue.ID] = issue
		}
	}
	merged := make([]*beadslib.Issue, 0, len(byID))
	for _, id := range order {
		if issue, ok := byID[id]; ok {
			merged = append(merged, issue)
		}
	}
	return merged, nil
}

func tryNativeEphemeralRouteIDs(ctx context.Context, storage beadslib.Storage, query ListQuery) ([]string, bool, error) {
	if query.Status == "" || (query.Status == "open" && !query.ExactStatus) ||
		query.Type == "" || query.EmptyType ||
		query.Label != "" || query.ParentID != "" || len(query.ParentIDs) > 0 ||
		len(query.IDs) > 0 || len(query.Metadata) > 0 ||
		!query.CreatedBefore.IsZero() || !query.UpdatedBefore.IsZero() ||
		query.SeekAfter != nil || query.IncludeClosed {
		return nil, false, nil
	}
	var routes []string
	if query.Assignee != "" {
		routes = []string{query.Assignee}
	} else if push := nativeAssigneePushdown(query); len(push) > 0 {
		routes = push
	}
	if len(routes) == 0 {
		return nil, false, nil
	}
	accessor, ok := storage.(interface{ DB() *sql.DB })
	if !ok || accessor.DB() == nil {
		return nil, false, nil
	}
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString("SELECT w.id FROM wisps w WHERE w.status = ? AND w.issue_type = ? AND w.assignee IN (")
	args = append(args, query.Status, query.Type)
	for i, r := range routes {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('?')
		args = append(args, r)
	}
	sb.WriteByte(')')
	for _, excluded := range query.ExcludeLabels {
		excluded = strings.TrimSpace(excluded)
		if excluded == "" {
			continue
		}
		sb.WriteString(" AND NOT EXISTS (SELECT 1 FROM wisp_labels wl WHERE wl.issue_id = w.id AND wl.label = ?)")
		args = append(args, excluded)
	}
	rows, err := accessor.DB().QueryContext(ctx, sb.String(), args...)
	if err != nil {
		var dbErr *mysql.MySQLError
		if errors.As(err, &dbErr) && dbErr.Number == 1146 {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer rows.Close() //nolint:errcheck
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, false, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return ids, true, nil
}

var (
	_ ReadOnlyGetter  = (*BdStore)(nil)
	_ ReadOnlyLister  = (*BdStore)(nil)
	_ EphemeralLister = (*BdStore)(nil)
	_ ReadOnlyGetter  = (*NativeDoltStore)(nil)
	_ ReadOnlyLister  = (*NativeDoltStore)(nil)
	_ EphemeralLister = (*NativeDoltStore)(nil)
)
