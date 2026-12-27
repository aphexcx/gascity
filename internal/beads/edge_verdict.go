package beads

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	beadslib "github.com/steveyegge/beads"
)

// EdgeVerdict is bd's word on one blocking edge of a bead.
type EdgeVerdict struct {
	// Blocks reports that the edge keeps the bead back.
	Blocks bool
	// OpenChild is the child for which a waits-for gate is shut, empty for an edge
	// that its target's own status keeps back.
	OpenChild string
}

// ReadEdgeVerdicts judges the blocking edges of the bead with this id one by one, by
// their targets. Where ReadBlockedVerdict gives bd's one flag for all that keeps a bead
// back, its parents included, this names the bead's own edges that do.
//
// The rule is bd's (waitsForGateBlockedSQL and shouldBeBlockedIDsUnionCoreSQL in the
// linked library's internal/storage/issueops): a blocks or conditional-blocks target
// keeps a bead back until it is closed or pinned, and a waits-for gate is shut while its
// target has a child that is neither, whatever the target's own status is.
//
// A target without a verdict is one the store has no row for, such as a bead of another
// store. The answer is nil for a store that judges edges by the status of their targets
// alone: file, memory, SQLite and DoltLite stores, and one behind a wrapper that declares
// no inner store. It only reads.
func ReadEdgeVerdicts(store Store, id string) (map[string]EdgeVerdict, error) {
	reader, ok := storeOfBlockedVerdict(store).(edgeRowReader)
	if !ok {
		return nil, nil
	}
	rows, err := reader.edgeRowsByID([]string{id})
	if err != nil {
		return nil, fmt.Errorf("reading the edges of %s: %w", id, err)
	}
	var edges []edgeRowDep
	var targets []string
	for _, row := range rows {
		for _, dep := range row.Dependencies {
			if row.ID == id && IsReadyBlockingDependencyType(dep.Type) {
				edges, targets = append(edges, dep), append(targets, dep.DependsOnID)
			}
		}
	}
	if len(edges) == 0 {
		return nil, nil
	}
	if rows, err = reader.edgeRowsByID(targets); err != nil {
		return nil, fmt.Errorf("reading what %s waits on: %w", id, err)
	}
	resident := make(map[string]edgeRow, len(rows))
	for _, row := range rows {
		resident[row.ID] = row
	}
	verdicts := make(map[string]EdgeVerdict, len(edges))
	for _, dep := range edges {
		target, found := resident[dep.DependsOnID]
		var verdict EdgeVerdict
		switch {
		case dep.Type == edgeWaitsFor:
			children, err := reader.edgeRowsOfChildren(dep.DependsOnID)
			if err != nil {
				return nil, fmt.Errorf("reading the children of %s: %w", dep.DependsOnID, err)
			}
			verdict = dep.gate(target, children)
		case found:
			verdict.Blocks = target.active()
		default:
			continue
		}
		if !verdicts[dep.DependsOnID].Blocks {
			verdicts[dep.DependsOnID] = verdict
		}
	}
	return verdicts, nil
}

const edgeWaitsFor = "waits-for"

// edgeRow is a bead with what a Bead does not carry: bd's own status, which tells a
// pinned bead from an open one, and the metadata of its edges.
type edgeRow struct {
	ID           string       `json:"id"`
	Status       string       `json:"status"`
	Dependencies []edgeRowDep `json:"dependencies"`
}

type edgeRowDep struct {
	DependsOnID string `json:"depends_on_id"`
	Type        string `json:"type"`
	Metadata    string `json:"metadata"`
}

// edgeRowReader is a store that bd keeps, whose readiness follows bd's rule.
type edgeRowReader interface {
	edgeRowsByID(ids []string) ([]edgeRow, error)
	edgeRowsOfChildren(parent string) ([]edgeRow, error)
}

var (
	_ edgeRowReader = (*NativeDoltStore)(nil)
	_ edgeRowReader = (*BdStore)(nil)
)

// active reports whether a bead in this status can keep another back.
func (r edgeRow) active() bool {
	return r.ID != "" && r.Status != string(beadslib.StatusClosed) && r.Status != bdStatusPinned
}

// gate judges a waits-for edge. Its metadata can open it with the first child that has
// closed, and can make it wait for the target itself too.
func (d edgeRowDep) gate(target edgeRow, children []edgeRow) EdgeVerdict {
	var meta struct {
		Gate       string `json:"gate"`
		AlsoBlocks bool   `json:"also_blocks"`
	}
	// bd reads metadata it cannot parse as the gate of all children.
	_ = json.Unmarshal([]byte(d.Metadata), &meta)
	var open string
	var anyClosed bool
	for _, child := range children {
		if !child.isChildOf(d.DependsOnID) {
			continue
		}
		anyClosed = anyClosed || child.Status == string(beadslib.StatusClosed)
		if child.active() && (open == "" || child.ID < open) {
			open = child.ID
		}
	}
	if open != "" && (meta.Gate != "any-children" || !anyClosed) {
		return EdgeVerdict{Blocks: true, OpenChild: open}
	}
	return EdgeVerdict{Blocks: meta.AlsoBlocks && target.active()}
}

// isChildOf reports whether the bead has the edge that bd's gate counts. bd's own
// parent filter also takes a bead without one for a child, by its dotted id.
func (r edgeRow) isChildOf(parent string) bool {
	for _, dep := range r.Dependencies {
		if dep.Type == string(beadslib.DepParentChild) && dep.DependsOnID == parent {
			return true
		}
	}
	return false
}

func (s *NativeDoltStore) edgeRowsByID(ids []string) ([]edgeRow, error) {
	return s.edgeRows(beadslib.IssueFilter{IDs: ids, IncludeDependencies: true})
}

func (s *NativeDoltStore) edgeRowsOfChildren(parent string) ([]edgeRow, error) {
	return s.edgeRows(beadslib.IssueFilter{ParentID: &parent, IncludeDependencies: true})
}

func (s *NativeDoltStore) edgeRows(filter beadslib.IssueFilter) ([]edgeRow, error) {
	var rows []edgeRow
	err := s.withReadRetry(context.Background(), "edge-verdict", func(ctx context.Context, storage beadslib.Storage) error {
		issues, err := storage.SearchIssues(ctx, "", filter)
		if err != nil {
			return err
		}
		rows = make([]edgeRow, 0, len(issues))
		for _, issue := range issues {
			row := edgeRow{ID: issue.ID, Status: string(issue.Status)}
			for _, dep := range issue.Dependencies {
				row.Dependencies = append(row.Dependencies, edgeRowDep{DependsOnID: dep.DependsOnID, Type: string(dep.Type), Metadata: dep.Metadata})
			}
			rows = append(rows, row)
		}
		return nil
	})
	return rows, err
}

func (s *BdStore) edgeRowsByID(ids []string) ([]edgeRow, error) {
	return s.edgeRows("--id", strings.Join(uniqueBdQueryIDs(ids), ","))
}

func (s *BdStore) edgeRowsOfChildren(parent string) ([]edgeRow, error) {
	return s.edgeRows("--parent", parent)
}

func (s *BdStore) edgeRows(filter, value string) ([]edgeRow, error) {
	out, err := s.runBDTransientRead(s.readOnlyArgs("list", "--json", "--all",
		"--include-infra", "--include-gates", "--include-templates", "--limit", "0", filter, value)...)
	if err != nil {
		return nil, fmt.Errorf("bd list %s: %w", filter, err)
	}
	var rows []edgeRow
	if err := json.Unmarshal(extractJSON(out), &rows); err != nil {
		return nil, fmt.Errorf("bd list %s: parsing JSON: %w", filter, err)
	}
	return rows, nil
}
