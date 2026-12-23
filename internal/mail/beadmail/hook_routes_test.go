package beadmail_test

import (
	"errors"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/session"
)

type spyEphemeralMailStore struct {
	beads.Store
	ephemeralCalls int
	listCalls      int
	lastQuery      beads.ListQuery
	ephemeralRows  []beads.Bead
	ephemeralErr   error
}

func (s *spyEphemeralMailStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.listCalls++
	return s.Store.List(q)
}

func (s *spyEphemeralMailStore) ListEphemeral(q beads.ListQuery) ([]beads.Bead, error) {
	s.ephemeralCalls++
	s.lastQuery = q
	if s.ephemeralErr != nil {
		return nil, s.ephemeralErr
	}
	return s.ephemeralRows, nil
}

type panicAddressDirectory struct{}

func (panicAddressDirectory) ResolveAddress(string, bool) (session.Info, error) {
	panic("ResolveAddress must not be called on pre-resolved routes")
}

func (panicAddressDirectory) ResolveMailboxAddress(string, bool) (session.Info, error) {
	panic("ResolveMailboxAddress must not be called on pre-resolved routes")
}

func (panicAddressDirectory) ListAddresses(bool) ([]session.Info, error) {
	panic("ListAddresses must not be called on pre-resolved routes")
}

func TestProvider_CheckHookRoutes_UsesEphemeralListerAndSkipsSessionLookup(t *testing.T) {
	mem := beads.NewMemStore()
	spy := &spyEphemeralMailStore{
		Store: mem,
		ephemeralRows: []beads.Bead{
			{
				ID:       "ci-wisp-m1",
				Title:    "Ordinary unread",
				Type:     "message",
				Status:   "open",
				Assignee: "gascity/worker",
				From:     "mayor",
			},
			{
				ID:       "ci-wisp-m2",
				Title:    "Auto handoff",
				Type:     "message",
				Status:   "open",
				Assignee: "ci-wisp-seat1",
				From:     "gascity/worker",
				Labels:   []string{mail.AutoHandoffLabel, mail.ArchiveAfterInjectLabel},
			},
			{
				ID:       "ci-wisp-m3",
				Title:    "Metadata read",
				Type:     "message",
				Status:   "open",
				Assignee: "gascity/worker",
				Metadata: map[string]string{mail.ReadMetadataKey: "true"},
			},
		},
	}

	p := beadmail.NewWithSessionDirectory(spy, panicAddressDirectory{})
	msgs, err := p.CheckHookRoutes([]string{"gascity/worker", "ci-wisp-seat1", "gascity/worker"})
	if err != nil {
		t.Fatalf("CheckHookRoutes: %v", err)
	}
	if spy.ephemeralCalls != 1 {
		t.Errorf("ephemeralCalls = %d, want 1", spy.ephemeralCalls)
	}
	if spy.listCalls != 0 {
		t.Errorf("listCalls = %d, want 0 (issues-side twin must be dropped)", spy.listCalls)
	}
	if len(spy.lastQuery.ExcludeLabels) != 1 || spy.lastQuery.ExcludeLabels[0] != "read" {
		t.Errorf("ExcludeLabels = %v, want [read]", spy.lastQuery.ExcludeLabels)
	}
	if len(msgs) != 2 {
		t.Fatalf("len(msgs) = %d, want 2: %+v", len(msgs), msgs)
	}
	if msgs[0].ID != "ci-wisp-m1" || msgs[0].AutoHandoffArchive {
		t.Errorf("msgs[0] = %+v, want ci-wisp-m1 with AutoHandoffArchive=false", msgs[0])
	}
	if msgs[1].ID != "ci-wisp-m2" || !msgs[1].AutoHandoffArchive {
		t.Errorf("msgs[1] = %+v, want ci-wisp-m2 with AutoHandoffArchive=true", msgs[1])
	}
	if !p.MarksAutoHandoffArchive() {
		t.Error("MarksAutoHandoffArchive() = false, want true")
	}
}

func TestProvider_CheckHookRoutes_FallsBackOnUnsupportedAndDirectRoutesSkipsDirectory(t *testing.T) {
	mem := beads.NewMemStore()
	if _, err := mem.Create(beads.Bead{
		Title:    "Durable fixture mail",
		Type:     "message",
		Status:   "open",
		Assignee: "mayor",
		From:     "worker",
	}); err != nil {
		t.Fatal(err)
	}
	spy := &spyEphemeralMailStore{
		Store:        mem,
		ephemeralErr: beads.ErrEphemeralListUnsupported,
	}
	p := beadmail.NewWithSessionDirectory(spy, panicAddressDirectory{})

	msgs, err := p.CheckHookRoutes([]string{"mayor", "ci-wisp-mayor"})
	if err != nil {
		t.Fatalf("CheckHookRoutes fallback: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Subject != "Durable fixture mail" {
		t.Fatalf("msgs = %+v, want durable fixture mail via fallback", msgs)
	}
	if spy.ephemeralCalls != 1 || spy.listCalls != 1 {
		t.Errorf("calls: ephemeral=%d list=%d, want 1 and 1", spy.ephemeralCalls, spy.listCalls)
	}

	direct, err := p.CheckDirectRoutes([]string{"mayor", "ci-wisp-mayor"})
	if err != nil {
		t.Fatalf("CheckDirectRoutes: %v", err)
	}
	if len(direct) != 1 {
		t.Fatalf("len(direct) = %d, want 1", len(direct))
	}
	if !errors.Is(spy.ephemeralErr, beads.ErrEphemeralListUnsupported) {
		t.Fatal("unexpected sentinel mutation")
	}
}
