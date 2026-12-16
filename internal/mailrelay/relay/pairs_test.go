package relay

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (f *fixture) writePairs(text string) string {
	f.t.Helper()
	path := filepath.Join(f.cfg.KeysDir, "allowed-pairs")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func TestAllowedPairsAtOpen(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	f.addKey("gamma")
	f.writePairs("beta alpha\nbeta gamma\nalpha absent\n")
	f.open()
	for _, route := range []postRoute{{"alpha", "beta"}, {"beta", "alpha"}, {"gamma", "beta"}} {
		from, to := route.from, route.to
		statement := f.statement(to, to, 1)
		f.call(to, "PUT", "key", statement, 204)
		if got := f.call(from, "GET", "keys/"+to, nil, 200); !bytes.Equal(got, statement) {
			t.Fatalf("%s received the wrong statement for %s", from, to)
		}
		wire := f.letter(from, to, from+"-"+to)
		f.call(from, "POST", "envelopes", wire, 204)
	}
	// A common peer grants no access, and a listed name cannot supply a key.
	for _, peer := range []string{"gamma", "absent", "alpha"} {
		f.call("alpha", "GET", "keys/"+peer, nil, 403)
		f.call("alpha", "POST", "envelopes", f.letter("alpha", peer, "to-"+peer), 403)
	}
}

func TestAllowedPairsRefusalOrder(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	f.addKey("gamma")
	f.writePairs("alpha gamma\n")
	f.open()
	// An unlisted pair is refused before the store checks the label length.
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "beta", strings.Repeat("x", 129)), 403)
	// A caller cannot use its permission to submit another city's mail.
	f.call("alpha", "POST", "envelopes", f.letter("beta", "gamma", "other"), 403)
}

func TestAllowedPairsReload(t *testing.T) {
	f, reg := registryFixture(t, nil)
	f.call("beta", "PUT", "key", f.statement("beta", "beta", 1), 204)
	f.call("alpha", "GET", "keys/beta", nil, 403)
	path := f.writePairs("alpha beta\n")
	tick(t, f.server, 1)
	wire := f.letter("beta", "alpha", "listed")
	f.call("beta", "POST", "envelopes", wire, 204)
	f.checkQueue("alpha", 0, 1, wire)
	f.call("alpha", "GET", "keys/beta", nil, 200)

	// Losing a registry key closes access even with a statement on file.
	reg.reply(200, list(f.entry("alpha", "alpha")))
	tick(t, f.server, 1)
	f.call("alpha", "GET", "keys/beta", nil, 403)
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "beta", "removed"), 403)
	f.call("beta", "GET", "keys/alpha", nil, 401)
	reg.reply(200, list(f.entry("beta", "beta")))
	tick(t, f.server, 1)
	f.call("alpha", "GET", "keys/beta", nil, 200)

	// A failed registry copy must not prevent the operator closing a pair.
	reg.reply(503, "")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	tick(t, f.server, 1)
	f.call("alpha", "GET", "keys/beta", nil, 403)
	f.call("beta", "POST", "envelopes", wire, 403)
	f.call("hub", "GET", "keys/beta", nil, 200)
}

func TestAllowedPairsDuringIncompletePinScan(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	f.addKey("gamma")
	f.writePairs("alpha gamma\n")
	f.open()
	f.call("beta", "PUT", "key", f.statement("beta", "beta", 1), 204)
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "gamma", "old"), 204)

	// The first absence retains beta's pin. Apply the removal immediately,
	// but do not combine the retained key with a new pair.
	f.unpin("beta")
	f.writePairs("alpha beta\n")
	tick(t, f.server, 1)
	f.call("hub", "GET", "keys/beta", nil, 200)
	f.call("alpha", "GET", "keys/gamma", nil, 403)
	wire := f.letter("alpha", "beta", "new")
	f.call("alpha", "POST", "envelopes", wire, 403)
	f.call("alpha", "GET", "keys/beta", nil, 403)

	f.writePin("beta", publicKey(f.sign["beta"]))
	tick(t, f.server, 1)
	f.call("alpha", "GET", "keys/beta", nil, 200)
	f.call("alpha", "POST", "envelopes", wire, 204)
}

func TestAllowedPairsDuringReload(t *testing.T) {
	f, reg := registryFixture(t, nil)
	f.writePairs("alpha gamma\n")
	tick(t, f.server, 1)

	// On this tick gamma gains a pin and beta loses its registry key.
	// Neither the old pair with the new pin nor the new pair with the
	// retiring key should be usable while the registry is being read.
	f.addKey("gamma")
	f.writePairs("alpha beta\n")
	reg.set(func(w http.ResponseWriter, _ *http.Request) {
		set := f.server.trusted.Load()
		for _, peer := range []string{"gamma", "beta"} {
			if f.server.pair(set, "alpha", peer) {
				t.Errorf("alpha can reach %s during reload", peer)
			}
		}
		_, _ = io.WriteString(w, list(f.entry("alpha", "alpha")))
	})
	tick(t, f.server, 1)
	f.call("alpha", "GET", "keys/gamma", nil, 403)
	f.call("alpha", "GET", "keys/beta", nil, 403)
}

func TestAllowedPairsRequireTrustedFile(t *testing.T) {
	f := newFixture(t)
	path := f.writePairs("alpha beta\n")
	if err := os.Chmod(path, 0o602); err != nil {
		t.Fatal(err)
	}
	tick(t, f.server, 1)
	f.call("alpha", "GET", "keys/beta", nil, 403)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".old", path); err != nil {
		t.Fatal(err)
	}
	tick(t, f.server, 1)
	f.call("alpha", "GET", "keys/beta", nil, 403)
}

func TestAllowedPairsBadCopy(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	f.addKey("gamma")
	f.writePairs("alpha beta\ninvalid\n")
	f.open()
	f.call("alpha", "GET", "keys/beta", nil, 403)
	f.call("beta", "PUT", "key", f.statement("beta", "beta", 1), 204)
	f.writePairs("alpha beta\n")
	tick(t, f.server, 1)
	f.call("alpha", "GET", "keys/beta", nil, 200)
	for _, bad := range []string{"single", "a b c", "bad! id", "same same"} {
		f.writePairs("alpha gamma\n" + bad + "\n")
		start := f.logLen()
		tick(t, f.server, 1)
		oneLine(t, f.logFrom(start), "allowed pairs copy bad", "gamma", bad)
		f.call("alpha", "GET", "keys/beta", nil, 200)
		f.call("alpha", "GET", "keys/gamma", nil, 403)
	}
	f.writePairs("")
	tick(t, f.server, 1)
	f.call("alpha", "GET", "keys/beta", nil, 403)
	f.call("hub", "GET", "keys/beta", nil, 200)
	f.call("beta", "POST", "envelopes", f.letter("beta", "hub", "empty"), 204)
}
