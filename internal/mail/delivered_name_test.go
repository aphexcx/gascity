package mail_test

import (
	"errors"
	"testing"

	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/mailtest"
)

// The name of a delivered sender, after the key id, is ordinary segments
// joined by slashes: never a . or .. segment, an empty segment, a backslash
// or a control character.
func TestDeliveredSenderRefusesANameThatIsAPath(t *testing.T) {
	for _, written := range mailtest.RefusedDeliveredNames("alpha") {
		got, err := mail.DeliveredSender("alpha", written)
		if !errors.Is(err, mail.ErrDeliveredSenderName) || got != "" {
			t.Errorf("DeliveredSender(alpha, %q) = %q, %v; want no sender and ErrDeliveredSenderName", written, got, err)
		}
	}
}

func TestDeliveredSenderKeepsOrdinarySegments(t *testing.T) {
	for _, tc := range []struct{ written, want string }{
		{mailtest.RigAgentName, "alpha/" + mailtest.RigAgentName},
		{"alpha/" + mailtest.RigAgentName, "alpha/" + mailtest.RigAgentName},
		{"beta/mayor", "alpha/beta/mayor"},
		{"a.b", "alpha/a.b"},
		{"...", "alpha/..."},
		{".mayor/x..", "alpha/.mayor/x.."},
		{"mayor\n", "alpha/mayor"},
		{"\t mayor \r\n", "alpha/mayor"},
		{"alpha/", "alpha/human"},
	} {
		got, err := mail.DeliveredSender("alpha", tc.written)
		if err != nil || got != tc.want {
			t.Errorf("DeliveredSender(alpha, %q) = %q, %v; want %q", tc.written, got, err, tc.want)
		}
	}
}
