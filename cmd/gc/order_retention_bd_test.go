package main

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
)

// bdListStore lists through bd and does everything else, deletes included, in
// memory.
type bdListStore struct {
	beads.Store
	bd beads.Store
}

func (s bdListStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if q.Status == "closed" {
		return s.bd.List(q)
	}
	return s.Store.List(q)
}

func (s bdListStore) BoundsListPages(q beads.ListQuery) bool {
	return beads.ReaderBoundsListPages(s.bd, q)
}

// The sweep of a store behind bd deletes a fixed list of runs. The list is
// spelled out here, and not taken from another read, so a fault that both reads
// share cannot hide.
func TestRetentionSweepThroughBdDeletesOnlyDueRunsBeyondTheFloor(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	policy := orderTrackingRetentionPolicy{
		retainLast:       minClosedOrderTrackingRetained,
		deleteAfterClose: defaultOrderTrackingDeleteAfterClose,
	}
	cutoff := now.Add(-policy.deleteAfterClose)

	var rows []beads.Bead
	add := func(id, title string, created, updated time.Time, labels ...string) {
		rows = append(rows, beads.Bead{
			ID: id, Title: title, Status: "closed", Type: "task", CreatedAt: created, UpdatedAt: updated,
			Labels: labels, Ephemeral: len(rows)%2 == 0,
		})
	}
	var want []string

	// Busy: 40 young runs, so every due run goes.
	for i := range 40 {
		at := now.Add(-time.Duration(i) * time.Hour)
		add(fmt.Sprintf("busy-young-%02d", i), "order:busy", at, at, labelOrderTracking, "order-run:busy")
	}
	for i := range 3 {
		at := cutoff.Add(-time.Duration(i+1) * time.Second)
		add(fmt.Sprintf("busy-due-%d", i), "order:busy", at, at, labelOrderTracking, "order-run:busy")
		want = append(want, fmt.Sprintf("busy-due-%d", i))
	}
	// Daily: 7 young runs, so the floor keeps the 3 newest of 5 due runs.
	for i := range 12 {
		at := now.Add(-time.Duration(i)*24*time.Hour - time.Hour)
		add(fmt.Sprintf("daily-%02d", i), "order:daily", at, at, labelOrderTracking, "order-run:daily")
	}
	want = append(want, "daily-10", "daily-11")
	// Long: created long ago and closed today. None is due.
	for i := range 15 {
		add(fmt.Sprintf("long-%02d", i), "order:long", now.Add(-30*24*time.Hour), now.Add(-time.Duration(i)*time.Minute), labelOrderTracking, "order-run:long")
	}
	// Mixed: ten roots hide the job's runs from the first floor read, and the
	// next one returns more young runs than the floor needs. Only due runs go.
	for i := range 10 {
		add(fmt.Sprintf("mixed-root-%d", i), "wisp:mixed", now, now, "order-run:mixed")
	}
	for i := range 20 {
		at := now.Add(-time.Duration(i+1) * time.Hour)
		add(fmt.Sprintf("mixed-young-%02d", i), "order:mixed", at, at, labelOrderTracking, "order-run:mixed")
	}
	for i := range 2 {
		at := cutoff.Add(-time.Duration(i+1) * time.Minute)
		add(fmt.Sprintf("mixed-due-%d", i), "order:mixed", at, at, labelOrderTracking, "order-run:mixed")
		want = append(want, fmt.Sprintf("mixed-due-%d", i))
	}
	// Shared: roots and another job's runs carry this job's label. They do not
	// count for it: 2 young runs, and the floor keeps 8 of 9 due runs.
	for i := range 30 {
		add(fmt.Sprintf("shared-root-%02d", i), "wisp:shared", now, now, "order-run:shared")
		add(fmt.Sprintf("shared-other-%02d", i), "order:busy", now, now, labelOrderTracking, "order-run:busy", "order-run:shared")
	}
	for i := range 2 {
		at := now.Add(-time.Duration(i+1) * time.Hour)
		add(fmt.Sprintf("shared-young-%d", i), "order:shared", at, at, labelOrderTracking, "order-run:shared")
	}
	for i := range 9 {
		at := cutoff.Add(-time.Duration(i+1) * time.Hour)
		add(fmt.Sprintf("shared-due-%d", i), "order:shared", at, at, labelOrderTracking, "order-run:shared")
	}
	want = append(want, "shared-due-8")
	// Titled: 6 young runs named by their title alone, so the floor keeps 4 of
	// 5 due runs.
	for i := range 6 {
		at := cutoff.Add(time.Duration(i) * time.Second) // The oldest is exactly at the cutoff.
		add(fmt.Sprintf("titled-young-%d", i), "order:titled", at, at, labelOrderTracking)
	}
	for i := range 5 {
		at := cutoff.Add(-time.Duration(i+1) * time.Hour)
		add(fmt.Sprintf("titled-due-%d", i), "order:titled", at, at, labelOrderTracking, "order-run:titled")
	}
	want = append(want, "titled-due-4")

	bd := beadstest.NewBDStandIn(rows)
	spy := &retentionDueSpyStore{Store: bdListStore{Store: beads.NewMemStoreFrom(len(rows), rows, nil), bd: beads.NewBdStore(t.TempDir(), bd.Run)}}
	if selection, err := closedOrderTrackingCandidates(spy, now, policy, nil); err != nil || !slices.Equal(selection.ids, want) {
		t.Errorf("candidates = %v (error %v), want %v", selection.ids, err, want)
	}
	if _, err := sweepClosedOrderTrackingRetentionStoreUntil(context.Background(), spy, now, policy, nil, orderTrackingRetentionWatchdogDeleteBudget); err != nil {
		t.Fatal(err)
	}
	if got := spy.deletedIDs(); !slices.Equal(got, want) {
		t.Fatalf("deleted %v, want %v", got, want)
	}
}
