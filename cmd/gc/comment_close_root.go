package main

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/sourceworkflow"
)

// maxMoleculeDepth bounds the walk from a step up to its root.
const maxMoleculeDepth = 50

// completableRoot is a molecule root that is closed when its last step is.
type completableRoot struct {
	commentTicket
	// named is set for a root found only through the gc.root_bead_id of a step.
	// gc's own autoclose closes it, once every step that names it is closed.
	// Any other root is found by its parent links, and bd closes it with them.
	named bool
}

// refuseCompletedRoots asks about the roots that closing these tickets closes
// too, as guardClose does about the tickets, and reports whether the close is
// refused. A root the caller does not hold is never asked about.
func (l *commentLedger) refuseCompletedRoots(rules *bdCloseRules, caller *commentCaller, stderr io.Writer) bool {
	refused, asked, closing := false, map[string]bool{}, rules.tickets
	for _, id := range slices.Sorted(maps.Keys(closing)) {
		roots, err := l.completableRoots(closing[id], rules.closing.byClose)
		if err != nil {
			printUnverifiedClose(id, err, closeAgainOrForce, stderr)
			refused = true
			continue
		}
		for _, root := range roots {
			if _, itself := closing[root.ID]; itself || asked[root.ID] {
				continue
			}
			asked[root.ID] = true
			read := func() ([]bdComment, error) {
				comments, err := l.comments(root.ID)
				seen := root.shownTo(caller.id)
				if err != nil || !slices.ContainsFunc(comments, func(c bdComment) bool { return !seen[c.ID] }) {
					return comments, err
				}
				landing, err := rules.landing()
				if err != nil {
					return nil, err
				}
				if complete, err := l.completes(landing, root); err != nil || !complete {
					return nil, err // it stays open
				}
				return comments, nil
			}
			// Not asked whether bd refuses the root: gc's own autoclose closes by
			// force the root of a molecule that gc made.
			if caller.refuseUnseen(root.commentTicket, read, nil, closeAgainOrForce, stderr) {
				fmt.Fprintf(stderr, "%s is the root of the molecule of %s and closes with its last step\n", root.ID, id) //nolint:errcheck // best-effort stderr
				refused = true
			}
		}
	}
	return refused
}

// completableRoots returns the roots that closing a step can complete. bd close
// closes the step's topmost ancestor (issueops.CompletedMolecule). After a close
// by any verb, gc molecule autoclose closes the molecule the step names as its
// root, or, for a step that names none, its parent. The workflow roots that the
// same autoclose closes for their source ticket are not among them.
func (l *commentLedger) completableRoots(step beads.Bead, byClose bool) ([]completableRoot, error) {
	var roots []completableRoot
	if byClose {
		top, found, err := l.topmostAncestor(step)
		if err != nil {
			return nil, err
		}
		if found && bdClosesWhenComplete(top.Bead) {
			roots = append(roots, completableRoot{commentTicket: top})
		}
	}
	name := strings.TrimSpace(step.Metadata[beadmeta.RootBeadIDMetadataKey])
	if name == "" && step.Type == "step" {
		name = step.ParentID
	}
	if name == "" || name == step.ID || (len(roots) > 0 && roots[0].ID == name) {
		return roots, nil
	}
	root, err := l.ticket(name)
	if absentFromLedger(err) {
		return roots, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s, the root of its molecule: %w", name, err)
	}
	if root.Type == "molecule" {
		roots = append(roots, completableRoot{commentTicket: root, named: true})
	}
	return roots, nil
}

// bdClosesWhenComplete is bd's own rule for the topmost ancestor of a step: it
// has to be a molecule's root (issueops.IsMoleculeRoot), and one that closes by
// itself (issueops.AutoClosesWhenComplete).
func bdClosesWhenComplete(top beads.Bead) bool {
	epic, template := top.Type == "epic", slices.Contains(top.Labels, "template")
	return top.Type == "molecule" || (epic && template) || (top.Ephemeral && (epic || template))
}

// topmostAncestor follows a ticket's parents to the last one the ledger has. It
// finds none for a ticket without a parent, and none in a circle of parents.
func (l *commentLedger) topmostAncestor(ticket beads.Bead) (top commentTicket, found bool, err error) {
	seen := map[string]bool{ticket.ID: true}
	for at := ticket; at.ParentID != ""; at = top.Bead {
		if seen[at.ParentID] || len(seen) > maxMoleculeDepth {
			return commentTicket{}, false, nil
		}
		seen[at.ParentID] = true
		parent, err := l.ticket(at.ParentID)
		if absentFromLedger(err) {
			break
		}
		if err != nil {
			return commentTicket{}, false, fmt.Errorf("reading %s, a parent of %s: %w", at.ParentID, ticket.ID, err)
		}
		top, found = parent, true
	}
	return top, found, nil
}

// completes reports whether every step below a root is closed once the tickets
// in closing are. Steps below a closed step count too.
func (l *commentLedger) completes(closing map[string]beads.Bead, root completableRoot) (bool, error) {
	pending := []beads.ListQuery{{ParentID: root.ID}}
	if root.named {
		pending = append(pending, beads.ListQuery{Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: root.ID}})
	}
	seen := map[string]bool{root.ID: true}
	for len(pending) > 0 {
		query := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		query.IncludeClosed, query.TierMode = true, beads.TierBoth
		steps, err := l.store.List(query)
		if err != nil {
			return false, fmt.Errorf("reading the steps of %s: %w", root.ID, err)
		}
		for _, step := range steps {
			if seen[step.ID] || (root.named && sourceworkflow.IsGeneratedSpecSidecar(step)) {
				continue
			}
			seen[step.ID] = true
			if _, now := closing[step.ID]; !now && step.Status != "closed" {
				return false, nil
			}
			pending = append(pending, beads.ListQuery{ParentID: step.ID})
		}
	}
	return true, nil
}
