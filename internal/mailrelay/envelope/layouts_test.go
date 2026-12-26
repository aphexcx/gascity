package envelope

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func sampleRecord(t *testing.T) LayoutRecord {
	t.Helper()
	at := instant.Unix()
	r, err := SignLayoutRecord("alpha", at, at+3600, 458871, []string{"mail-v1", "a-later-layout"}, signingKey(1))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func recordWire(t *testing.T, r LayoutRecord) []byte {
	t.Helper()
	wire, err := r.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func TestLayoutRecordRoundTrip(t *testing.T) {
	signed := sampleRecord(t)
	wire := recordWire(t, signed)
	got, err := ParseLayoutRecord(wire)
	if err != nil || !reflect.DeepEqual(got, signed) {
		t.Fatalf("parsed %+v, %v; want %+v", got, err, signed)
	}
	if err := got.Verify("alpha", signingKey(1).Public().(ed25519.PublicKey)); err != nil {
		t.Fatal(err)
	}
	// A name this build does not know is kept, and does not disturb the rest.
	if !got.Reads(LayoutMail, 458871) || !got.Reads("a-later-layout", 1) || got.Reads("another", 1) {
		t.Fatalf("layouts read as %q", got.Layouts)
	}
	if got.Reads(LayoutMail, 458872) || got.Reads(LayoutMail, -1) {
		t.Fatal("a size outside the record passed")
	}
}

// The encoding is fixed: cities on different builds verify each other's.
func TestLayoutRecordGolden(t *testing.T) {
	if got := recordWire(t, sampleRecord(t)); !bytes.Equal(got, fixture(t, "testdata/layouts.b64")) {
		t.Fatalf("wire changed: %s", base64.StdEncoding.EncodeToString(got))
	}
}

func TestLayoutRecordExactParsing(t *testing.T) {
	wire := recordWire(t, sampleRecord(t))
	for n := range len(wire) {
		if _, err := ParseLayoutRecord(wire[:n]); err == nil {
			t.Fatalf("a record cut to %d of %d bytes parsed", n, len(wire))
		}
	}
	if _, err := ParseLayoutRecord(append(bytes.Clone(wire), 0)); !errors.Is(err, ErrFormat) {
		t.Fatalf("one byte more: %v", err)
	}
	next := bytes.Clone(wire)
	next[0]++
	if _, err := ParseLayoutRecord(next); !errors.Is(err, ErrFormat) {
		t.Fatalf("another version: %v", err)
	}
}

func TestLayoutRecordFieldBounds(t *testing.T) {
	at := instant.Unix()
	names := func(n int) []string {
		var out []string
		for i := range n {
			out = append(out, fmt.Sprintf("%s%02d", strings.Repeat("n", 30), i))
		}
		return out
	}
	widest, err := SignLayoutRecord(strings.Repeat("c", 40), at, at+86400, math.MaxUint32, names(16), signingKey(1))
	if err != nil {
		t.Fatal(err)
	}
	wire := recordWire(t, widest)
	if len(wire) != MaxLayoutRecordSize {
		t.Fatalf("the widest record has %d bytes, the bound is %d", len(wire), MaxLayoutRecordSize)
	}
	if _, err := ParseLayoutRecord(wire); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		city    string
		issued  int64
		expires int64
		layouts []string
		want    error
	}{
		{"city", "Alpha", at, at + 1, nil, ErrAddress},
		{"no lifetime", "alpha", at, at, nil, ErrFormat},
		{"over a day", "alpha", at, at + 86401, nil, ErrFormat},
		{"before 1970", "alpha", -1, 1, nil, ErrFormat},
		{"too many names", "alpha", at, at + 1, names(17), ErrFormat},
		{"a name twice", "alpha", at, at + 1, []string{"mail-v1", "mail-v1"}, ErrFormat},
		{"an empty name", "alpha", at, at + 1, []string{""}, ErrFormat},
		{"a long name", "alpha", at, at + 1, []string{strings.Repeat("n", 33)}, ErrFormat},
		{"capitals", "alpha", at, at + 1, []string{"Mail"}, ErrFormat},
		{"a space", "alpha", at, at + 1, []string{"mail v1"}, ErrFormat},
		{"a digit first", "alpha", at, at + 1, []string{"1mail"}, ErrFormat},
	} {
		if _, err := SignLayoutRecord(tc.city, tc.issued, tc.expires, 1, tc.layouts, signingKey(1)); !errors.Is(err, tc.want) {
			t.Errorf("%s: signing gave %v, want %v", tc.name, err, tc.want)
		}
	}
	// A signed record that breaks a bound is refused on arrival too.
	unordered := bytes.Replace(recordWire(t, sampleRecord(t)), []byte("a-later-layout"), []byte("z-later-layout"), 1)
	if _, err := ParseLayoutRecord(unordered); !errors.Is(err, ErrFormat) {
		t.Fatalf("names out of order: %v", err)
	}
}

func TestLayoutRecordVerify(t *testing.T) {
	signed := sampleRecord(t)
	signer := signingKey(1).Public().(ed25519.PublicKey)
	if err := signed.Verify("beta", signer); !errors.Is(err, ErrAddress) {
		t.Fatalf("another city: %v", err)
	}
	if err := signed.Verify("alpha", signingKey(3).Public().(ed25519.PublicKey)); !errors.Is(err, ErrSignature) {
		t.Fatalf("another key: %v", err)
	}
	for name, change := range map[string]func(*LayoutRecord){
		"issued":  func(r *LayoutRecord) { r.Issued++ },
		"expires": func(r *LayoutRecord) { r.Expires++ },
		"size":    func(r *LayoutRecord) { r.MaxEnvelope++ },
		"layouts": func(r *LayoutRecord) { r.Layouts = []string{"mail-v1"} },
	} {
		changed := signed
		change(&changed)
		if err := changed.Verify("alpha", signer); !errors.Is(err, ErrSignature) {
			t.Errorf("changed %s: %v", name, err)
		}
	}
}

// One key signs statements, mail, grants and records; no signature made for
// one passes as another.
func TestLayoutRecordContextIsItsOwn(t *testing.T) {
	signer := signingKey(1)
	public := signer.Public().(ed25519.PublicKey)
	signed := sampleRecord(t)
	b, err := signed.bytes()
	if err != nil {
		t.Fatal(err)
	}
	for _, context := range []string{statementContext, mailContext, ""} {
		forged := signed
		copy(forged.Signature[:], ed25519.Sign(signer, append([]byte(context), b...)))
		if err := forged.Verify("alpha", public); !errors.Is(err, ErrSignature) {
			t.Errorf("a signature under %q passed as a record: %v", context, err)
		}
	}
	stmt, err := SignStatement("alpha", "k", boxKey(t, 2).PublicKey(), instant.Unix(), signer)
	if err != nil {
		t.Fatal(err)
	}
	stmt.Signature = signed.Signature
	if err := stmt.Verify("alpha", public); !errors.Is(err, ErrSignature) {
		t.Fatalf("a record's signature passed on a key statement: %v", err)
	}
	statement, err := stmt.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseLayoutRecord(statement); err == nil {
		t.Fatal("a key statement parsed as a record")
	}
	if _, err := ParseStatement(recordWire(t, signed)); err == nil {
		t.Fatal("a record parsed as a key statement")
	}
}

func TestLayoutRecordLive(t *testing.T) {
	r := sampleRecord(t)
	for _, tc := range []struct {
		name string
		at   time.Time
		want bool
	}{
		{"when issued", instant, true},
		{"in its last second", instant.Add(time.Hour - time.Second), true},
		{"when it runs out", instant.Add(time.Hour), false},
		{"on a clock five minutes behind", instant.Add(-5 * time.Minute), true},
		{"on a clock further behind", instant.Add(-5*time.Minute - time.Second), false},
	} {
		if got := r.Live(tc.at); got != tc.want {
			t.Errorf("%s: live=%t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestLayoutRecordSuccession(t *testing.T) {
	first := sampleRecord(t)
	sign := func(city string, issued int64, size uint32) LayoutRecord {
		r, err := SignLayoutRecord(city, issued, issued+3600, size, []string{"mail-v1"}, signingKey(1))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, tc := range []struct {
		name string
		next LayoutRecord
		want error
	}{
		{"the same again", first, nil},
		{"a later one", sign("alpha", first.Issued+1, 1), nil},
		{"an earlier one", sign("alpha", first.Issued-1, 1), ErrStaleLayouts},
		{"another of the same second", sign("alpha", first.Issued, 1), ErrStaleLayouts},
		{"another city's", sign("beta", first.Issued+1, 1), ErrAddress},
	} {
		if err := first.CheckSuccessor(tc.next); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
}

// The size today's agents publish is one ParseEnvelope takes with any label.
// MaxEnvelopeSize is not: with a short label its seal is over the bound.
func TestMaxLayoutMailSizeAlwaysParses(t *testing.T) {
	wire := func(l Label, size int) []byte {
		b, err := l.bytes()
		if err != nil {
			t.Fatal(err)
		}
		return append(b, make([]byte, size-len(b))...)
	}
	short := Label{Version: Version, ID: "m", From: "a", To: "b", Sent: instant.Unix()}
	long := Label{Version: Version, ID: strings.Repeat("m", math.MaxUint16), From: strings.Repeat("a", 40), To: strings.Repeat("b", 40), Sent: instant.Unix()}
	for _, l := range []Label{short, long} {
		if _, err := ParseEnvelope(wire(l, MaxLayoutMailSize)); err != nil {
			t.Fatalf("an envelope of the published size and a %d-byte id: %v", len(l.ID), err)
		}
	}
	if _, err := ParseEnvelope(wire(short, MaxEnvelopeSize)); err == nil {
		t.Fatal("a short label now leaves room up to MaxEnvelopeSize; publish that size")
	}
}
