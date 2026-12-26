package main

import (
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
)

var realCommentNoticeWake = commentNoticeWake

// useRealCommentNoticeWake takes the stub away again.
func useRealCommentNoticeWake(t *testing.T) {
	t.Helper()
	stubbed := commentNoticeWake
	commentNoticeWake = realCommentNoticeWake
	t.Cleanup(func() { commentNoticeWake = stubbed })
}

// stubCommentNoticeWake replaces the wake of a ticket's holder with record for
// the length of one test.
func stubCommentNoticeWake(t *testing.T, record func(sender, recipient, messageID string)) {
	t.Helper()
	orig := commentNoticeWake
	commentNoticeWake = func(_ string, _ *config.City, holder session.Info, sender, messageID string) error {
		record(sender, session.MailboxAddressFromInfo(holder), messageID)
		return nil
	}
	t.Cleanup(func() { commentNoticeWake = orig })
}

// replayCommentNotice sends the notice of a ticket's last comment once more.
func replayCommentNotice(t *testing.T, env *commentNoticeTestEnv, ticketID, senderSession string) {
	t.Helper()
	cfg, err := loadCityConfig(env.cityDir)
	if err != nil {
		t.Fatalf("loadCityConfig: %v", err)
	}
	ledger, err := openCommentLedger(env.cityDir, cfg, bdCityScopeTarget(env.cityDir, cfg))
	if err != nil {
		t.Fatalf("openCommentLedger: %v", err)
	}
	ticket, err := ledger.ticket(ticketID)
	if err != nil {
		t.Fatalf("ticket: %v", err)
	}
	comments, err := ledger.comments(ticketID)
	if err != nil {
		t.Fatalf("comments: %v", err)
	}
	cityStore, front, release, err := openCommentSessions(env.cityDir, cfg)
	if err != nil {
		t.Fatalf("sessions: %v", err)
	}
	defer release()
	holders, err := liveTicketHolders(front, ticket.Bead)
	if err != nil || len(holders) != 1 {
		t.Fatalf("holders = %+v (%v), want one", holders, err)
	}
	notices := commentNotices{ledger: ledger, cityStore: cityStore, front: front, ticket: ticket, holders: holders, all: comments, stderr: t.Output()}
	if err := notices.send(comments[len(comments)-1], senderSession); err != nil {
		t.Fatalf("replaying the notice: %v", err)
	}
}
