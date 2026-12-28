package relay

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

// layouts is a record of city issued at a second, signed by signer's key.
func (f *fixture) layouts(city, signer string, issued int64) []byte {
	f.t.Helper()
	r, err := envelope.SignLayoutRecord(city, issued, issued+3600, envelope.MaxLayoutMailSize, []string{envelope.LayoutMail, "not-known-here"}, f.sign[signer])
	if err != nil {
		f.t.Fatal(err)
	}
	b, err := r.MarshalBinary()
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

// fixedClock gives the relay a clock only the test moves.
func (f *fixture) fixedClock() *time.Time {
	now := time.Now()
	f.server.now = func() time.Time { return now }
	return &now
}

func (f *fixture) reopen() {
	f.t.Helper()
	if err := f.server.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.open()
}

func TestLayoutRecordIsHandedToPeers(t *testing.T) {
	f := newFixture(t)
	now := f.fixedClock().Unix()
	f.call("hub", "GET", "layouts/alpha", nil, 404)
	wire := f.layouts("alpha", "alpha", now)
	f.call("alpha", "PUT", "layouts", wire, 204)
	if got := f.call("hub", "GET", "layouts/alpha", nil, 200); !bytes.Equal(got, wire) {
		t.Fatal("the peer did not get the record as it was signed")
	}
	// One row per city, and it survives a restart of the relay.
	later := f.layouts("alpha", "alpha", now+1)
	f.call("alpha", "PUT", "layouts", later, 204)
	f.reopen()
	if got := f.call("hub", "GET", "layouts/alpha", nil, 200); !bytes.Equal(got, later) {
		t.Fatal("the newest record did not survive a restart")
	}
	var rows int
	if err := f.server.store.db.QueryRow("SELECT count(*) FROM layout_records").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("%d rows, %v", rows, err)
	}
}

func TestLayoutRecordRefusals(t *testing.T) {
	f := newFixture(t)
	now := f.fixedClock().Unix()
	good := f.layouts("alpha", "alpha", now)
	for _, tc := range []struct {
		name string
		body []byte
		want int
	}{
		{"signed by another city", f.layouts("alpha", "beta", now), 403},
		{"another city's", f.layouts("beta", "beta", now), 403},
		{"one byte more", append(bytes.Clone(good), 0), 400},
		{"empty", nil, 400},
		{"a key statement", f.statement("alpha", "alpha", now), 400},
		{"already run out", f.layouts("alpha", "alpha", now-3600), 400},
		{"issued far ahead", f.layouts("alpha", "alpha", now+301), 400},
		{"good", good, 204},
		{"the same again", good, 204},
		{"an earlier one", f.layouts("alpha", "alpha", now-1), 409},
	} {
		if got := f.put("alpha", tc.body); got != tc.want {
			t.Errorf("a record %s: %d, want %d", tc.name, got, tc.want)
		}
	}
	// The key route takes no record.
	f.call("alpha", "PUT", "key", good, 400)
	for _, tc := range []struct {
		caller, method, route string
		want                  int
	}{
		{"beta", "GET", "layouts/alpha", 403}, // not a pair
		{"alpha", "GET", "layouts/alpha", 403},
		{"hub", "GET", "layouts/unknown", 403},
		{"hub", "GET", "layouts/", 403},
		{"hub", "GET", "layouts/beta", 404},
		{"hub", "GET", "layouts", 404},
		{"hub", "GET", "layouts/alpha?x=1", 404},
		{"alpha", "POST", "layouts", 404},
		{"alpha", "DELETE", "layouts", 404},
		{"hub", "GET", "layouts/alpha", 200},
	} {
		f.call(tc.caller, tc.method, tc.route, nil, tc.want)
	}
}

// put sends a body to the city's layout route and returns the answer's status.
func (f *fixture) put(city string, body []byte) int {
	f.t.Helper()
	path := "/v1/city/" + city + "/layouts"
	return f.request("PUT", path, body, f.token(city, "PUT", path, body)).Code
}

// The pair list opens records exactly as it opens keys.
func TestLayoutRecordFollowsThePairList(t *testing.T) {
	f := newFixture(t)
	f.call("alpha", "PUT", "layouts", f.layouts("alpha", "alpha", time.Now().Unix()), 204)
	f.call("beta", "GET", "layouts/alpha", nil, 403)
	f.writePairs("alpha beta\n")
	f.reopen()
	f.call("beta", "GET", "layouts/alpha", nil, 200)
}

func TestLayoutRoutesNeedAFreshGrant(t *testing.T) {
	f := newFixture(t)
	record := f.layouts("alpha", "alpha", time.Now().Unix())
	for _, tc := range []struct {
		city, other, method, route string
		body                       []byte
		want                       int
	}{
		{"alpha", "hub", "PUT", "layouts", record, 204},
		{"hub", "alpha", "GET", "layouts/alpha", nil, 200},
	} {
		path := "/v1/city/" + tc.city + "/" + tc.route
		for name, token := range map[string]string{
			"no grant":             "",
			"another city's grant": f.token(tc.other, tc.method, "/v1/city/"+tc.other+"/"+tc.route, tc.body),
			"another body's grant": f.token(tc.city, tc.method, path, []byte("another body")),
		} {
			if got := f.request(tc.method, path, tc.body, token).Code; got != 401 {
				t.Errorf("%s %s with %s: %d", tc.method, tc.route, name, got)
			}
		}
		grant := f.token(tc.city, tc.method, path, tc.body)
		if got := f.request(tc.method, path, tc.body, grant).Code; got != tc.want {
			t.Errorf("%s %s: %d, want %d", tc.method, tc.route, got, tc.want)
		}
		if got := f.request(tc.method, path, tc.body, grant).Code; got != 401 {
			t.Errorf("%s %s with a used grant: %d", tc.method, tc.route, got)
		}
	}
}

func TestLayoutRecordRunsOut(t *testing.T) {
	f := newFixture(t)
	now := f.fixedClock()
	f.call("alpha", "PUT", "layouts", f.layouts("alpha", "alpha", now.Unix()), 204)
	*now = now.Add(time.Hour - time.Second)
	f.call("hub", "GET", "layouts/alpha", nil, 200)
	*now = now.Add(time.Second)
	f.call("hub", "GET", "layouts/alpha", nil, 404)
}

// A city rolled back to an agent that knows no records puts its key statement
// at its start. That alone must end the record, whether the statement is the
// first, the one the relay holds or a newer one.
func TestKeyStatementEndsTheLayoutRecord(t *testing.T) {
	f := newFixture(t)
	now := time.Now().Unix()
	put := func(city string) { f.call(city, "PUT", "layouts", f.layouts(city, city, now), 204) }
	put("beta")
	for _, issued := range []int64{1, 1, 2} {
		put("alpha")
		f.call("hub", "GET", "layouts/alpha", nil, 200)
		f.call("alpha", "PUT", "key", f.statement("alpha", "alpha", issued), 204)
		f.call("hub", "GET", "layouts/alpha", nil, 404)
	}
	f.call("hub", "GET", "layouts/beta", nil, 200)
	// A statement the relay refuses changes nothing.
	put("alpha")
	f.call("alpha", "PUT", "key", f.statement("alpha", "alpha", 1), 409)
	f.call("hub", "GET", "layouts/alpha", nil, 200)
}

// An older relay that opens this store, after a rollback of the relay or
// beside a newer one, knows no records. Its statement put, spelled here as it
// runs it, ends the record all the same: otherwise a city rolled back while the
// older relay served would have its record again under the next newer one.
func TestOlderRelayEndsTheLayoutRecord(t *testing.T) {
	f := newFixture(t)
	const olderPut = "INSERT INTO statements VALUES(?,?) ON CONFLICT(city) DO UPDATE SET wire=excluded.wire"
	statement := f.statement("alpha", "alpha", 1)
	for _, put := range []string{"first", "same again"} {
		f.call("alpha", "PUT", "layouts", f.layouts("alpha", "alpha", time.Now().Unix()), 204)
		f.call("hub", "GET", "layouts/alpha", nil, 200)
		if _, err := f.server.store.db.Exec(olderPut, "alpha", statement); err != nil {
			t.Fatalf("%s: %v", put, err)
		}
		f.call("hub", "GET", "layouts/alpha", nil, 404)
	}
}

// A record under a signing key the city no longer has is none, and does not
// hold back one under the new key.
func TestLayoutRecordUnderARetiredKey(t *testing.T) {
	f := newFixture(t)
	now := f.fixedClock().Unix()
	f.call("alpha", "PUT", "layouts", f.layouts("alpha", "alpha", now+60), 204)
	f.addKey("alpha")
	tick(t, f.server, 1)
	f.call("hub", "GET", "layouts/alpha", nil, 404)
	f.call("alpha", "PUT", "layouts", f.layouts("alpha", "alpha", now), 204)
	f.call("hub", "GET", "layouts/alpha", nil, 200)
}

// A record in an encoding this relay cannot read, such as a newer relay's
// before a rollback, is none, and the next put replaces it.
func TestUnreadableLayoutRecordIsNone(t *testing.T) {
	f := newFixture(t)
	record := f.layouts("alpha", "alpha", time.Now().Unix())
	f.call("alpha", "PUT", "layouts", record, 204)
	newer := append([]byte{envelope.LayoutRecordVersion + 1}, record[1:]...)
	if _, err := f.server.store.db.Exec("UPDATE layout_records SET wire=? WHERE city=?", newer, "alpha"); err != nil {
		t.Fatal(err)
	}
	f.call("hub", "GET", "layouts/alpha", nil, 404)
	f.call("alpha", "PUT", "layouts", record, 204)
	f.call("hub", "GET", "layouts/alpha", nil, 200)
}

func TestLayoutCallsAreLogged(t *testing.T) {
	f := newFixture(t)
	start := f.logLen()
	f.call("alpha", "PUT", "layouts", f.layouts("alpha", "alpha", time.Now().Unix()), 204)
	f.call("hub", "GET", "layouts/alpha", nil, 200)
	for _, want := range []string{"caller=alpha call=publish-layouts status=204", "caller=hub call=layouts status=200"} {
		if text := f.logFrom(start); !strings.Contains(text, want) {
			t.Errorf("no %q in %q", want, text)
		}
	}
}
