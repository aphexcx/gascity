package beadmail

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
)

var cachedMailNow = time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)

// mailLedger is a store with one ticket and mail in every state a reader tells
// apart: unread, read, in a thread, an automatic handoff, closed and swept.
func mailLedger() *beads.MemStore {
	row := func(id, status, to string, age time.Duration, metadata map[string]string, labels ...string) beads.Bead {
		at := cachedMailNow.Add(-age)
		return beads.Bead{
			ID: id, Title: "subject " + id, Description: "body", Status: status, Type: "message", From: "sender", Assignee: to,
			Ephemeral: true, Labels: labels, Metadata: metadata, CreatedAt: at, UpdatedAt: at,
		}
	}
	isRead := func() map[string]string { return map[string]string{mail.ReadMetadataKey: "true"} }
	return beads.NewMemStoreFrom(100, []beads.Bead{
		{ID: "gc-1", Title: "ticket", Status: "open", Type: "task", Assignee: "worker", CreatedAt: cachedMailNow},
		row("gc-2", "open", "worker", time.Minute, nil),
		row("gc-3", "open", "worker", 3*time.Hour, isRead(), "read"),
		row("gc-4", "open", "worker", 2*time.Hour, nil, "thread:t1"),
		row("gc-5", "open", "other", time.Hour, nil, "thread:t1", "reply-to:gc-4"),
		row("gc-6", "open", "worker", 4*time.Hour, nil, mail.AutoHandoffLabel, mail.ArchiveAfterInjectLabel),
		row("gc-7", "closed", "worker", 5*time.Hour, nil),
		row("gc-8", "closed", "worker", 6*time.Hour, map[string]string{mail.ReadMetadataKey: "true", "close_reason": RetentionSweepCloseReason}, "read"),
		row("gc-9", "open", "other", 7*time.Hour, isRead(), "read"),
	}, nil)
}

// cachedLedger is that store behind a controller's live cache.
func cachedLedger(t *testing.T) (*beads.CachingStore, *beads.MemStore) {
	t.Helper()
	store := mailLedger()
	cache := beads.NewCachingStoreForTest(store, nil)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	return cache, store
}

func mailLine(m mail.Message) string {
	return fmt.Sprintf("%s to=%s read=%v closed=%v thread=%s reply=%s", m.ID, m.To, m.Read, m.Closed, m.ThreadID, m.ReplyTo)
}

// mailAnswers asks a provider everything a reader of mail asks.
func mailAnswers(p *Provider) map[string]string {
	answers := make(map[string]string)
	list := func(name string, msgs []mail.Message, err error) {
		var lines []string
		for _, m := range msgs {
			lines = append(lines, mailLine(m))
		}
		slices.Sort(lines)
		answers[name] = fmt.Sprintf("%q %v", lines, err)
	}
	worker := []string{"worker"}
	msgs, err := p.InboxRecipients(worker)
	list("inbox", msgs, err)
	msgs, err = p.CheckRecipients(worker)
	list("check", msgs, err)
	msgs, err = p.All("worker")
	list("all", msgs, err)
	msgs, err = p.All("")
	list("everybody's", msgs, err)
	msgs, err = p.CheckAutoHandoffs(worker)
	list("handoffs", msgs, err)
	routes, err := p.OpenRoutes([]string{"worker", "other"})
	list("open routes", routes.messages(func(beads.Bead) bool { return true }), err)
	msgs, err = p.Thread("t1")
	list("thread", msgs, err)
	msgs, err = p.Thread("gc-5")
	list("thread of a mail", msgs, err)
	msgs, err = p.ArchiveCandidates(ArchiveFilter{Recipients: worker, IncludeRead: true})
	list("archive candidates", msgs, err)
	for _, recipient := range []string{"worker", "other", ""} {
		total, unread, err := p.Count(recipient)
		answers["count "+recipient] = fmt.Sprintf("%d/%d %v", unread, total, err)
	}
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("gc-%d", i)
		m, err := p.Get(id)
		answers["get "+id] = fmt.Sprintf("%s %v notfound=%v", mailLine(m), err != nil, errors.Is(err, mail.ErrNotFound))
	}
	return answers
}

func compareAnswers(t *testing.T, got, want map[string]string) {
	t.Helper()
	for question, answer := range want {
		if got[question] != answer {
			t.Errorf("%s: through the cache\n  %s\nfrom the store\n  %s", question, got[question], answer)
		}
	}
}

// Every reader of mail gets through a controller's cache, which holds no mail, what
// the store holds: at first, and after another process sent, read, unread, archived
// and deleted mail without a word to the controller.
func TestReadersOfMailGetTheStoresAnswerThroughTheCache(t *testing.T) {
	cache, store := cachedLedger(t)
	through, direct := New(cache), New(store)
	want := mailAnswers(direct)
	if want["count worker"] != "3/4 <nil>" {
		t.Fatalf("the ledger answers %s, want three unread of four", want["count worker"])
	}
	compareAnswers(t, mailAnswers(through), want)

	sent, err := direct.Send("sender", "worker", "new", "body")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []error{direct.MarkRead("gc-2"), direct.MarkUnread("gc-3"), direct.Archive("gc-4"), store.Delete("gc-6")} {
		if step != nil {
			t.Fatal(step)
		}
	}
	want = mailAnswers(direct)
	if want["count worker"] != "2/3 <nil>" {
		t.Fatalf("the ledger answers %s after %s came, want two unread of three", want["count worker"], sent.ID)
	}
	compareAnswers(t, mailAnswers(through), want)
}

// What a reader does through the cache is in the store and in the next answer.
func TestWritersOfMailThroughTheCache(t *testing.T) {
	cache, store := cachedLedger(t)
	through := New(cache)
	if _, err := through.Read("gc-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := through.Reply("gc-4", "worker", "", "answer"); err != nil {
		t.Fatal(err)
	}
	for _, step := range []error{through.MarkUnread("gc-3"), through.Archive("gc-6")} {
		if step != nil {
			t.Fatal(step)
		}
	}
	if err := through.Archive("gc-6"); !errors.Is(err, mail.ErrAlreadyArchived) {
		t.Errorf("a second archive = %v, want ErrAlreadyArchived", err)
	}
	compareAnswers(t, mailAnswers(through), mailAnswers(New(store)))
}

// The sweep of read mail and the purge after it take the same mail through the
// cache as from the store, whatever a cache would have remembered of it.
func TestReadMailSweepAndPurgeThroughTheCache(t *testing.T) {
	cutoff := cachedMailNow.Add(-2 * time.Hour)
	run := func(sweepStore beads.Store, ledger *beads.MemStore) (string, []string) {
		// Another process reads one old mail and takes the mark off another.
		direct := New(ledger)
		if err := errors.Join(direct.MarkRead("gc-6"), direct.MarkUnread("gc-3")); err != nil {
			t.Fatal(err)
		}
		mailStore := beads.MailStore{Store: sweepStore}
		due, err := CountReadMessagesBefore(mailStore, cutoff, 0)
		if err != nil {
			t.Fatal(err)
		}
		closed, closeErrs, err := SweepReadMessagesBefore(mailStore, cutoff, 0, RetentionSweepCloseReason)
		if err := errors.Join(append(closeErrs, err)...); err != nil {
			t.Fatal(err)
		}
		purged, err := PurgeReadMessageWisps(context.Background(), mailStore, cutoff)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := ledger.List(beads.ListQuery{AllowScan: true, IncludeClosed: true, TierMode: beads.TierBoth})
		if err != nil {
			t.Fatal(err)
		}
		var left []string
		for _, b := range rows {
			left = append(left, fmt.Sprintf("%s %s %s", b.ID, b.Status, b.Metadata["close_reason"]))
		}
		slices.Sort(left)
		return fmt.Sprintf("due %d, closed %d, purged %d", due, closed, purged), left
	}
	plain := mailLedger()
	wantCounts, wantRows := run(plain, plain)
	if wantCounts != "due 2, closed 2, purged 3" {
		t.Fatalf("from the store: %s; want two due and closed, and three purged", wantCounts)
	}
	cache, ledger := cachedLedger(t)
	gotCounts, gotRows := run(cache, ledger)
	if gotCounts != wantCounts {
		t.Errorf("through the cache: %s; from the store: %s", gotCounts, wantCounts)
	}
	if !slices.Equal(gotRows, wantRows) {
		t.Errorf("rows after the sweep through the cache\n  %q\nfrom the store\n  %q", gotRows, wantRows)
	}
}
