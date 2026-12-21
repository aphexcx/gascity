package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/api"
)

// A1 and A14: hub mails alpha through a real relay, alpha files and tells,
// alpha answers, hub files the answer. Each side sends through its own door
// with gc's own API client, the way gc mail send and gc mail reply do with a
// context that names the door. The relay never holds the subject or body, and
// no agent log carries a subject, body, grant, private key or door token.
func TestEndToEndBothWays(t *testing.T) {
	hub, alpha := newCityFixture(t, "hub"), newCityFixture(t, "alpha")
	hub.pin(alpha)
	alpha.pin(hub)
	hub.keygen()
	alpha.keygen()
	rel := newRelayFixture(t, map[string]ed25519.PublicKey{"hub": hub.public(), "alpha": alpha.public()})
	hubAPI, alphaAPI := newCityAPI(t, "hub", "writer"), newCityAPI(t, "alpha", "reader")

	if err := hub.settings.set("door-notify", "on"); err != nil {
		t.Fatal(err)
	}
	hubDoor := hub.openDoor(t, hub.deps(rel.transport, hubAPI.transport()))
	alphaDoor := alpha.openDoor(t, alpha.deps(rel.transport, alphaAPI.transport()))
	rel.recorder.await(t, "both agents to publish and ask", func() bool {
		return len(rel.recorder.matching("PUT", "/key")) == 2 && askedBy(rel.recorder, "hub") && askedBy(rel.recorder, "alpha")
	})

	if _, err := hubDoor.gc(t, "alpha").SendMail(api.MailSendRequest{From: "hub/writer", To: "reader", Subject: subjectSentinel, Body: "line\x00two"}); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("expected NUL refusal before the good mail, got %v", err)
	}
	sent, err := hubDoor.gc(t, "alpha").SendMail(api.MailSendRequest{From: "hub/writer", To: "reader", Subject: subjectSentinel, Body: bodySentinel, Notify: true})
	if err != nil {
		t.Fatal(err)
	}
	if sent.ID == "" || sent.From != "hub/writer" || sent.To != "reader" || sent.Notified != nil {
		t.Fatalf("hub's door answered %+v, want an unconfirmed receipt", sent)
	}
	alphaAPI.recorder.await(t, "alpha to file the mail", func() bool { return len(alphaAPI.inbox("reader")) == 1 })
	got := alphaAPI.inbox("reader")[0]
	if got.From != "hub/writer" || got.Subject != subjectSentinel || got.Body != bodySentinel {
		t.Fatalf("alpha filed %+v", got)
	}
	rel.recorder.await(t, "alpha to tell the recipient", func() bool {
		return slices.ContainsFunc(alpha.gc.commands(), func(c []string) bool { return isWakeRequest(c, hub.id, got.ID) })
	})

	// The answer goes where gc mail reply sends it: through the context for
	// the city before the sender's first slash, to the rest of the sender.
	senderCity, recipient, _ := strings.Cut(got.From, "/")
	reply, err := alphaDoor.gc(t, senderCity).SendMail(api.MailSendRequest{From: "alpha/reader", To: recipient, Subject: "Re: " + subjectSentinel, Body: "reply " + bodySentinel})
	if err != nil {
		t.Fatal(err)
	}
	if reply.ID == sent.ID {
		t.Fatal("two envelopes share one id")
	}
	hubAPI.recorder.await(t, "hub to file the reply", func() bool { return len(hubAPI.inbox("writer")) == 1 })
	if back := hubAPI.inbox("writer")[0]; back.From != "alpha/reader" || back.Subject != "Re: "+subjectSentinel {
		t.Fatalf("hub filed %+v", back)
	}

	// The send verb takes the same road without the door.
	verb, err := Send(context.Background(), hub.settings, hub.deps(rel.transport, nil), Outgoing{To: "alpha/reader", From: "writer", Subject: "By the verb", Body: bodySentinel, Notify: true})
	if err != nil {
		t.Fatal(err)
	}
	if verb == "" || verb == sent.ID {
		t.Fatalf("the send verb printed id %q", verb)
	}
	alphaAPI.recorder.await(t, "alpha to file the verb's mail", func() bool { return len(alphaAPI.inbox("reader")) == 2 })
	rel.recorder.await(t, "alpha to ask for the verb's mail", func() bool { return len(alpha.gc.commands()) >= 2 })

	// Stop both agents before reading the relay's store files so an active
	// SQLite journal cannot vanish between ReadDir and ReadFile.
	hubDoor.run.stop(t)
	alphaDoor.run.stop(t)
	if cmds := hub.gc.commands(); len(cmds) != 0 {
		t.Fatalf("reply without notify caused gc calls %q", cmds)
	}
	cmds := alpha.gc.commands()
	for _, m := range alphaAPI.inbox("reader") {
		if len(cmds) != 2 || !slices.ContainsFunc(cmds, func(c []string) bool { return isWakeRequest(c, hub.id, m.ID) }) {
			t.Fatalf("expected one request per notified mail, got %q", cmds)
		}
	}

	store := rel.storeBytes()
	for _, secret := range []string{subjectSentinel, bodySentinel} {
		if bytes.Contains(store, []byte(secret)) {
			t.Fatalf("relay store holds %q", secret)
		}
	}

	var grants []string
	for _, r := range rel.recorder.all() {
		grants = append(grants, r.header.Values("X-GC-Relay-Grant")...)
	}
	for _, city := range []*cityFixture{hub, alpha} {
		log := city.log.String()
		secrets := append([]string{subjectSentinel, bodySentinel, base64.StdEncoding.EncodeToString(city.signer.Seed()), hubDoor.token, alphaDoor.token}, keyFileContents(t, city)...)
		for _, g := range grants {
			secrets = append(secrets, g, strings.SplitN(g, ".", 2)[0])
		}
		for _, secret := range secrets {
			if secret != "" && strings.Contains(log, secret) {
				t.Fatalf("%s log carries a secret %.24q", city.id, secret)
			}
		}
		asks := city.log.lines("ask ")
		if want := askCount(rel.recorder, city.id); len(asks) < want-1 || len(asks) > want {
			t.Fatalf("%s logged %d ask lines for %d reads", city.id, len(asks), want)
		}
		for _, line := range asks {
			if !strings.Contains(line, " outcome=") || !strings.Contains(line, " began=") || !strings.Contains(line, " ended=") {
				t.Fatalf("%s ask line lacks its timing or outcome: %q", city.id, line)
			}
		}
	}
}

func askedBy(r *recorder, city string) bool { return askCount(r, city) > 0 }

func askCount(r *recorder, city string) int {
	return len(r.matching("GET", "/v1/city/"+city+"/queue"))
}

// isWakeRequest reports whether cmd hands the filed mail id to the city's wake
// policy as mail from the peer city.
func isWakeRequest(cmd []string, peer, id string) bool {
	return slices.Equal(cmd, []string{"mail", "notify", "--json", "--require-listed", "--peer=" + peer, "--", id})
}

func keyFileContents(t *testing.T, c *cityFixture) []string {
	t.Helper()
	var out []string
	matches, err := filepath.Glob(filepath.Join(c.settings.EncryptionKeysDir, "*.key"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, strings.TrimSpace(string(b)))
	}
	return out
}
