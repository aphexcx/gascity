package beadmail

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// sweepBD is a bd that holds read mail, by id: open or closed.
type sweepBD struct {
	order    []string
	status   map[string]string
	stubborn string // cannot be updated
	programs int
	writes   []string
}

func newSweepBD(n int) *sweepBD {
	bd := &sweepBD{status: map[string]string{}}
	for i := range n {
		id := fmt.Sprintf("gc-%d", i)
		bd.order = append(bd.order, id)
		bd.status[id] = "open"
	}
	return bd
}

func (f *sweepBD) run(_, _ string, args ...string) ([]byte, error) {
	f.programs++
	named := func(id string) bool {
		return slices.Contains(args, id) || slices.ContainsFunc(args, func(a string) bool {
			return slices.Contains(strings.Split(a, ","), id)
		})
	}
	var rows []string
	for _, id := range f.order {
		switch args[0] {
		case "update", "close":
			if !named(id) {
				continue
			}
			if id == f.stubborn {
				return nil, errors.New("exit status 1: validation failed for " + id)
			}
			if args[0] == "close" {
				f.status[id] = "closed"
			}
		case "show":
			if !named(id) {
				continue
			}
		case "list":
			if slices.Contains(args, "--id") && !named(id) || !slices.Contains(args, "--all") && f.status[id] == "closed" {
				continue
			}
		default:
			continue
		}
		rows = append(rows, fmt.Sprintf(`{"id":%q,"title":"mail","status":%q,"issue_type":"message","labels":["read"],"created_at":"2026-01-02T03:04:05Z","ephemeral":true}`, id, f.status[id]))
	}
	if args[0] == "update" || args[0] == "close" {
		f.writes = append(f.writes, strings.Join(args, " "))
	}
	return []byte("[" + strings.Join(rows, ",") + "]"), nil
}

func (f *sweepBD) closed() int {
	n := 0
	for _, s := range f.status {
		if s == "closed" {
			n++
		}
	}
	return n
}

const sweepReason = "reason padded to twenty characters"

func TestSweepClosesReadMailInFewPrograms(t *testing.T) {
	for _, cached := range []bool{true, false} {
		t.Run(fmt.Sprintf("cached %v", cached), func(t *testing.T) {
			bd := newSweepBD(50)
			var store beads.Store = beads.NewBdStore(t.TempDir(), bd.run)
			if cached {
				cache := beads.NewCachingStoreForTest(store, nil)
				if err := cache.Prime(context.Background()); err != nil {
					t.Fatal(err)
				}
				store = cache
			}
			bd.programs = 0
			closed, closeErrs, err := SweepReadMessagesBefore(beads.MailStore{Store: store}, time.Now(), 500, sweepReason)
			if closed != 50 || len(closeErrs) != 0 || err != nil || bd.closed() != 50 {
				t.Fatalf("closed %d (bd: %d), %v, %v, want 50 and no error", closed, bd.closed(), closeErrs, err)
			}
			if bd.programs > 5 {
				t.Errorf("%d programs, want at most 5", bd.programs)
			}
			for _, w := range bd.writes {
				if !strings.Contains(w, sweepReason) {
					t.Errorf("a write without the close reason: %.80s", w)
				}
			}
		})
	}
}

// A sweep whose time is up leaves the rest for the next one.
func TestSweepStopsWhenItsTimeIsUp(t *testing.T) {
	bd := newSweepBD(120)
	store := beads.MailStore{Store: beads.NewBdStore(t.TempDir(), bd.run)}
	batches := 0
	closed, closeErrs, err := sweepReadMessages(store, time.Now(), 500, sweepReason, func() bool { batches++; return batches > 1 })
	if closed != readSweepBatch || len(closeErrs) != 0 || err != nil || bd.closed() != readSweepBatch {
		t.Fatalf("closed %d (bd: %d), %v, %v, want one batch of %d", closed, bd.closed(), closeErrs, err, readSweepBatch)
	}
	closed, _, err = SweepReadMessagesBefore(store, time.Now(), 500, sweepReason)
	if closed != 70 || err != nil {
		t.Errorf("the next sweep closed %d, %v, want the other 70", closed, err)
	}
}

// One mail bd refuses reports its own error, and the others are closed.
func TestSweepReportsTheOneMailThatFails(t *testing.T) {
	bd := newSweepBD(50)
	bd.stubborn = "gc-7"
	closed, closeErrs, err := SweepReadMessagesBefore(beads.MailStore{Store: beads.NewBdStore(t.TempDir(), bd.run)}, time.Now(), 500, sweepReason)
	if closed != 49 || err != nil || len(closeErrs) != 1 || !strings.Contains(closeErrs[0].Error(), "mail gc-7: set close_reason") {
		t.Errorf("closed %d, %v, %v, want 49 and the error of gc-7", closed, closeErrs, err)
	}
}
