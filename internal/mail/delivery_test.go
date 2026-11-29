package mail

import (
	"errors"
	"strings"
	"testing"
)

// The sender of a delivered mail is KID/NAME: the text before the first slash
// is always the id of the key that delivered it.
func TestDeliveredSender(t *testing.T) {
	for _, tc := range []struct{ written, want string }{
		{"alpha/mayor", "alpha/mayor"},
		{"mayor", "alpha/mayor"},
		{" mayor ", "alpha/mayor"},
		{"human", "alpha/human"},
		{"", "alpha/human"},
		{"   ", "alpha/human"},
		{"alpha/", "alpha/human"},
		{"alpha/  ", "alpha/human"},
		{"beta/mayor", "alpha/beta/mayor"},
		{"alpha/alpha/x", "alpha/alpha/x"},
		{"alphabet/x", "alpha/alphabet/x"},
		{"Alpha/x", "alpha/Alpha/x"},
		{"alpha/ x", "alpha/ x"},
	} {
		got, err := DeliveredSender("alpha", tc.written)
		if err != nil {
			t.Errorf("DeliveredSender(alpha, %q): %v", tc.written, err)
			continue
		}
		if got != tc.want {
			t.Errorf("DeliveredSender(alpha, %q) = %q, want %q", tc.written, got, tc.want)
		}
		rest, ok := strings.CutPrefix(got, "alpha/")
		if !ok || rest == "" {
			t.Errorf("DeliveredSender(alpha, %q) = %q, want the key id, a slash and a non-empty rest", tc.written, got)
		}
	}
}

func TestDeliveredSenderRefusesAKeyIDItCannotStamp(t *testing.T) {
	for _, kid := range []string{"", "a/b", "/", "alpha/"} {
		got, err := DeliveredSender(kid, "mayor")
		if !errors.Is(err, ErrDeliveryKeyID) || got != "" {
			t.Errorf("DeliveredSender(%q, mayor) = %q, %v; want no sender and ErrDeliveryKeyID", kid, got, err)
		}
	}
}

// A delivery's filing key is one key's own: two keys never share one, and
// a key id cannot be read two ways out of it.
func TestDeliveryFilingKey(t *testing.T) {
	alpha, err := DeliveryFilingKey("alpha", "retry-1")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := DeliveryFilingKey("beta", "retry-1")
	if err != nil {
		t.Fatal(err)
	}
	if alpha == beta {
		t.Fatalf("two keys share the filing key %q", alpha)
	}
	if alpha == "retry-1" {
		t.Fatalf("the filing key %q is the caller's own text", alpha)
	}
	// "alpha" with "b/c" and a key id "alpha/b" with "c" are not one filing:
	// the second key id cannot exist.
	split, err := DeliveryFilingKey("alpha", "b/c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DeliveryFilingKey("alpha/b", "c"); !errors.Is(err, ErrDeliveryKeyID) {
		t.Fatalf("key id with a slash: %v, want ErrDeliveryKeyID", err)
	}
	if split == alpha {
		t.Fatalf("distinct keys share %q", split)
	}
	for _, kid := range []string{"", "a/b"} {
		if got, err := DeliveryFilingKey(kid, "retry-1"); !errors.Is(err, ErrDeliveryKeyID) || got != "" {
			t.Errorf("DeliveryFilingKey(%q) = %q, %v; want ErrDeliveryKeyID", kid, got, err)
		}
	}
	if got, err := DeliveryFilingKey("alpha", ""); err == nil || got != "" {
		t.Errorf("DeliveryFilingKey with no Idempotency-Key = %q, %v; want an error", got, err)
	}
}
