package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/mailtest"
)

// A delivery's written name, after the key id, is ordinary segments joined by
// slashes. One that holds a . or .. segment, an empty segment, a backslash or
// a control character is refused with the API's ordinary 400 before the
// recipient is looked up, its Idempotency-Key is taken or any provider is
// asked: nothing is filed and no mail-sent event is recorded. The gate
// admitted the operation, so its record line reads admitted with status 400.

// assertRefusedName checks that answer is the API's ordinary invalid-request
// refusal of the sender's name and that the gate recorded it as an admitted
// mail POST answered 400.
func (l *senderListener) assertRefusedName(t *testing.T, what string, answer mailPostAnswer, kid string) {
	t.Helper()
	var problem struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Detail string `json:"detail"`
	}
	if answer.status != http.StatusBadRequest || json.Unmarshal([]byte(answer.raw), &problem) != nil ||
		problem.Type != "urn:gascity:error:invalid-request" || problem.Status != http.StatusBadRequest ||
		problem.Detail != mail.ErrDeliveredSenderName.Error() {
		t.Errorf("%s: %d %s, want the 400 invalid-request problem refusing the sender's name", what, answer.status, answer.raw)
	}
	want := fmt.Sprintf(`hardened write: decision=admitted kid=%q key=directory op="POST /v0/city/{cityName}/mail" city=%q status=400 reason=ok req_id=`, kid, senderCity)
	if lines := l.log.take(); len(lines) != 1 || len(lines[0]) < len(want) || lines[0][:len(want)] != want {
		t.Errorf("%s: record lines %q, want one beginning %q", what, lines, want)
	}
}

func (l *senderListener) mailSentCount() int {
	n := 0
	for _, e := range l.events.Events {
		if e.Type == events.MailSent {
			n++
		}
	}
	return n
}

// The built-in provider behind the listener stores nothing for a refused
// name, and the refused request's Idempotency-Key then files a mail of its
// own.
func TestHardenedDeliveryRefusesANameThatIsAPath(t *testing.T) {
	l := newSenderListener(t, "alpha")
	l.log.take()
	refused := mailtest.RefusedDeliveredNames("alpha")
	for i, written := range refused {
		what := "written " + strconv.Quote(written)
		answer := l.deliver(t, "alpha", mailPostBody{From: written, To: "human", Subject: "update", Notify: true}, "name-"+strconv.Itoa(i))
		t.Logf("name %s -> %d %s", what, answer.status, answer.raw)
		l.assertRefusedName(t, what, answer, "alpha")
	}
	if n := l.messageCount(t); n != 0 {
		t.Errorf("refused deliveries stored %d messages, want none", n)
	}
	if n := l.mailSentCount(); n != 0 {
		t.Errorf("refused deliveries recorded %d mail-sent events, want none", n)
	}
	for i := range refused {
		answer := l.deliver(t, "alpha", mailPostBody{From: "mayor", To: "human", Subject: "update", Body: "again"}, "name-"+strconv.Itoa(i))
		l.assertDelivered(t, "the refused request's Idempotency-Key", answer, "alpha", "alpha/mayor")
	}
}

// The name is refused before anything else the mail POST does: a refused name
// sent to an address the city cannot resolve, or with an Idempotency-Key the
// same key already filed with another body, is refused for its name.
func TestHardenedDeliveryRefusesTheNameFirst(t *testing.T) {
	l := newSenderListener(t, "alpha")
	filed := l.deliver(t, "alpha", mailPostBody{From: "mayor", To: "human", Subject: "update", Body: "one"}, "taken")
	l.assertDelivered(t, "the first filing", filed, "alpha", "alpha/mayor")
	l.log.take()
	for _, tc := range []struct {
		what string
		body mailPostBody
		key  string
	}{
		{"to an address the city cannot resolve", mailPostBody{From: "../mayor", To: "nobody-here", Subject: "update"}, ""},
		{"with an Idempotency-Key filed with another body", mailPostBody{From: "../mayor", To: "human", Subject: "update", Body: "two"}, "taken"},
	} {
		l.assertRefusedName(t, tc.what, l.deliver(t, "alpha", tc.body, tc.key), "alpha")
	}
	if n := l.messageCount(t); n != 1 {
		t.Errorf("%d messages stored, want the first filing alone", n)
	}
}

// A provider without the delivery capability, such as the MCP Agent Mail
// bridge, is never handed a refused name through Send. A rig agent's name is
// handed on as KEYID/RIG/AGENT.
func TestHardenedDeliveryNeverHandsAProviderANameThatIsAPath(t *testing.T) {
	l := newSenderListener(t, "alpha")
	double := &sendOnlyMail{Provider: l.state.cityMailProv}
	l.state.cityMailProv = double
	l.log.take()
	for _, written := range mailtest.RefusedDeliveredNames("alpha") {
		what := "written " + strconv.Quote(written)
		l.assertRefusedName(t, what, l.deliver(t, "alpha", mailPostBody{From: written, To: "human", Subject: "update"}, ""), "alpha")
	}
	if len(double.froms) != 0 {
		t.Fatalf("send-only provider was handed %q, want nothing", double.froms)
	}
	answer := l.deliver(t, "alpha", mailPostBody{From: mailtest.RigAgentName, To: "human", Subject: "update"}, "")
	if want := []string{"alpha/" + mailtest.RigAgentName}; answer.status != http.StatusCreated || !slices.Equal(double.froms, want) {
		t.Fatalf("a rig agent's delivery: %d %s, handed %q; want 201 and %q", answer.status, answer.raw, double.froms, want)
	}
}

// gc's remote sender writes an agent inside a rig as CITY/RIG/AGENT. Its
// delivery is stored as KEYID/RIG/AGENT, the slash between ordinary segments
// kept.
func TestHardenedDeliveryOfARigAgentKeepsItsName(t *testing.T) {
	l := newSenderListener(t, "alpha")
	for _, written := range []string{"alpha/" + mailtest.RigAgentName, mailtest.RigAgentName} {
		answer := l.deliver(t, "alpha", mailPostBody{From: written, To: "human", Subject: "update"}, "")
		l.assertDelivered(t, "written "+written, answer, "alpha", "alpha/"+mailtest.RigAgentName)
	}
}
