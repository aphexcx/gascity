package beadmail

import (
	"errors"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/mailtest"
	"github.com/gastownhall/gascity/internal/session"
)

// The built-in provider stores a delivered mail itself.
var _ mail.DeliveryProvider = (*Provider)(nil)

// unaskedDirectory fails the test if the provider asks it anything, so a
// delivery that never consults the city's sessions is shown, not inferred.
type unaskedDirectory struct{ t *testing.T }

func (d unaskedDirectory) ResolveAddress(selector string, _ bool) (session.Info, error) {
	d.t.Errorf("session directory asked to resolve %q", selector)
	return session.Info{}, session.ErrSessionNotFound
}

func (d unaskedDirectory) ResolveMailboxAddress(selector string, _ bool) (session.Info, error) {
	d.t.Errorf("session directory asked to resolve mailbox %q", selector)
	return session.Info{}, session.ErrSessionNotFound
}

func (d unaskedDirectory) ListAddresses(bool) ([]session.Info, error) {
	d.t.Error("session directory asked to list addresses")
	return nil, nil
}

func (d unaskedDirectory) ListLiveAddresses() ([]session.Info, error) {
	d.t.Error("session directory asked to list live addresses")
	return nil, nil
}

// A16 (at the provider). A delivered sender is stamped and never put to the
// city's session directory, even when it reads like a local agent's alias.
func TestDeliverNeverAsksTheSessionDirectory(t *testing.T) {
	store := beads.NewMemStore()
	p := NewWithSessionDirectory(store, unaskedDirectory{t})
	for _, written := range []string{"worker", "alpha/worker"} {
		msg, err := p.Deliver(mail.Delivery{KeyID: "alpha", From: written, To: "human", Subject: "update", Body: "hello"})
		if err != nil {
			t.Fatalf("Deliver(%q): %v", written, err)
		}
		if msg.From != "alpha/worker" || msg.DeliveredKeyID != "alpha" || msg.FromSessionID != "" || msg.To != "human" || msg.Subject != "update" || msg.Body != "hello" || msg.ThreadID == "" {
			t.Errorf("Deliver(%q) = %+v", written, msg)
		}
		b, err := store.Get(msg.ID)
		if err != nil {
			t.Fatal(err)
		}
		if b.From != "alpha/worker" || b.Assignee != "human" || b.Type != messageBeadType {
			t.Errorf("stored bead for %q: from %q to %q type %q", written, b.From, b.Assignee, b.Type)
		}
		for _, key := range []string{fromSessionIDMetadataKey, fromDisplayMetadataKey} {
			if v, ok := b.Metadata[key]; ok {
				t.Errorf("delivery of %q stored %s=%q", written, key, v)
			}
		}
		if got := b.Metadata[mail.DeliveredKeyIDMetadataKey]; got != "alpha" {
			t.Errorf("delivery of %q: %s=%q, want alpha", written, mail.DeliveredKeyIDMetadataKey, got)
		}
		read, err := p.Get(msg.ID)
		if err != nil || read.From != "alpha/worker" || read.DeliveredKeyID != "alpha" || read.FromSessionID != "" {
			t.Errorf("read back %q: %+v, %v", written, read, err)
		}
	}
}

// A delivery whose name, after the key id, is not ordinary segments joined by
// slashes is refused and stores nothing. A rig agent's name keeps its slash.
func TestDeliverRefusesANameThatIsAPath(t *testing.T) {
	store := beads.NewMemStore()
	p := NewWithSessionDirectory(store, unaskedDirectory{t})
	for _, written := range mailtest.RefusedDeliveredNames("alpha") {
		msg, err := p.Deliver(mail.Delivery{KeyID: "alpha", From: written, To: "human", Subject: "update", Body: "hello"})
		if !errors.Is(err, mail.ErrDeliveredSenderName) {
			t.Errorf("Deliver(%q) = stored %q, %v; want ErrDeliveredSenderName", written, msg.From, err)
		}
	}
	stored, err := store.List(beads.ListQuery{Type: messageBeadType, TierMode: beads.TierBoth, IncludeClosed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 0 {
		froms := make([]string, 0, len(stored))
		for _, b := range stored {
			froms = append(froms, b.From)
		}
		t.Errorf("refused deliveries stored %d messages from %q, want none", len(stored), froms)
	}
	msg, err := p.Deliver(mail.Delivery{KeyID: "alpha", From: mailtest.RigAgentName, To: "human", Subject: "update", Body: "hello"})
	if err != nil || msg.From != "alpha/"+mailtest.RigAgentName {
		t.Errorf("Deliver(%q) = %q, %v; want alpha/%s", mailtest.RigAgentName, msg.From, err, mailtest.RigAgentName)
	}
}

// A delivery with a filing key is found again only as a delivery, under the
// same key and body, including after archive.
func TestDeliveryFilingsStayApartFromAPIFilings(t *testing.T) {
	store := beads.NewMemStore()
	p := New(store)
	filing, err := mail.DeliveryFilingKey("alpha", "retry-1")
	if err != nil {
		t.Fatal(err)
	}
	delivered, err := p.Deliver(mail.Delivery{KeyID: "alpha", From: "mayor", To: "human", Subject: "update", FilingKey: filing, BodyHash: "h1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Archive(delivered.ID); err != nil {
		t.Fatal(err)
	}
	got, found, err := p.LookupDelivery(filing, "h1")
	if err != nil || !found || got.ID != delivered.ID {
		t.Fatalf("LookupDelivery after archive = %+v, %t, %v; want the delivery", got, found, err)
	}
	if _, _, err := p.LookupDelivery(filing, "h2"); !errors.Is(err, mail.ErrFilingMismatch) {
		t.Fatalf("LookupDelivery with another body: %v, want ErrFilingMismatch", err)
	}
	if _, found, err := p.LookupFiling(filing, "h1"); err != nil || found {
		t.Fatalf("LookupFiling found a delivery under its filing key: %t, %v", found, err)
	}
	// An API filing whose Idempotency-Key is the delivery's filing key, character
	// for character, is another filing.
	filed, err := p.SendFiling("alpha/mayor", "human", "update", "", filing, "h1")
	if err != nil {
		t.Fatal(err)
	}
	if got, found, err := p.LookupDelivery(filing, "h1"); err != nil || !found || got.ID != delivered.ID {
		t.Fatalf("LookupDelivery after an API filing under the same text = %+v, %t, %v", got, found, err)
	}
	if got, found, err := p.LookupFiling(filing, "h1"); err != nil || !found || got.ID != filed.ID {
		t.Fatalf("LookupFiling = %+v, %t, %v; want the API filing", got, found, err)
	}
	if b, _ := store.Get(filed.ID); b.Metadata[mail.DeliveredKeyIDMetadataKey] != "" {
		t.Errorf("API filing carries %s", mail.DeliveredKeyIDMetadataKey)
	}
	if _, found, err := p.LookupDelivery("beta/retry-1", "h1"); err != nil || found {
		t.Fatalf("another key's filing key found a delivery: %t, %v", found, err)
	}
}

func TestDeliverRefusesAnIncompleteDelivery(t *testing.T) {
	p := New(beads.NewMemStore())
	for name, d := range map[string]mail.Delivery{
		"no recipient":          {KeyID: "alpha", From: "mayor", Subject: "update"},
		"no subject":            {KeyID: "alpha", From: "mayor", To: "human"},
		"key id with a slash":   {KeyID: "a/b", From: "mayor", To: "human", Subject: "update"},
		"no key id":             {From: "mayor", To: "human", Subject: "update"},
		"filing key, no hash":   {KeyID: "alpha", From: "mayor", To: "human", Subject: "update", FilingKey: "alpha/k"},
		"hash, no filing key":   {KeyID: "alpha", From: "mayor", To: "human", Subject: "update", BodyHash: "h"},
		"filing of another key": {KeyID: "alpha", From: "mayor", To: "human", Subject: "update", FilingKey: "beta/k", BodyHash: "h"},
	} {
		if msg, err := p.Deliver(d); err == nil {
			t.Errorf("%s: delivered %+v", name, msg)
		}
	}
}
