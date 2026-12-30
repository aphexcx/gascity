package beadstest

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// BDStandIn answers bd's list and query commands, and the one bd sql statement
// that BdStore asks about IDs in both planes, from rows held in memory. It is for
// tests that measure what a BdStore read costs or selects. It applies the filters
// it is given the way bd does, and it refuses a flag, a query field or a statement
// it does not know, so a misspelled one cannot pass as an empty store. Safe for
// concurrent use.
//
// An ID that occurs twice sits in both of bd's planes, as it does after a
// replicated merge: the first row is the issues copy, the last one the wisp copy,
// which bd holds for the canonical one. Like bd, the stand-in filters each copy by
// itself, cuts the answer at the limit, and only then drops an issues copy whose
// wisp copy is in the answer too.
type BDStandIn struct {
	rows []beads.Bead

	mu    sync.Mutex
	calls []BDStandInCall
}

// BDStandInCall is one bd command and the IDs of the rows it sent back.
type BDStandInCall struct {
	Args []string
	Sent []string
}

// NewBDStandIn returns a stand-in that serves rows.
func NewBDStandIn(rows []beads.Bead) *BDStandIn { return &BDStandIn{rows: slices.Clone(rows)} }

// Calls returns the commands answered so far.
func (s *BDStandIn) Calls() []BDStandInCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// RowsSent returns how many rows all commands together sent back.
func (s *BDStandIn) RowsSent() int {
	sent := 0
	for _, call := range s.Calls() {
		sent += len(call.Sent)
	}
	return sent
}

// Run is a beads.CommandRunner.
func (s *BDStandIn) Run(_, _ string, args ...string) ([]byte, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bd stand-in: no command")
	}
	first, last := make(map[string]int, len(s.rows)), make(map[string]int, len(s.rows))
	for i, row := range s.rows {
		if _, ok := first[row.ID]; !ok {
			first[row.ID] = i
		}
		last[row.ID] = i
	}
	var (
		filter bdFilter
		err    error
	)
	switch args[0] {
	case "sql":
		return s.answerSQL(args, func(id string) bool { return first[id] != last[id] })
	case "list":
		filter, err = parseBDListArgs(args[1:])
	case "query":
		filter, err = parseBDQueryArgs(args[1:])
	default:
		err = fmt.Errorf("unknown command %q for \"bd\"", args[0])
	}
	if err != nil {
		return nil, fmt.Errorf("exit status 1: Error: %w", err)
	}
	type copyOfRow struct {
		beads.Bead
		wisp bool
	}
	rows := make([]copyOfRow, 0, len(s.rows))
	for i, row := range s.rows {
		wisp := row.Ephemeral || row.NoHistory
		if first[row.ID] != last[row.ID] {
			wisp = i == last[row.ID]
		}
		if filter.admits(row) {
			rows = append(rows, copyOfRow{Bead: row, wisp: wisp})
		}
	}
	// bd's direct mode turns a query for ephemeral rows to the issues plane when
	// the wisp plane has none. Its proxied-server mode answers with no row. The
	// stand-in takes the first, which can bring up one copy more.
	if filter.ephemeral && slices.ContainsFunc(rows, func(row copyOfRow) bool { return row.wisp }) {
		rows = slices.DeleteFunc(rows, func(row copyOfRow) bool { return !row.wisp })
	}
	// bd's default order is priority first, so a limited read is not simply
	// the newest rows.
	sort.SliceStable(rows, func(i, j int) bool {
		left, right := bdPriority(rows[i].Bead), bdPriority(rows[j].Bead)
		if left != right {
			return left < right
		}
		if !rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		}
		return rows[i].ID < rows[j].ID
	})
	if filter.limit > 0 && len(rows) > filter.limit {
		rows = rows[:filter.limit]
	}
	wisps := make(map[string]bool, len(rows))
	for _, row := range rows {
		wisps[row.ID] = wisps[row.ID] || row.wisp
	}
	rows = slices.DeleteFunc(rows, func(row copyOfRow) bool { return !row.wisp && wisps[row.ID] })
	var sent []string
	out := make([]bdRow, 0, len(rows))
	for _, row := range rows {
		sent = append(sent, row.ID)
		labels := slices.Sorted(slices.Values(row.Labels))
		out = append(out, bdRow{
			ID: row.ID, Title: row.Title, Status: row.Status, IssueType: row.Type, Priority: bdPriority(row.Bead),
			Assignee:  row.Assignee,
			CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Labels: labels, Ephemeral: row.Ephemeral, NoHistory: row.NoHistory,
		})
	}
	s.note(args, sent)
	return json.Marshal(out)
}

func (s *BDStandIn) note(args, sent []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, BDStandInCall{Args: slices.Clone(args), Sent: sent})
}

const bothPlanesSQL = "SELECT w.id FROM wisps w JOIN issues i ON i.id = w.id"

func (s *BDStandIn) answerSQL(args []string, inBothPlanes func(id string) bool) ([]byte, error) {
	if len(args) != 3 || args[1] != bothPlanesSQL || args[2] != "--json" {
		return nil, fmt.Errorf("exit status 1: Error: query error: unknown statement %q", args[1:])
	}
	type idRow struct {
		ID string `json:"id"`
	}
	var sent []string
	out := []idRow{}
	for _, row := range s.rows {
		if inBothPlanes(row.ID) && !slices.Contains(sent, row.ID) {
			sent = append(sent, row.ID)
			out = append(out, idRow{ID: row.ID})
		}
	}
	s.note(args, sent)
	return json.Marshal(out)
}

type bdRow struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	IssueType string    `json:"issue_type"`
	Assignee  string    `json:"assignee,omitempty"`
	Priority  int       `json:"priority"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Labels    []string  `json:"labels"`
	Ephemeral bool      `json:"ephemeral,omitempty"`
	NoHistory bool      `json:"no_history,omitempty"`
}

func bdPriority(b beads.Bead) int {
	if b.Priority == nil {
		return 2
	}
	return *b.Priority
}

type bdFilter struct {
	status, issueType, assignee  string
	labels, excludeLabels        []string
	excludeTypes                 []string
	createdBefore, updatedBefore time.Time
	all, ephemeral               bool
	limit                        int
}

func (f bdFilter) admits(b beads.Bead) bool {
	switch {
	case f.status != "" && b.Status != f.status,
		f.status == "" && !f.all && b.Status == "closed",
		f.issueType != "" && b.Type != f.issueType,
		slices.Contains(f.excludeTypes, b.Type),
		f.assignee != "" && b.Assignee != f.assignee,
		f.ephemeral && !b.Ephemeral,
		// bd compares strictly before the bound.
		!f.createdBefore.IsZero() && !b.CreatedAt.Before(f.createdBefore),
		!f.updatedBefore.IsZero() && !b.UpdatedAt.Before(f.updatedBefore):
		return false
	}
	for _, label := range f.labels {
		if !slices.Contains(b.Labels, label) {
			return false
		}
	}
	return !slices.ContainsFunc(f.excludeLabels, func(label string) bool { return slices.Contains(b.Labels, label) })
}

func parseBDListArgs(args []string) (bdFilter, error) {
	var filter bdFilter
	for i := 0; i < len(args); i++ {
		flag, value, inline := strings.Cut(args[i], "=")
		switch flag {
		case "--json", "--include-infra", "--include-gates", "--include-templates":
			continue
		case "--all":
			filter.all = true
			continue
		}
		if !inline {
			if i++; i == len(args) {
				return filter, fmt.Errorf("flag needs an argument: %s", flag)
			}
			value = args[i]
		}
		if err := filter.set(strings.TrimPrefix(flag, "--"), value); err != nil {
			return filter, err
		}
	}
	return filter, nil
}

func (f *bdFilter) set(flag, value string) (err error) {
	switch flag {
	case "status":
		f.status = value
	case "type":
		f.issueType = value
	case "assignee":
		f.assignee = value
	case "label":
		err = appendBDLabels(&f.labels, value)
	case "exclude-label":
		err = appendBDLabels(&f.excludeLabels, value)
	case "exclude-type":
		f.excludeTypes = append(f.excludeTypes, strings.Split(value, ",")...)
	case "limit":
		f.limit, err = strconv.Atoi(value)
	case "created-before":
		f.createdBefore, err = parseBDTime(value)
	case "updated-before":
		f.updatedBefore, err = parseBDTime(value)
	default:
		return fmt.Errorf("unknown flag: --%s", flag)
	}
	return err
}

// appendBDLabels reads a label flag as one CSV record and trims each label, as bd
// does.
func appendBDLabels(labels *[]string, value string) error {
	if value == "" {
		return nil
	}
	record, err := csv.NewReader(strings.NewReader(value)).Read()
	if err != nil {
		return fmt.Errorf("invalid argument %q: %w", value, err)
	}
	for _, label := range record {
		if label = strings.TrimSpace(label); label != "" {
			*labels = append(*labels, label)
		}
	}
	return nil
}

func parseBDQueryArgs(args []string) (bdFilter, error) {
	var filter bdFilter
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--json":
		case arg == "--all":
			filter.all = true
		case arg == "--limit" && i+1 < len(args):
			i++
			if err := filter.set("limit", args[i]); err != nil {
				return filter, err
			}
		case strings.HasPrefix(arg, "--"):
			return filter, fmt.Errorf("unknown flag: %s", arg)
		default:
			for _, clause := range strings.Split(arg, " AND ") {
				if err := filter.setClause(clause); err != nil {
					return filter, fmt.Errorf("invalid query expression: %w", err)
				}
			}
		}
	}
	return filter, nil
}

func (f *bdFilter) setClause(clause string) error {
	if typ, ok := strings.CutPrefix(clause, "NOT type="); ok {
		return f.set("exclude-type", typ)
	}
	at := strings.IndexAny(clause, "=<>")
	if at < 0 {
		return fmt.Errorf("expected an operator in %q", clause)
	}
	field, op, value := clause[:at], clause[at:at+1], clause[at+1:]
	switch {
	case field == "ephemeral" && op == "=" && value == "true":
		f.ephemeral = true
		return nil
	case field == "label" && op == "=":
		f.labels = append(f.labels, value)
		return nil
	case (field == "status" || field == "type" || field == "assignee") && op == "=":
		return f.set(field, value)
	case (field == "created" || field == "updated") && op == "<" && !strings.HasPrefix(value, "="):
		return f.set(field+"-before", value)
	}
	return fmt.Errorf("unknown field: %s", clause)
}

// parseBDTime reads a bound as bd does: bd drops the fraction of a second
// before it compares.
func parseBDTime(value string) (time.Time, error) {
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("cannot parse time expression: %q", value)
	}
	return at.Truncate(time.Second), nil
}
