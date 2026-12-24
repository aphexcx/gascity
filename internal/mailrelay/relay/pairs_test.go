package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// A listed pair stays open while a reload changes one of its keys, and the
// key changes in one step. While the reload reads the registry the keys in
// force pass: gamma's old key signs in and its new key does not. After the
// reload gamma's new key signs in and its old key is refused.
func TestAllowedPairsOpenWhileAKeyChanges(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	f.addKey("gamma")
	reg := newStandIn(t)
	reg.reply(200, list(f.entry("beta", "beta")))
	f.cfg.RegistryURL = registryAddress
	f.cfg.RegistryTransport = reg
	f.writePairs("beta gamma\n")
	f.open()
	f.call("beta", "POST", "envelopes", f.letter("beta", "gamma", "before"), 204)

	// gamma's pin is rotated; beta's is untouched.
	oldKey := f.sign["gamma"]
	f.addKey("gamma")
	newKey := f.sign["gamma"]
	type post struct {
		name, path string
		wire       []byte
		tok        string
		want       int
	}
	// postAs prepares from's post to to, signed with key, and the answer
	// it should get.
	postAs := func(key ed25519.PrivateKey, from, to, name string, want int) post {
		saved := f.sign[from]
		f.sign[from] = key
		defer func() { f.sign[from] = saved }()
		path := "/v1/city/" + from + "/envelopes"
		wire := f.letter(from, to, name)
		return post{name: name, path: path, wire: wire, tok: f.token(from, "POST", path, wire), want: want}
	}
	send := func(posts []post) []int {
		codes := make([]int, len(posts))
		for i, p := range posts {
			codes[i] = f.request("POST", p.path, p.wire, p.tok).Code
		}
		return codes
	}
	check := func(when string, posts []post, codes []int) {
		t.Helper()
		for i, p := range posts {
			if codes[i] != p.want {
				t.Errorf("%s, %s: got %d, want %d", when, p.name, codes[i], p.want)
			}
		}
	}

	during := []post{
		postAs(f.sign["beta"], "beta", "gamma", "beta to gamma", 204),
		postAs(oldKey, "gamma", "beta", "gamma's old key", 204),
		postAs(newKey, "gamma", "beta", "gamma's new key", 401),
	}
	answers := make(chan []int, 1)
	reg.set(func(w http.ResponseWriter, _ *http.Request) {
		answers <- send(during)
		_, _ = io.WriteString(w, list(f.entry("beta", "beta")))
	})
	tick(t, f.server, 1)
	check("while the reload read the registry", during, <-answers)

	after := []post{
		postAs(f.sign["beta"], "beta", "gamma", "beta to gamma after", 204),
		postAs(newKey, "gamma", "beta", "gamma's new key after", 204),
		postAs(oldKey, "gamma", "beta", "gamma's old key after", 401),
	}
	check("after the reload", after, send(after))
}

// A pair listed while one of its cities holds no key cannot pass, so the pair
// line counts it held, not added. When that city gains a pin on a reload
// whose registry copy fails, the pair stays held: the other city's registry
// key is only retained, not confirmed. It opens on the next whole reload,
// and the line counts it removed and held again when a key goes.
func TestAllowedPairsHoldAPairListedAheadOfItsKey(t *testing.T) {
	f, reg := registryFixture(t, nil)
	f.addKey("gamma")
	f.unpin("gamma")
	f.writePairs("beta gamma\n")
	logLines(t, f.tickLog(), "registry copy good entries=1 pinned=0 added=0 removed=0 changed=0",
		"allowed pairs copy good listed=1 added=0 removed=0 held=1")

	reg.reply(503, "")
	f.writePin("gamma", publicKey(f.sign["gamma"]))
	logLines(t, f.tickLog(), `registry copy bad entries=0 kept=1 reason="status 503"`)
	f.call("beta", "POST", "envelopes", f.letter("beta", "gamma", "held"), 403)
	f.call("hub", "POST", "envelopes", f.letter("hub", "gamma", "pinned"), 204)

	reg.reply(200, list(f.entry("beta", "beta")))
	logLines(t, f.tickLog(), "registry copy good entries=1 pinned=0 added=0 removed=0 changed=0",
		"allowed pairs copy good listed=1 added=1 removed=0 held=0")
	f.call("beta", "POST", "envelopes", f.letter("beta", "gamma", "open"), 204)

	reg.reply(200, list(f.entry("alpha", "alpha")))
	logLines(t, f.tickLog(), "registry copy good entries=1 pinned=1 added=0 removed=1 changed=0",
		"allowed pairs copy good listed=1 added=0 removed=1 held=1")
	f.call("gamma", "POST", "envelopes", f.letter("gamma", "beta", "gone"), 403)
}

// A bad copy changes nothing in force: it never opens a pair that is held,
// whatever holds it, also on a reload whose reads are whole and whose keys
// would let the pair pass. Only a good copy read on a whole reload opens it.
func TestAllowedPairsBadCopyOpensNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		// hold opens a relay where alpha beta is listed and held, and returns
		// what makes the next reload whole with both cities holding a key.
		hold func(t *testing.T) (*fixture, func())
	}{
		{"held by a pin scan that is not whole", func(t *testing.T) (*fixture, func()) {
			f := relayFixture(t, "hub", "alpha", "beta")
			f.addKey("gamma")
			f.open()
			f.unpin("gamma")
			f.writePairs("alpha beta\n")
			logLines(t, f.tickLog(), notWhole("1 pinned key files missing since the last good read"),
				"allowed pairs copy good listed=1 added=0 removed=0 held=1")
			// The next scan confirms gamma's absence, so it is whole.
			return f, func() {}
		}},
		{"held by a failed registry copy", func(t *testing.T) (*fixture, func()) {
			f, reg := registryFixture(t, nil)
			reg.reply(503, "")
			f.writePairs("alpha beta\n")
			logLines(t, f.tickLog(), `registry copy bad entries=0 kept=1 reason="status 503"`,
				"allowed pairs copy good listed=1 added=0 removed=0 held=1")
			return f, func() { reg.reply(200, list(f.entry("beta", "beta"))) }
		}},
		{"held for a city with no key", func(t *testing.T) (*fixture, func()) {
			f := relayFixture(t, "hub", "alpha")
			f.open()
			f.writePairs("alpha beta\n")
			oneLine(t, f.tickLog(), "allowed pairs copy good listed=1 added=0 removed=0 held=1")
			return f, func() { f.writePin("beta", publicKey(f.sign["beta"])) }
		}},
		{"held since a city lost its key", func(t *testing.T) (*fixture, func()) {
			f, reg := registryFixture(t, nil)
			f.writePairs("alpha beta\n")
			tick(t, f.server, 1)
			f.call("alpha", "POST", "envelopes", f.letter("alpha", "beta", "open"), 204)
			reg.reply(200, list(f.entry("alpha", "alpha")))
			logLines(t, f.tickLog(), "registry copy good entries=1 pinned=1 added=0 removed=1 changed=0",
				"allowed pairs copy good listed=1 added=0 removed=1 held=1")
			return f, func() { reg.reply(200, list(f.entry("beta", "beta"))) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, whole := tc.hold(t)
			f.call("alpha", "POST", "envelopes", f.letter("alpha", "beta", "held"), 403)

			whole()
			f.writePairs("invalid\n")
			oneLine(t, pairsLine(t, f.tickLog())+"\n", `allowed pairs copy bad kept=0 reason="line 1: want two city ids"`)
			f.call("alpha", "POST", "envelopes", f.letter("alpha", "beta", "bad-copy"), 403)
			f.call("alpha", "GET", "keys/beta", nil, 403)

			f.writePairs("alpha beta\n")
			oneLine(t, pairsLine(t, f.tickLog())+"\n", "allowed pairs copy good listed=1 added=1 removed=0 held=0")
			f.call("alpha", "POST", "envelopes", f.letter("alpha", "beta", "good-copy"), 204)
		})
	}
}

// logCheck is a log destination that hands each line to check as it is written.
type logCheck func(line string)

func (c logCheck) Write(p []byte) (int, error) {
	c(string(p))
	return len(p), nil
}

// Each line a reload logs about a copy is written after the trust set it
// reports is in force: a log write that stalls never shows a key or a pair
// removed while it still passes, or added while it does not.
func TestReloadLogsAfterPublishing(t *testing.T) {
	f := relayFixture(t, "hub", "alpha")
	reg := newStandIn(t)
	reg.reply(200, list(f.entry("beta", "beta")))
	f.cfg.RegistryURL = registryAddress
	f.cfg.RegistryTransport = reg
	f.writePairs("alpha beta\n")
	var checked int
	s, err := Open(f.cfg, logCheck(func(line string) {
		if f.server == nil {
			return // Open's lines; Open publishes before it returns.
		}
		set := f.server.trusted.Load()
		inForce := map[string]bool{
			"registry": set.keys["beta"] != nil,
			"allowed":  set.pairs[unorderedPair("alpha", "beta")],
		}
		for source, present := range inForce {
			if !strings.Contains(line, source) {
				continue
			}
			checked++
			if (strings.Contains(line, " added=1") && !present) || (strings.Contains(line, " removed=1") && present) {
				t.Errorf("logged before the set it reports was in force: %q", line)
			}
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	f.server = s
	reg.reply(200, list(f.entry("alpha", "alpha")))
	tick(t, f.server, 1)
	reg.reply(200, list(f.entry("beta", "beta")))
	tick(t, f.server, 1)
	if checked != 4 {
		t.Fatalf("checked %d registry and pair lines, want 4", checked)
	}
}

// A reload's failure lines also wait for the set they report: on the reload
// that confirms gamma's pin is gone, the line of a pin scan that is not whole,
// or of a failed registry copy, is written only once gamma's key no longer
// signs in.
func TestReloadFailureLinesLogAfterPublishing(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		// fail makes the reload that confirms gamma's removal fail as named.
		fail func(f *fixture, reg *standIn)
	}{
		{"a pin scan that is not whole", "trusted key reload failed", func(f *fixture, _ *standIn) { f.unpin("delta") }},
		{"a failed registry copy", "registry copy bad", func(_ *fixture, reg *standIn) { reg.reply(503, "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := relayFixture(t, "hub", "alpha")
			f.addKey("gamma")
			f.addKey("delta")
			reg := newStandIn(t)
			reg.reply(200, list(f.entry("beta", "beta")))
			f.cfg.RegistryURL = registryAddress
			f.cfg.RegistryTransport = reg
			// confirming and checked are written by the test goroutine only
			// between reloads, and read by the reload's goroutine.
			confirming, checked := false, 0
			s, err := Open(f.cfg, logCheck(func(line string) {
				if !confirming || !strings.Contains(line, tc.line) {
					return
				}
				checked++
				if f.server.trusted.Load().keys["gamma"] != nil {
					t.Errorf("logged while gamma's removed key still signs in: %q", line)
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			f.server = s
			f.unpin("gamma")
			tick(t, f.server, 1)
			if f.server.trusted.Load().keys["gamma"] == nil {
				t.Fatal("gamma's first absence removed its key")
			}

			tc.fail(f, reg)
			confirming = true
			tick(t, f.server, 1)
			if f.server.trusted.Load().keys["gamma"] != nil {
				t.Fatal("the second absence kept gamma's key")
			}
			if checked != 1 {
				t.Fatalf("checked %d %q lines, want 1", checked, tc.line)
			}
		})
	}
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

// keyMove is how one city's keys change across one reload: its pin and its
// registry row before and after, each 0 for none or the number of its key.
type keyMove struct {
	name                 string
	pinBefore, regBefore int
	pinAfter, regAfter   int
}

var keyMoves = []keyMove{
	{"pin kept", 1, 0, 1, 0},
	{"registry kept", 0, 1, 0, 1},
	{"pin added", 0, 0, 1, 0},
	{"pin rotated", 1, 0, 2, 0},
	{"pin removed", 1, 0, 0, 0},
	{"pin over registry", 0, 1, 2, 1},
	{"registry added", 0, 0, 0, 1},
	{"registry removed", 0, 1, 0, 0},
	{"registry rotated", 0, 1, 0, 2},
}

// TestAllowedPairsReloadWindows samples every trust set two reloads publish,
// for each way the two cities of a pair can change keys while the pair stays
// listed, is added or is removed, with the registry copy good or failing on
// the first reload, and the list good or a bad copy on the second. The second
// reload confirms a pin's removal, which the first only sees as a first
// absence. On each reload:
//   - a pair that passes in a sample passes, on the same two keys, in the set
//     before the reload or in the set after it;
//   - a pair that passes both before and after the reload passes in every
//     sample that holds, for its two cities, the keys of the set before or
//     the keys of the set after;
//   - on a reload whose reads are not whole, or whose list copy is bad, no
//     pair the list governs passes in a sample unless it passed before the
//     reload;
//   - on a reload whose list copy is bad, a pair that passed before the
//     reload passes in every sample in which its two cities hold a key, a
//     rotated key included: a bad copy closes nothing.
func TestAllowedPairsReloadWindows(t *testing.T) {
	type variant struct {
		name string
		on   bool
	}
	for _, change := range []struct{ name, before, after string }{
		{"pair kept", "beta gamma\n", "beta gamma\n"},
		{"pair added", "", "beta gamma\n"},
		{"pair removed", "beta gamma\n", ""},
	} {
		for _, registry := range []variant{{"registry good", false}, {"registry failing", true}} {
			for _, spoil := range []variant{{"list good", false}, {"list bad on reload 2", true}} {
				for _, beta := range keyMoves {
					for _, gamma := range keyMoves {
						t.Run(change.name+"/"+registry.name+"/"+spoil.name+"/beta "+beta.name+"/gamma "+gamma.name, func(t *testing.T) {
							t.Parallel()
							checkReloadSnapshots(t, change.before, change.after, map[string]keyMove{"beta": beta, "gamma": gamma}, registry.on, spoil.on)
						})
					}
				}
			}
		}
	}
}

// checkReloadSnapshots moves the keys and the list from their state before to
// their state after, then runs two reloads and checks every trust set each
// publishes. With registryFails the first reload's registry copy fails; with
// spoilSecond the second reload reads a bad copy of the list.
func checkReloadSnapshots(t *testing.T, pairsBefore, pairsAfter string, moves map[string]keyMove, registryFails, spoilSecond bool) {
	f := relayFixture(t, "hub", "alpha")
	newKey := func() string {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(pub)
	}
	keys := make(map[string][3]string)
	for city := range moves {
		keys[city] = [3]string{"", newKey(), newKey()}
	}
	// delta keeps every registry copy from being empty.
	delta := newKey()
	reg := newStandIn(t)
	f.cfg.RegistryURL = registryAddress
	f.cfg.RegistryTransport = reg
	// apply writes the pins and the list of before or after, and returns the
	// registry's list for that state.
	apply := func(after bool, pairs string) string {
		rows := []string{row("delta", delta)}
		for city, move := range moves {
			pin, listed := move.pinBefore, move.regBefore
			if after {
				pin, listed = move.pinAfter, move.regAfter
			}
			if pin == 0 {
				if err := os.Remove(filepath.Join(f.cfg.KeysDir, city+".pub")); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			} else {
				f.writePin(city, keys[city][pin])
			}
			if listed != 0 {
				rows = append(rows, row(city, keys[city][listed]))
			}
		}
		f.writePairs("alpha beta\nalpha gamma\n" + pairs)
		return list(rows...)
	}
	reg.reply(200, apply(false, pairsBefore))
	f.open()
	tick(t, f.server, 1)

	registryAfter := apply(true, pairsAfter)
	for reload := 1; reload <= 2; reload++ {
		// The first reload sees a removed pin's first absence, so its pin
		// scan is not whole; the second confirms the removal.
		whole := true
		if reload == 1 {
			for _, move := range moves {
				if move.pinBefore != 0 && move.pinAfter == 0 {
					whole = false
				}
			}
		}
		if reload == 1 && registryFails {
			reg.reply(503, "")
			whole = false
		} else {
			reg.reply(200, registryAfter)
		}
		badCopy := reload == 2 && spoilSecond
		if badCopy {
			f.writePairs("invalid\n")
		}
		checkSnapshots(t, f.server, reload, whole, badCopy)
	}
}

// checkSnapshots runs one reload of s and checks every trust set it publishes
// against the sets in force before and after it. whole says whether the
// reload's pin scan and registry copy are both whole; badCopy, whether it
// reads a bad copy of the list.
func checkSnapshots(t *testing.T, s *Server, reload int, whole, badCopy bool) {
	t.Helper()
	var mu sync.Mutex
	var samples []*trust
	s.published = func(set *trust) {
		mu.Lock()
		defer mu.Unlock()
		samples = append(samples, set)
	}
	before := s.trusted.Load()
	tick(t, s, 1)
	after := s.trusted.Load()
	s.published = nil

	sameKeys := func(set, sample *trust, a, b string) bool {
		return bytes.Equal(set.keys[a], sample.keys[a]) && bytes.Equal(set.keys[b], sample.keys[b])
	}
	cities := []string{"hub", "alpha", "beta", "gamma", "delta"}
	mu.Lock()
	defer mu.Unlock()
	if len(samples) == 0 {
		t.Fatalf("reload %d published no trust set", reload)
	}
	for i, sample := range samples {
		for _, a := range cities {
			for _, b := range cities {
				passes, passedBefore, passesAfter := s.pair(sample, a, b), s.pair(before, a, b), s.pair(after, a, b)
				onBefore, onAfter := sameKeys(before, sample, a, b), sameKeys(after, sample, a, b)
				asBefore, asAfter := passedBefore && onBefore, passesAfter && onAfter
				if passes && !asBefore && !asAfter {
					t.Errorf("reload %d, snapshot %d of %d: %s reaches %s on keys that pass together in neither the set before the reload nor the set after it", reload, i+1, len(samples), a, b)
				}
				if !passes && passedBefore && passesAfter && (onBefore || onAfter) {
					t.Errorf("reload %d, snapshot %d of %d: %s is withheld from %s, which passes before and after the reload, on the keys of one of those sets", reload, i+1, len(samples), a, b)
				}
				if !passes && badCopy && passedBefore && sample.keys[a] != nil && sample.keys[b] != nil {
					t.Errorf("reload %d, snapshot %d of %d: %s is withheld from %s after a bad copy of the list, though it passed before the reload and both still hold a key", reload, i+1, len(samples), a, b)
				}
				opened := passes && a != s.config.Hub && b != s.config.Hub && !passedBefore
				if opened && !whole {
					t.Errorf("reload %d, snapshot %d of %d: %s reaches %s after a reload whose reads were not whole, and did not before it", reload, i+1, len(samples), a, b)
				}
				if opened && badCopy {
					t.Errorf("reload %d, snapshot %d of %d: %s reaches %s after a reload that read a bad copy of the list, and did not before it", reload, i+1, len(samples), a, b)
				}
			}
		}
	}
}

// logLines fails unless text is exactly len(want) lines and line i holds
// want[i].
func logLines(t *testing.T, text string, want ...string) {
	t.Helper()
	got := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if text == "" || !strings.HasSuffix(text, "\n") || len(got) != len(want) {
		t.Fatalf("want %d log lines holding %q, got %q", len(want), want, text)
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Fatalf("log line %d: want %q, got %q", i+1, want[i], got[i])
		}
	}
}

// pairsLine returns the one log line of text about the pair list.
func pairsLine(t *testing.T, text string) string {
	t.Helper()
	var found []string
	for line := range strings.SplitSeq(text, "\n") {
		if strings.Contains(line, "allowed pairs") {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one pair-list line, got %q", text)
	}
	return found[0]
}

// The list logs one line for each copy that opens, closes or holds a pair,
// and one when the file goes missing or empty, with counts only. A copy that
// changes nothing logs nothing, and a relay with no list logs nothing at start.
func TestAllowedPairsLogEachChange(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	f.addKey("gamma")
	f.open()
	if log := f.logFrom(0); strings.Contains(log, "allowed pairs") {
		t.Fatalf("a relay with no list logged a pair line at start: %q", log)
	}
	for _, step := range []struct{ name, list, want string }{
		{"first pair", "alpha beta\n", "allowed pairs copy good listed=1 added=1 removed=0 held=0"},
		{"same pair reversed", "beta alpha\n", ""},
		{"second pair", "alpha beta\nalpha gamma\n", "allowed pairs copy good listed=2 added=1 removed=0 held=0"},
		{"one closed", "alpha gamma\n", "allowed pairs copy good listed=1 added=0 removed=1 held=0"},
		{"file removed", "-", `allowed pairs copy none file="missing" removed=1`},
		{"still missing", "-", ""},
		{"file empty", "", `allowed pairs copy none file="empty" removed=0`},
		{"blank lines only", "\n\n", ""},
		{"listed again", "gamma alpha\n", "allowed pairs copy good listed=1 added=1 removed=0 held=0"},
		{"emptied", "\n", `allowed pairs copy none file="empty" removed=1`},
	} {
		if step.list == "-" {
			if err := os.Remove(filepath.Join(f.cfg.KeysDir, "allowed-pairs")); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		} else {
			f.writePairs(step.list)
		}
		line := f.tickLog()
		if step.want == "" {
			if line != "" {
				t.Fatalf("%s: logged %q, want nothing", step.name, line)
			}
			continue
		}
		oneLine(t, line, step.want, "alpha", "beta", "gamma")
	}
}

// A new pair waits while the pin scan is not whole, also for a fault in an
// unrelated city's pin, and the pair line counts it as held until it opens.
func TestAllowedPairsLogHeldPairs(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	f.addKey("gamma")
	f.addKey("delta")
	f.writePairs("alpha beta\n")
	f.open()
	oneLine(t, f.logFrom(0), "allowed pairs copy good listed=1 added=1 removed=0 held=0")
	f.call("gamma", "PUT", "key", f.statement("gamma", "gamma", 1), 204)

	f.unpin("delta")
	f.writePairs("alpha beta\nalpha gamma\n")
	logLines(t, f.tickLog(), notWhole("1 pinned key files missing since the last good read"),
		"allowed pairs copy good listed=2 added=0 removed=0 held=1")
	f.call("alpha", "GET", "keys/gamma", nil, 403)

	// The absence is confirmed, so the scan is whole and the pair opens.
	logLines(t, f.tickLog(), "allowed pairs copy good listed=2 added=1 removed=0 held=0")
	f.call("alpha", "GET", "keys/gamma", nil, 200)
}

// A pin scan that is whole does not open a new pair while the registry copy
// of the same reload is bad: the relay cannot tell whether the registry
// dropped one of the pair's cities.
func TestAllowedPairsHeldOnBadRegistryCopy(t *testing.T) {
	f, reg := registryFixture(t, nil)
	f.call("beta", "PUT", "key", f.statement("beta", "beta", 1), 204)
	reg.reply(503, "")
	f.writePairs("alpha beta\n")
	logLines(t, f.tickLog(), `registry copy bad entries=0 kept=1 reason="status 503"`,
		"allowed pairs copy good listed=1 added=0 removed=0 held=1")
	f.call("alpha", "GET", "keys/beta", nil, 403)
	f.call("beta", "POST", "envelopes", f.letter("beta", "alpha", "held"), 403)

	reg.reply(200, list(f.entry("beta", "beta")))
	logLines(t, f.tickLog(), "registry copy good entries=1 pinned=0 added=0 removed=0 changed=0",
		"allowed pairs copy good listed=1 added=1 removed=0 held=0")
	f.call("alpha", "GET", "keys/beta", nil, 200)
	f.call("beta", "POST", "envelopes", f.letter("beta", "alpha", "open"), 204)
}

// Each kind of bad copy keeps the pairs in force and logs one line that names
// its reason and nothing of the file.
func TestAllowedPairsBadCopyReasons(t *testing.T) {
	big := strings.Repeat("alpha beta\n", 5957) + strings.Repeat("\n", 10)
	for _, tc := range []struct {
		name, reason string
		spoil        func(f *fixture, path string) error
	}{
		{"one id", "line 2: want two city ids", writeList("alpha beta\nalpha\n")},
		{"three ids", "line 1: want two city ids", writeList("alpha beta gamma\n")},
		{"a comment after a pair", "line 1: want two city ids", writeList("alpha beta # opened\n")},
		{"an uppercase id", "line 1: invalid city id", writeList("Alpha beta\n")},
		{"a byte order mark", "line 1: invalid city id", writeList("\ufeffalpha beta\n")},
		{"a self pair", "line 3: a city paired with itself", writeList("alpha beta\n\ngamma gamma\n")},
		{"world-writable", "world-writable file", func(_ *fixture, path string) error { return os.Chmod(path, 0o602) }},
		{"a relative link", "file is a link", func(_ *fixture, path string) error {
			if err := os.Rename(path, path+".real"); err != nil {
				return err
			}
			return os.Symlink(filepath.Base(path)+".real", path)
		}},
		{"a directory", "not a regular file", func(_ *fixture, path string) error {
			if err := os.Remove(path); err != nil {
				return err
			}
			return os.Mkdir(path, 0o700)
		}},
		{"over the size cap", "file larger than 65536 bytes", writeList(big + "\n")},
		{"the keys folder missing", "directory missing", func(f *fixture, _ string) error {
			return os.Rename(f.cfg.KeysDir, f.cfg.KeysDir+".moved")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := relayFixture(t, "hub", "alpha", "beta")
			f.addKey("gamma")
			path := f.writePairs("alpha beta\n")
			f.open()
			f.call("beta", "PUT", "key", f.statement("beta", "beta", 1), 204)
			if err := tc.spoil(f, path); err != nil {
				t.Fatal(err)
			}
			line := pairsLine(t, f.tickLog())
			oneLine(t, line+"\n", `allowed pairs copy bad kept=1 reason="`+tc.reason+`"`, "alpha", "beta", "gamma", "#")
			f.call("alpha", "GET", "keys/beta", nil, 200)
			f.call("alpha", "GET", "keys/gamma", nil, 403)
		})
	}
}

func writeList(text string) func(*fixture, string) error {
	return func(_ *fixture, path string) error { return os.WriteFile(path, []byte(text), 0o600) }
}

// A list at the size cap is read; one byte more is a bad copy.
func TestAllowedPairsSizeCap(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	at := strings.Repeat("alpha beta\n", 5957) + strings.Repeat("\n", 9)
	if len(at) != 64<<10 {
		t.Fatalf("the list at the cap is %d bytes", len(at))
	}
	f.writePairs(at)
	f.open()
	f.call("beta", "PUT", "key", f.statement("beta", "beta", 1), 204)
	f.call("alpha", "GET", "keys/beta", nil, 200)
	f.writePairs(at + "\n")
	line := f.tickLog()
	oneLine(t, line, `allowed pairs copy bad kept=1 reason="file larger than 65536 bytes"`)
	f.writePairs("")
	tick(t, f.server, 1)
	f.writePairs(at + "\n")
	tick(t, f.server, 1)
	f.call("alpha", "GET", "keys/beta", nil, 403)
}

// Lines that start with # are comments, as in the pin files.
func TestAllowedPairsCommentLines(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	f.writePairs("# opened on the operator's word\nalpha beta\n  # an indented comment\n")
	f.open()
	f.call("beta", "PUT", "key", f.statement("beta", "beta", 1), 204)
	f.call("alpha", "GET", "keys/beta", nil, 200)
}

// The list can live in its own file outside the keys directory. Then a file
// of that name in the keys directory is not read, and a missing directory
// of the list's own path is a bad copy.
func TestAllowedPairsOwnPath(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	f.addKey("gamma")
	volume := t.TempDir()
	f.cfg.AllowedPairs = filepath.Join(volume, "pairs")
	if err := os.WriteFile(f.cfg.AllowedPairs, []byte("alpha beta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.writePairs("alpha gamma\n")
	f.open()
	for _, city := range []string{"beta", "gamma"} {
		f.call(city, "PUT", "key", f.statement(city, city, 1), 204)
	}
	f.call("alpha", "GET", "keys/beta", nil, 200)
	f.call("alpha", "GET", "keys/gamma", nil, 403)

	if err := os.WriteFile(f.cfg.AllowedPairs+".new", []byte("alpha gamma\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.cfg.AllowedPairs+".new", f.cfg.AllowedPairs); err != nil {
		t.Fatal(err)
	}
	oneLine(t, f.tickLog(), "allowed pairs copy good listed=1 added=1 removed=1 held=0")
	f.call("alpha", "GET", "keys/beta", nil, 403)
	f.call("alpha", "GET", "keys/gamma", nil, 200)

	if err := os.Rename(volume, volume+".gone"); err != nil {
		t.Fatal(err)
	}
	oneLine(t, f.tickLog(), `allowed pairs copy bad kept=1 reason="directory missing"`)
	f.call("alpha", "GET", "keys/gamma", nil, 200)
}

// The list is read from the folder the system resolves its path to, as the
// pins are, also when the path names a folder link and then "..": cleaning
// the string first names another folder. A path that ends in a separator
// names no file, so it is a bad copy and not a file inside that folder.
func TestAllowedPairsPathResolvedByTheSystem(t *testing.T) {
	// linked makes root/releases/v2/bin and a folder link root/current to it.
	// The path root/current/../x resolves to root/releases/v2/x; cleaned as
	// a string it names root/x.
	linked := func(t *testing.T) (root, release string) {
		t.Helper()
		root = t.TempDir()
		release = filepath.Join(root, "releases", "v2")
		if err := os.MkdirAll(filepath.Join(release, "bin"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("releases", "v2", "bin"), filepath.Join(root, "current")); err != nil {
			t.Fatal(err)
		}
		return root, release
	}
	write := func(t *testing.T, path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// reaches checks, at Open and after a reload, that alpha's mail passes
	// to each city of open and is refused to each city of shut.
	reaches := func(f *fixture, open, shut []string) {
		f.t.Helper()
		for _, round := range []string{"open", "reload"} {
			if round == "reload" {
				tick(f.t, f.server, 1)
			}
			for _, peer := range open {
				f.call("alpha", "POST", "envelopes", f.letter("alpha", peer, round+"-"+peer), 204)
			}
			for _, peer := range shut {
				f.call("alpha", "POST", "envelopes", f.letter("alpha", peer, round+"-"+peer), 403)
			}
		}
	}

	t.Run("keys directory through a link and ..", func(t *testing.T) {
		f := relayFixture(t, "hub", "alpha", "beta")
		f.addKey("gamma")
		f.writePairs("alpha gamma\n")
		root, release := linked(t)
		if err := os.Rename(f.cfg.KeysDir, filepath.Join(release, "keys")); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(root, "keys", "allowed-pairs"), "alpha beta\n")
		f.cfg.KeysDir = filepath.Join(root, "current") + "/../keys"
		f.open()
		reaches(f, []string{"gamma"}, []string{"beta"})
	})

	t.Run("own path through a link and ..", func(t *testing.T) {
		f := relayFixture(t, "hub", "alpha", "beta")
		f.addKey("gamma")
		root, release := linked(t)
		write(t, filepath.Join(release, "pairs"), "alpha gamma\n")
		write(t, filepath.Join(root, "pairs"), "alpha beta\n")
		f.cfg.AllowedPairs = filepath.Join(root, "current") + "/../pairs"
		f.open()
		reaches(f, []string{"gamma"}, []string{"beta"})
	})

	t.Run("own path ending in a separator", func(t *testing.T) {
		f := relayFixture(t, "hub", "alpha", "beta")
		folder := filepath.Join(t.TempDir(), "pairs")
		write(t, filepath.Join(folder, "pairs"), "alpha beta\n")
		f.cfg.AllowedPairs = folder + "/"
		f.open()
		const bad = `allowed pairs copy bad kept=0 reason="path names no file"`
		oneLine(t, pairsLine(t, f.logFrom(0))+"\n", bad)
		oneLine(t, pairsLine(t, f.tickLog())+"\n", bad)
		f.call("alpha", "POST", "envelopes", f.letter("alpha", "beta", "after"), 403)
	})
}

// A pair opens only when the list read just before the pin scan and the list
// read just after it both name it, and the keys directory's own list is also
// read after the pin scan from the directory the pins came from. So when the
// keys directory changes while the relay reads the registry, or its link is
// switched away before the pin scan and back after it, no pair passes on a
// pin from one state of the directory and a list line from another: a pair
// that neither state permits stays refused, at Open and on a reload.
func TestAllowedPairsListMatchesThePinScan(t *testing.T) {
	// release writes a keys directory with a pin for each city and the list
	// text, or no list for "-".
	release := func(f *fixture, dir, text string, cities ...string) {
		f.t.Helper()
		if err := os.Mkdir(dir, 0o700); err != nil {
			f.t.Fatal(err)
		}
		for _, city := range cities {
			if err := os.WriteFile(filepath.Join(dir, city+".pub"), []byte(publicKey(f.sign[city])), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}
		if text != "-" {
			if err := os.WriteFile(filepath.Join(dir, "allowed-pairs"), []byte(text), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	// relink points the folder link at target, and rewrite replaces the file
	// at path with text, each in one rename, as an operator's deploy would.
	// They run inside a registry read, off the test goroutine, so they report
	// with Error.
	relink := func(t *testing.T, link, target string) {
		if err := os.Symlink(target, link+".next"); err != nil {
			t.Error(err)
			return
		}
		if err := os.Rename(link+".next", link); err != nil {
			t.Error(err)
		}
	}
	rewrite := func(t *testing.T, path, text string) {
		if err := os.WriteFile(path+".next", []byte(text), 0o600); err != nil {
			t.Error(err)
			return
		}
		if err := os.Rename(path+".next", path); err != nil {
			t.Error(err)
		}
	}
	// refused checks that beta can neither post to alpha nor read alpha's key.
	refused := func(f *fixture, when string) {
		f.t.Helper()
		post, key := "/v1/city/beta/envelopes", "/v1/city/beta/keys/alpha"
		wire := f.letter("beta", "alpha", when)
		for name, code := range map[string]int{
			"post":     f.request("POST", post, wire, f.token("beta", "POST", post, wire)).Code,
			"key read": f.request("GET", key, nil, f.token("beta", "GET", key, nil)).Code,
		} {
			if code != http.StatusUnauthorized && code != http.StatusForbidden {
				f.t.Errorf("%s: beta's %s for alpha got %d, want 401 or 403", when, name, code)
			}
		}
	}
	// withRegistry sets f to copy a stand-in registry that lists alpha.
	withRegistry := func(f *fixture) *standIn {
		reg := newStandIn(f.t)
		reg.reply(200, list(f.entry("alpha", "alpha")))
		f.cfg.RegistryURL = registryAddress
		f.cfg.RegistryTransport = reg
		return reg
	}

	t.Run("keys directory link switched during a reload's registry read", func(t *testing.T) {
		f := relayFixture(t, "hub", "alpha")
		root := t.TempDir()
		one, two, link := filepath.Join(root, "one"), filepath.Join(root, "two"), filepath.Join(root, "current")
		// The first release lists alpha beta while beta has no pin; the
		// second pins beta and drops the pair.
		release(f, one, "alpha beta\n", "hub", "alpha")
		release(f, two, "-", "hub", "alpha", "beta")
		if err := os.Symlink(one, link); err != nil {
			t.Fatal(err)
		}
		f.cfg.KeysDir = link
		reg := withRegistry(f)
		f.open()
		f.call("alpha", "PUT", "key", f.statement("alpha", "alpha", 1), 204)
		refused(f, "before the switch")

		reg.set(func(w http.ResponseWriter, _ *http.Request) {
			relink(t, link, two)
			_, _ = io.WriteString(w, list(f.entry("alpha", "alpha")))
		})
		logged := f.tickLog()
		refused(f, "after the switch")
		oneLine(t, pairsLine(t, logged)+"\n", `allowed pairs copy none file="missing" removed=0`)
		f.call("beta", "POST", "envelopes", f.letter("beta", "hub", "pinned"), 204)
	})

	t.Run("own list emptied, then a pin written, during a reload's registry read", func(t *testing.T) {
		f := relayFixture(t, "hub", "alpha")
		f.cfg.AllowedPairs = filepath.Join(t.TempDir(), "pairs")
		if err := os.WriteFile(f.cfg.AllowedPairs, []byte("alpha beta\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		reg := withRegistry(f)
		f.open()
		f.call("alpha", "PUT", "key", f.statement("alpha", "alpha", 1), 204)
		refused(f, "before the change")

		reg.set(func(w http.ResponseWriter, _ *http.Request) {
			rewrite(t, f.cfg.AllowedPairs, "")
			if err := os.WriteFile(filepath.Join(f.cfg.KeysDir, "beta.pub"), []byte(publicKey(f.sign["beta"])), 0o600); err != nil {
				t.Error(err)
			}
			_, _ = io.WriteString(w, list(f.entry("alpha", "alpha")))
		})
		logged := f.tickLog()
		refused(f, "after the change")
		oneLine(t, pairsLine(t, logged)+"\n", `allowed pairs copy none file="empty" removed=0`)
		f.call("beta", "POST", "envelopes", f.letter("beta", "hub", "pinned"), 204)
	})

	t.Run("keys directory link switched during Open's registry read", func(t *testing.T) {
		f := relayFixture(t, "hub", "alpha")
		root := t.TempDir()
		one, two, link := filepath.Join(root, "one"), filepath.Join(root, "two"), filepath.Join(root, "current")
		// The first release pins beta and lists no pair; the second lists
		// alpha beta and no longer pins beta.
		release(f, one, "-", "hub", "alpha", "beta")
		release(f, two, "alpha beta\n", "hub", "alpha")
		if err := os.Symlink(one, link); err != nil {
			t.Fatal(err)
		}
		f.cfg.KeysDir = link
		reg := withRegistry(f)
		reg.set(func(w http.ResponseWriter, _ *http.Request) {
			relink(t, link, two)
			_, _ = io.WriteString(w, list(f.entry("alpha", "alpha")))
		})
		f.open()
		reg.reply(200, list(f.entry("alpha", "alpha")))
		f.call("alpha", "PUT", "key", f.statement("alpha", "alpha", 1), 204)
		refused(f, "after Open")
		tick(t, f.server, 1)
		refused(f, "after a reload")
	})

	// switchedAround makes f's keys directory a link to release one, which
	// lists alpha beta while beta has no pin, beside release two, which pins
	// beta and lists no pair: neither lets beta reach alpha. It returns a
	// pinned key source that, at a pin scan while *away is set, points the link
	// at two just before the scan and back at one right after it, and clears
	// *away.
	switchedAround := func(f *fixture, away *bool) pinSource {
		f.t.Helper()
		root := f.t.TempDir()
		one, two, link := filepath.Join(root, "one"), filepath.Join(root, "two"), filepath.Join(root, "current")
		release(f, one, "alpha beta\n", "hub", "alpha")
		release(f, two, "-", "hub", "alpha", "beta")
		if err := os.Symlink(one, link); err != nil {
			f.t.Fatal(err)
		}
		f.cfg.KeysDir = link
		return seamPins{
			pinSource: keysDirectory(link),
			before: func() {
				if *away {
					relink(f.t, link, two)
				}
			},
			after: func() {
				if *away {
					*away = false
					relink(f.t, link, one)
				}
			},
		}
	}

	// The keys directory link switched away just before the pin scan and back
	// right after it gives the pins of release two, so beta signs in, while
	// every list copy read by the link's name is release one's. The copy read
	// right after the scan from the directory the pins came from is release
	// two's, which names no pair, so the pair stays refused after that read
	// and after each reload that follows.
	for _, at := range []struct {
		name string
		open bool
	}{{"Open's", true}, {"a reload's", false}} {
		t.Run("keys directory link switched before "+at.name+" pin scan and back after it", func(t *testing.T) {
			f := relayFixture(t, "hub", "alpha")
			away := at.open
			pins := switchedAround(f, &away)
			s, err := openServer(f.cfg, &f.log, pins)
			if err != nil {
				t.Fatal(err)
			}
			f.server = s
			f.call("alpha", "PUT", "key", f.statement("alpha", "alpha", 1), 204)
			if !at.open {
				refused(f, "before the switches")
				away = true
				tick(t, f.server, 1)
			}
			if away {
				t.Fatal("the pin scan never switched the link")
			}
			refused(f, "after the switches")
			f.call("beta", "POST", "envelopes", f.letter("beta", "hub", "pinned by release two"), 204)
			for i := range 2 {
				tick(t, f.server, 1)
				refused(f, fmt.Sprintf("after reload %d that follows", i+1))
			}
		})
	}

	// Open reads the registry after the pins, so it reads the list once more
	// after the registry: beta, pinned nowhere and listed by the registry
	// only in its answer to Open, passes on no pair the list stopped naming
	// during that read, nor on one it named only after the answer. A pair
	// named only after the answer is held, and opens on the next reload,
	// which reads it listed before and after its reads of the keys. A list
	// spoiled during that read opens nothing, and Open's pair line reports
	// the bad copy it read last. Beta holds its registry key throughout, so
	// each refusal is the pair's 403, never a sign-in 401.
	for _, order := range []struct {
		name, start, change    string
		answerFirst, opensNext bool
		openLine               string // Open's one pair line, when the case checks it
	}{
		{name: "list emptied, then beta registered, during Open's registry read", start: "alpha beta\n"},
		{name: "beta registered, then the pair listed, during Open's registry read", change: "alpha beta\n", answerFirst: true, opensNext: true},
		{
			name: "list spoiled, then beta registered, during Open's registry read", start: "alpha beta\n", change: "invalid\n",
			openLine: `allowed pairs copy bad kept=0 reason="line 1: want two city ids"`,
		},
	} {
		for _, own := range []bool{false, true} {
			where := "default list"
			if own {
				where = "own list"
			}
			t.Run(order.name+"/"+where, func(t *testing.T) {
				f := relayFixture(t, "hub", "alpha")
				path := filepath.Join(f.cfg.KeysDir, "allowed-pairs")
				if own {
					path = filepath.Join(t.TempDir(), "pairs")
					f.cfg.AllowedPairs = path
				}
				if err := os.WriteFile(path, []byte(order.start), 0o600); err != nil {
					t.Fatal(err)
				}
				reg := newStandIn(t)
				f.cfg.RegistryURL = registryAddress
				f.cfg.RegistryTransport = reg
				answer := list(f.entry("beta", "beta"))
				reg.set(func(w http.ResponseWriter, _ *http.Request) {
					if !order.answerFirst {
						rewrite(t, path, order.change)
					}
					_, _ = io.WriteString(w, answer)
					if order.answerFirst {
						rewrite(t, path, order.change)
					}
				})
				f.open()
				if n := reg.total(); n != 1 {
					t.Fatalf("Open made %d registry requests, want 1", n)
				}
				if order.openLine != "" {
					pairLinesAre(t, f.logFrom(0), order.openLine)
				}
				forbidden := func(when string) {
					t.Helper()
					f.call("beta", "POST", "envelopes", f.letter("beta", "alpha", when), 403)
					f.call("beta", "GET", "keys/alpha", nil, 403)
				}
				reg.reply(200, answer)
				f.call("alpha", "PUT", "key", f.statement("alpha", "alpha", 1), 204)
				forbidden("after Open")
				tick(t, f.server, 1)
				if !order.opensNext {
					forbidden("after a reload")
					return
				}
				f.call("beta", "POST", "envelopes", f.letter("beta", "alpha", "after a reload"), 204)
				f.call("beta", "GET", "keys/alpha", nil, 200)
			})
		}
	}
}

// The list may change while a reload reads the registry. A pair opens only
// when the copies read before and after the pin scan are both good and both
// list it, so a pair listed during the read is held until the next reload.
// A good copy closes the pairs it drops, whichever read it is, and a bad copy
// on either read opens and closes nothing. The pair line reports the copy
// read after the pins, after the line of a bad first copy that kept a pair
// from opening.
func TestAllowedPairsListChangedDuringTheRegistryRead(t *testing.T) {
	const spoiled = `allowed pairs copy bad kept=1 reason="line 1: want two city ids"`
	type state struct {
		open, shut []string // alpha's peers that pass and that are refused
		line       string   // the reload's pair lines, one per line
	}
	for _, tc := range []struct {
		name, before, during string
		// after is the state after the reload whose registry read sees the
		// list change; next, after the reload that follows, which reads the
		// list as the change left it.
		after, next state
	}{
		{
			name: "a pair listed", before: "alpha beta\n", during: "alpha beta\nalpha gamma\n",
			after: state{[]string{"beta"}, []string{"gamma"}, "allowed pairs copy good listed=2 added=0 removed=0 held=1"},
			next:  state{[]string{"beta", "gamma"}, nil, "allowed pairs copy good listed=2 added=1 removed=0 held=0"},
		},
		{
			name: "a pair swapped", before: "alpha beta\n", during: "alpha gamma\n",
			after: state{nil, []string{"beta", "gamma"}, "allowed pairs copy good listed=1 added=0 removed=1 held=1"},
			next:  state{[]string{"gamma"}, []string{"beta"}, "allowed pairs copy good listed=1 added=1 removed=0 held=0"},
		},
		{
			name: "the list spoiled", before: "alpha beta\nalpha gamma\n", during: "invalid\n",
			after: state{[]string{"beta"}, []string{"gamma"}, spoiled},
			next:  state{[]string{"beta"}, []string{"gamma"}, spoiled},
		},
		{
			name: "the list repaired", before: "invalid\n", during: "alpha beta\nalpha gamma\n",
			after: state{[]string{"beta"}, []string{"gamma"}, spoiled + "\nallowed pairs copy good listed=2 added=0 removed=0 held=1"},
			next:  state{[]string{"beta", "gamma"}, nil, "allowed pairs copy good listed=2 added=1 removed=0 held=0"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := relayFixture(t, "hub", "alpha", "beta")
			f.addKey("gamma")
			reg := newStandIn(t)
			registry := list(f.entry("beta", "beta"))
			reg.reply(200, registry)
			f.cfg.RegistryURL = registryAddress
			f.cfg.RegistryTransport = reg
			f.writePairs("alpha beta\n")
			f.open()
			check := func(reload string, want state) {
				t.Helper()
				pairLinesAre(t, f.tickLog(), strings.Split(want.line, "\n")...)
				for _, peer := range want.open {
					f.call("alpha", "POST", "envelopes", f.letter("alpha", peer, reload+"-"+peer), 204)
				}
				for _, peer := range want.shut {
					f.call("alpha", "POST", "envelopes", f.letter("alpha", peer, reload+"-"+peer), 403)
				}
			}

			f.writePairs(tc.before)
			reg.set(func(w http.ResponseWriter, _ *http.Request) {
				if err := os.WriteFile(filepath.Join(f.cfg.KeysDir, "allowed-pairs"), []byte(tc.during), 0o600); err != nil {
					t.Error(err)
				}
				_, _ = io.WriteString(w, registry)
			})
			check("during", tc.after)
			reg.reply(200, registry)
			check("next", tc.next)
		})
	}
}

// pairLinesAre fails unless the log lines of text about the pair list are
// exactly len(want), and line i holds want[i].
func pairLinesAre(t *testing.T, text string, want ...string) {
	t.Helper()
	var found []string
	for line := range strings.SplitSeq(text, "\n") {
		if strings.Contains(line, "allowed pairs") {
			found = append(found, line)
		}
	}
	if len(found) != len(want) {
		t.Fatalf("want %d pair-list lines holding %q, got %q", len(want), want, text)
	}
	for i := range want {
		if !strings.Contains(found[i], want[i]) {
			t.Fatalf("pair-list line %d: want %q, got %q", i+1, want[i], found[i])
		}
	}
}

// unpinnedRow is a registry row for city under a key of its own that no test
// signs with, so the registry's answer is never empty.
func unpinnedRow(t *testing.T, city string) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return row(city, base64.StdEncoding.EncodeToString(pub))
}

// seamPins is a pinned key source that calls before and after around each
// read of the source it wraps.
type seamPins struct {
	pinSource
	before, after func()
}

func (p seamPins) read(ctx context.Context) (cityKeys, string, error) {
	p.before()
	defer p.after()
	return p.pinSource.read(ctx)
}

// When the copies of the list that Open or a reload reads differ in kind, a
// good copy beside a bad one, each earlier copy of the other kind that
// changed what is in force writes a line of its own, after the publish and
// before the line of the copy read last: a bad copy that kept from opening a
// pair every good copy lists, with its reason, and a good copy that closed a
// pair. An earlier copy that changed nothing in force writes no line.
func TestAllowedPairsLineForEachKindOfCopy(t *testing.T) {
	const bad = `allowed pairs copy bad kept=%d reason="line 1: want two city ids"`
	for _, tc := range []struct {
		name string
		// atOpen is the list Open reads, with alpha, beta and gamma pinned,
		// or gamma pinned only after Open when gammaLate.
		atOpen    string
		gammaLate bool
		// first is the list at the reload's first read, and during the list
		// that the reload's registry read leaves.
		first, during string
		lines         []string // the reload's pair lines
		open, shut    []string // alpha's peers that pass and that are refused after it
	}{
		{
			name: "a bad copy repaired, its held pair logged before", atOpen: "alpha beta\nalpha gamma\n", gammaLate: true,
			first: "invalid\n", during: "alpha beta\nalpha gamma\n",
			lines: []string{fmt.Sprintf(bad, 1)}, open: []string{"beta"}, shut: []string{"gamma"},
		},
		{
			name: "a bad copy repaired, no pair kept from opening", atOpen: "alpha beta\n",
			first: "invalid\n", during: "alpha beta\n",
			open: []string{"beta"}, shut: []string{"gamma"},
		},
		{
			name: "a good copy closes a pair, then the list spoiled", atOpen: "alpha beta\nalpha gamma\n",
			first: "alpha beta\n", during: "invalid\n",
			lines: []string{"allowed pairs copy good listed=1 added=0 removed=1 held=0", fmt.Sprintf(bad, 1)},
			open:  []string{"beta"}, shut: []string{"gamma"},
		},
		{
			name: "the list emptied, then spoiled", atOpen: "alpha beta\n",
			first: "", during: "invalid\n",
			lines: []string{`allowed pairs copy none file="empty" removed=1`, fmt.Sprintf(bad, 0)},
			shut:  []string{"beta", "gamma"},
		},
		{
			name: "a good copy that closes nothing, then the list spoiled", atOpen: "alpha beta\n",
			first: "alpha beta\nalpha gamma\n", during: "invalid\n",
			lines: []string{fmt.Sprintf(bad, 1)}, open: []string{"beta"}, shut: []string{"gamma"},
		},
	} {
		t.Run("reload/"+tc.name, func(t *testing.T) {
			f := relayFixture(t, "hub", "alpha", "beta")
			f.addKey("gamma")
			if tc.gammaLate {
				f.unpin("gamma")
			}
			reg := newStandIn(t)
			answer := list(unpinnedRow(t, "delta"))
			reg.reply(200, answer)
			f.cfg.RegistryURL = registryAddress
			f.cfg.RegistryTransport = reg
			path := f.writePairs(tc.atOpen)
			f.open()
			if tc.gammaLate {
				f.writePin("gamma", publicKey(f.sign["gamma"]))
			}
			f.writePairs(tc.first)
			reg.set(func(w http.ResponseWriter, _ *http.Request) {
				if err := os.WriteFile(path, []byte(tc.during), 0o600); err != nil {
					t.Error(err)
				}
				_, _ = io.WriteString(w, answer)
			})
			pairLinesAre(t, f.tickLog(), tc.lines...)
			for _, peer := range tc.open {
				f.call("alpha", "POST", "envelopes", f.letter("alpha", peer, "open-"+peer), 204)
			}
			for _, peer := range tc.shut {
				f.call("alpha", "POST", "envelopes", f.letter("alpha", peer, "shut-"+peer), 403)
			}
		})
	}

	for _, tc := range []struct {
		name string
		// atOpen is the list before Open; at holds the list each of Open's
		// gaps leaves: before or after its pin scan, or while it asks the
		// registry.
		atOpen string
		at     map[readGap]string
		lines  []string // Open's pair lines
	}{
		{
			name: "a bad first copy repaired before the pin scan", atOpen: "invalid\n",
			at:    map[readGap]string{gapBeforePins: "alpha beta\n"},
			lines: []string{fmt.Sprintf(bad, 0), "allowed pairs copy good listed=1 added=0 removed=0 held=1"},
		},
		{
			name: "the list spoiled after the pin scan and repaired while the registry is asked", atOpen: "alpha beta\n",
			at:    map[readGap]string{gapAfterPins: "invalid\n", gapRegistryAsked: "alpha beta\n"},
			lines: []string{fmt.Sprintf(bad, 0), "allowed pairs copy good listed=1 added=0 removed=0 held=1"},
		},
		{
			name: "the list spoiled while the registry is asked", atOpen: "alpha beta\n",
			at:    map[readGap]string{gapRegistryAsked: "invalid\n"},
			lines: []string{fmt.Sprintf(bad, 0)},
		},
	} {
		t.Run("Open/"+tc.name, func(t *testing.T) {
			f := relayFixture(t, "hub", "alpha", "beta")
			path := f.writePairs(tc.atOpen)
			leave := func(gap readGap) {
				if text, ok := tc.at[gap]; ok {
					if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
						t.Error(err)
					}
				}
			}
			reg := newStandIn(t)
			answer := list(unpinnedRow(t, "delta"))
			reg.set(func(w http.ResponseWriter, _ *http.Request) {
				leave(gapRegistryAsked)
				_, _ = io.WriteString(w, answer)
			})
			f.cfg.RegistryURL = registryAddress
			f.cfg.RegistryTransport = reg
			s, err := openServer(f.cfg, &f.log, seamPins{
				pinSource: keysDirectory(f.cfg.KeysDir),
				before:    func() { leave(gapBeforePins) },
				after:     func() { leave(gapAfterPins) },
			})
			if err != nil {
				t.Fatal(err)
			}
			f.server = s
			pairLinesAre(t, f.logFrom(0), tc.lines...)
			f.call("alpha", "POST", "envelopes", f.letter("alpha", "beta", "after Open"), 403)
		})
	}
}

// The hub reaches every city that holds a key whatever the list says
// (Server.pair), so a pair line counts no pair of the hub's: a listed hub
// pair is never added, removed, held or kept, and a copy that drops only a
// hub pair changed nothing in force, so it writes no line of its own beside a
// copy of the other kind.
func TestAllowedPairsLinesCountNoHubPair(t *testing.T) {
	f := relayFixture(t, "hub", "alpha")
	reg := newStandIn(t)
	answer := list(unpinnedRow(t, "delta"))
	reg.reply(200, answer)
	f.cfg.RegistryURL = registryAddress
	f.cfg.RegistryTransport = reg
	path := f.writePairs("hub alpha\nhub beta\n")
	f.open()
	pairLinesAre(t, f.logFrom(0), "allowed pairs copy good listed=2 added=0 removed=0 held=0")
	hubReachesAlpha := func(when string) {
		t.Helper()
		f.call("hub", "POST", "envelopes", f.letter("hub", "alpha", "hub "+when), 204)
		f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "alpha "+when), 204)
	}
	hubReachesAlpha("after Open")

	// The list emptied before a reload and spoiled during its registry read:
	// the empty first copy dropped only hub alpha, which still passes.
	f.writePairs("")
	reg.set(func(w http.ResponseWriter, _ *http.Request) {
		if err := os.WriteFile(path, []byte("invalid\n"), 0o600); err != nil {
			t.Error(err)
		}
		_, _ = io.WriteString(w, answer)
	})
	pairLinesAre(t, f.tickLog(), `allowed pairs copy bad kept=0 reason="line 1: want two city ids"`)
	hubReachesAlpha("after the spoiled reload")

	reg.reply(200, answer)
	f.writePairs("hub alpha\n")
	pairLinesAre(t, f.tickLog(), "allowed pairs copy good listed=1 added=0 removed=0 held=0")
	f.writePairs("")
	pairLinesAre(t, f.tickLog(), `allowed pairs copy none file="empty" removed=0`)
	hubReachesAlpha("after the list emptied")
}

// An earlier copy's line says what that copy did. A good copy read before a
// bad one counts as removed only the pairs it dropped itself, not a pair that
// stopped passing on the same reload because its city lost its key, which
// the line still counts held.
func TestAllowedPairsEarlierLineCountsItsOwnCopy(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	f.addKey("gamma")
	f.unpin("gamma")
	reg := newStandIn(t)
	reg.reply(200, list(f.entry("gamma", "gamma")))
	f.cfg.RegistryURL = registryAddress
	f.cfg.RegistryTransport = reg
	path := f.writePairs("alpha beta\nalpha gamma\n")
	f.open()
	for _, peer := range []string{"beta", "gamma"} {
		f.call("alpha", "POST", "envelopes", f.letter("alpha", peer, "before-"+peer), 204)
	}

	// The first copy drops alpha beta, the registry drops gamma, and the list
	// is spoiled while the registry is asked.
	f.writePairs("alpha gamma\n")
	without := list(unpinnedRow(t, "omega"))
	reg.set(func(w http.ResponseWriter, _ *http.Request) {
		if err := os.WriteFile(path, []byte("invalid\n"), 0o600); err != nil {
			t.Error(err)
		}
		_, _ = io.WriteString(w, without)
	})
	pairLinesAre(t, f.tickLog(), "allowed pairs copy good listed=1 added=0 removed=1 held=1",
		`allowed pairs copy bad kept=0 reason="line 1: want two city ids"`)
	for _, peer := range []string{"beta", "gamma"} {
		f.call("alpha", "POST", "envelopes", f.letter("alpha", peer, "after-"+peer), 403)
	}
}

// The line of an earlier copy of the list, beside a copy of the other kind,
// is written once the set the reload publishes is in force, as the last
// copy's line is: a log write that stalls never shows a pair closed while it
// still passes, or a key gone while it still signs in. In both orders the
// reload closes alpha gamma at its publish, and the registry drops gamma's
// key there.
func TestReloadLogsEachCopyAfterPublishing(t *testing.T) {
	const bad = `allowed pairs copy bad kept=0 reason="line 1: want two city ids"`
	const good = "allowed pairs copy good listed=1 added=0 removed=1 held=1"
	for _, tc := range []struct {
		name, atOpen, first, during string
		lines                       []string // the reload's pair lines
	}{
		{"a good copy, then a bad one", "alpha beta\nalpha gamma\n", "alpha gamma\n", "invalid\n", []string{good, bad}},
		{"a bad copy, then a good one", "alpha gamma\n", "invalid\n", "alpha beta\n", []string{bad, good}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := relayFixture(t, "hub", "alpha", "beta")
			f.addKey("gamma")
			f.unpin("gamma")
			reg := newStandIn(t)
			reg.reply(200, list(f.entry("gamma", "gamma")))
			f.cfg.RegistryURL = registryAddress
			f.cfg.RegistryTransport = reg
			path := f.writePairs(tc.atOpen)
			// reloading is written by the test goroutine only between reloads;
			// lines and inForce are written by the reload's goroutine and read
			// once it has ended.
			reloading := false
			var lines []string
			var inForce []*trust
			s, err := Open(f.cfg, logCheck(func(line string) {
				if !reloading || !strings.Contains(line, "allowed pairs") {
					return
				}
				lines = append(lines, line)
				inForce = append(inForce, f.server.trusted.Load())
			}))
			if err != nil {
				t.Fatal(err)
			}
			f.server = s
			f.call("alpha", "POST", "envelopes", f.letter("alpha", "gamma", "before"), 204)

			f.writePairs(tc.first)
			without := list(unpinnedRow(t, "omega"))
			reg.set(func(w http.ResponseWriter, _ *http.Request) {
				if err := os.WriteFile(path, []byte(tc.during), 0o600); err != nil {
					t.Error(err)
				}
				_, _ = io.WriteString(w, without)
			})
			reloading = true
			tick(t, f.server, 1)
			reloading = false
			pairLinesAre(t, strings.Join(lines, ""), tc.lines...)
			published := f.server.trusted.Load()
			sameKey := func(a, b ed25519.PublicKey) bool { return bytes.Equal(a, b) }
			for i, set := range inForce {
				if !maps.Equal(set.pairs, published.pairs) || !maps.EqualFunc(set.keys, published.keys, sameKey) {
					t.Errorf("logged before the set the reload publishes was in force: %q", lines[i])
				}
			}
			f.call("alpha", "POST", "envelopes", f.letter("alpha", "gamma", "after"), 403)
		})
	}
}

// A bad copy read before a good last copy writes its own line only when it
// kept from opening a pair that could have opened: one every good copy
// lists, whose two cities hold a key, on a reload whose reads of the keys
// were whole. When those reads were not whole, or the pair's city holds no
// key, the pair is held whichever copy was read first, so the reload writes
// only the last copy's line. Here the list is spoiled before the reload and
// repaired while the registry is asked, with alpha gamma added.
func TestAllowedPairsEarlierBadCopyLogsOnlyAPairThatCouldOpen(t *testing.T) {
	for _, tc := range []struct {
		name string
		// gammaKeyless leaves gamma with no pin and no registry row.
		gammaKeyless bool
		// unpinDelta removes delta's pin before the reload, so its pin scan
		// is not whole; status is the reload's registry answer.
		unpinDelta bool
		status     int
		holds      string // the reload's line that says its reads were not whole
	}{
		{name: "the registry answers 503", status: http.StatusServiceUnavailable, holds: `registry copy bad entries=0 kept=0 reason="status 503"`},
		{name: "the pin scan is not whole", unpinDelta: true, status: http.StatusOK, holds: notWhole("1 pinned key files missing since the last good read")},
		{name: "gamma holds no key", gammaKeyless: true, status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := relayFixture(t, "hub", "alpha", "beta")
			f.addKey("gamma")
			if tc.gammaKeyless {
				f.unpin("gamma")
			}
			f.addKey("delta")
			reg := newStandIn(t)
			answer := list(f.entry("beta", "beta"))
			reg.reply(200, answer)
			f.cfg.RegistryURL = registryAddress
			f.cfg.RegistryTransport = reg
			path := f.writePairs("alpha beta\n")
			f.open()
			if tc.unpinDelta {
				f.unpin("delta")
			}
			f.writePairs("invalid\n")
			reg.set(func(w http.ResponseWriter, _ *http.Request) {
				if err := os.WriteFile(path, []byte("alpha beta\nalpha gamma\n"), 0o600); err != nil {
					t.Error(err)
				}
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_, _ = io.WriteString(w, answer)
				}
			})
			logged := f.tickLog()
			pairLinesAre(t, logged, "allowed pairs copy good listed=2 added=0 removed=0 held=1")
			if !strings.Contains(logged, tc.holds) {
				t.Fatalf("want a line holding %q, got %q", tc.holds, logged)
			}
			f.call("alpha", "POST", "envelopes", f.letter("alpha", "beta", "after"), 204)
			f.call("alpha", "POST", "envelopes", f.letter("alpha", "gamma", "after"), 403)
		})
	}
}

// world is the state of a relay's inputs that decides whether beta may reach
// alpha, with hub and alpha pinned throughout: whether the list names alpha
// beta, whether beta is pinned, and whether the registry lists beta.
type world struct{ listed, pinned, registered bool }

// permits says whether inputs held in state w let beta reach alpha.
func (w world) permits() bool { return w.listed && (w.pinned || w.registered) }

func (w world) String() string {
	words := []string{"unlisted", "unpinned", "unregistered"}
	if w.listed {
		words[0] = "listed"
	}
	if w.pinned {
		words[1] = "pinned"
	}
	if w.registered {
		words[2] = "registered"
	}
	return strings.Join(words, " ")
}

// inputChange is one atomic change of a relay's inputs, as an operator or
// the registry makes it.
type inputChange string

const (
	// changeList replaces the list file in one rename: alpha beta, or no pair.
	changeList inputChange = "the list"
	// changePin writes beta's pin in one rename, or removes it.
	changePin inputChange = "beta's pin"
	// changeRow adds beta's row to the registry's answer, or drops it.
	changeRow inputChange = "beta's registry row"
	// changeSwitch points the keys directory link, in one rename, at a new
	// release whose list and beta's pin are both the other way: a change of
	// the list and the pins at once, so only for the keys directory's own list.
	changeSwitch inputChange = "the keys directory link"
)

// readGap is a moment between two reads of Open or a reload where a seam
// changes the inputs: the pinned key source just before or just after the
// pin scan, and the stand-in registry before or after it fixes its answer.
type readGap string

const (
	gapBeforePins       readGap = "before the pin scan"
	gapAfterPins        readGap = "after the pin scan"
	gapRegistryAsked    readGap = "while the registry is asked"
	gapRegistryAnswered readGap = "after the registry answers"
)

// inputs are a relay's keys directory, list and registry answer, changed only
// through apply so that seen holds every state they were in.
type inputs struct {
	f        *fixture
	keysDir  string // the keys directory as the relay names it
	releases string // the folder of the link's releases; empty for a plain keys directory
	list     string // the list file's path
	delta    string // a registry row in every answer, so none is empty
	release  int
	now      world
	seen     []world
	// at holds the changes due at each gap, in order. Each runs once.
	at map[readGap][]inputChange
}

// newInputs prepares an unopened relay whose inputs start in state start and
// that copies the stand-in registry. With own, the list is a file of its own
// beside a plain keys directory; otherwise it is the keys directory's own
// file, and the keys directory is a link to a release.
func newInputs(t *testing.T, own bool, start world) *inputs {
	t.Helper()
	f := relayFixture(t, "hub", "alpha")
	in := &inputs{f: f, now: start, seen: []world{start}, delta: unpinnedRow(t, "delta"), at: make(map[readGap][]inputChange)}
	if own {
		in.keysDir = f.cfg.KeysDir
		in.list = filepath.Join(t.TempDir(), "pairs")
		f.cfg.AllowedPairs = in.list
		in.writeList()
		in.writePin()
	} else {
		in.releases = t.TempDir()
		in.keysDir = filepath.Join(in.releases, "current")
		in.list = filepath.Join(in.keysDir, "allowed-pairs")
		f.cfg.KeysDir = in.keysDir
		in.switchRelease()
	}
	reg := newStandIn(t)
	reg.set(func(w http.ResponseWriter, _ *http.Request) {
		in.fire(gapRegistryAsked)
		answer := in.answer()
		in.fire(gapRegistryAnswered)
		_, _ = io.WriteString(w, answer)
	})
	f.cfg.RegistryURL = registryAddress
	f.cfg.RegistryTransport = reg
	return in
}

// open opens the relay with its seams in place: its pinned key source makes
// the changes due before and after each pin scan.
func (in *inputs) open() {
	in.f.t.Helper()
	s, err := openServer(in.f.cfg, &in.f.log, seamPins{
		pinSource: keysDirectory(in.f.cfg.KeysDir),
		before:    func() { in.fire(gapBeforePins) },
		after:     func() { in.fire(gapAfterPins) },
	})
	if err != nil {
		in.f.t.Fatal(err)
	}
	in.f.server = s
}

// fire makes the changes due at gap. It runs inside Open or a reload, off the
// test goroutine for a reload, so its helpers report with Error.
func (in *inputs) fire(gap readGap) {
	for _, change := range in.at[gap] {
		in.apply(change)
	}
	delete(in.at, gap)
}

func (in *inputs) apply(change inputChange) {
	switch change {
	case changeList:
		in.now.listed = !in.now.listed
		in.writeList()
	case changePin:
		in.now.pinned = !in.now.pinned
		in.writePin()
	case changeRow:
		in.now.registered = !in.now.registered
	case changeSwitch:
		if in.releases == "" {
			in.f.t.Error("the keys directory is not a link")
			return
		}
		in.now.listed, in.now.pinned = !in.now.listed, !in.now.pinned
		in.switchRelease()
	}
	in.seen = append(in.seen, in.now)
}

// replace writes text to path in one rename, as an operator's deploy would.
func (in *inputs) replace(path, text string) {
	if err := os.WriteFile(path+".next", []byte(text), 0o600); err != nil {
		in.f.t.Error(err)
		return
	}
	if err := os.Rename(path+".next", path); err != nil {
		in.f.t.Error(err)
	}
}

func (in *inputs) listText() string {
	if in.now.listed {
		return "alpha beta\n"
	}
	return ""
}

func (in *inputs) writeList() { in.replace(in.list, in.listText()) }

func (in *inputs) writePin() {
	pin := filepath.Join(in.keysDir, "beta.pub")
	if in.now.pinned {
		in.replace(pin, publicKey(in.f.sign["beta"]))
		return
	}
	if err := os.Remove(pin); err != nil && !errors.Is(err, os.ErrNotExist) {
		in.f.t.Error(err)
	}
}

// switchRelease writes a release with hub's and alpha's pins, and beta's pin
// and the list as now says, then points the keys directory link at it in one
// rename.
func (in *inputs) switchRelease() {
	in.release++
	dir := filepath.Join(in.releases, fmt.Sprintf("release-%d", in.release))
	if err := os.Mkdir(dir, 0o700); err != nil {
		in.f.t.Error(err)
		return
	}
	files := map[string]string{"allowed-pairs": in.listText()}
	for _, city := range []string{"hub", "alpha", "beta"} {
		if city != "beta" || in.now.pinned {
			files[city+".pub"] = publicKey(in.f.sign[city])
		}
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			in.f.t.Error(err)
		}
	}
	if err := os.Symlink(dir, in.keysDir+".next"); err != nil {
		in.f.t.Error(err)
		return
	}
	if err := os.Rename(in.keysDir+".next", in.keysDir); err != nil {
		in.f.t.Error(err)
	}
}

func (in *inputs) answer() string {
	rows := []string{in.delta}
	if in.now.registered {
		rows = append(rows, in.f.entry("beta", "beta"))
	}
	return list(rows...)
}

// inputStep is one change made at one gap between the reads.
type inputStep struct {
	change inputChange
	gap    readGap
}

// reachesAlpha makes beta's post to alpha and beta's read of alpha's key, and
// reports whether either passed. A request that is refused answers 401 or
// 403; any other answer fails the test.
func (in *inputs) reachesAlpha(t *testing.T, when string) bool {
	t.Helper()
	f := in.f
	post, key := "/v1/city/beta/envelopes", "/v1/city/beta/keys/alpha"
	wire := f.letter("beta", "alpha", when)
	reached := false
	for _, r := range []struct {
		name, method, path string
		body               []byte
		passes             int
	}{
		{"post", "POST", post, wire, http.StatusNoContent},
		{"key read", "GET", key, nil, http.StatusOK},
	} {
		switch code := f.request(r.method, r.path, r.body, f.token("beta", r.method, r.path, r.body)).Code; code {
		case r.passes:
			reached = true
		case http.StatusUnauthorized, http.StatusForbidden:
		default:
			t.Fatalf("%s: beta's %s for alpha got %d, want %d, 401 or 403", when, r.name, code, r.passes)
		}
	}
	return reached
}

// TestAllowedPairsChangesDuringTheReads makes each change of the relay's
// inputs, and each ordered pair of changes, at each gap between the reads of
// Open and of a reload: the list, beta's pin, beta's registry row and, when
// the list is the keys directory's own, the keys directory link switched to a
// release with the list and beta's pin both the other way. Afterwards beta
// may reach alpha only if one state the inputs were in during the reads
// permits it: the list names the pair, and beta holds a pin or a registry row.
// Both of beta's requests are made, its post to alpha and its read of alpha's
// key, right after the reads and again after the next reload, which reads the
// inputs as the changes left them.
//
// That holds also for the keys directory switched before the pin scan and back
// after it, since one list copy read after the pin scan comes from the
// directory the pin scan read (readAfterPins).
func TestAllowedPairsChangesDuringTheReads(t *testing.T) {
	var starts []world
	for _, listed := range []bool{false, true} {
		for _, pinned := range []bool{false, true} {
			for _, registered := range []bool{false, true} {
				// A start that permits the pair permits whatever follows.
				if w := (world{listed, pinned, registered}); !w.permits() {
					starts = append(starts, w)
				}
			}
		}
	}
	for _, mode := range []struct {
		name string
		open bool
		// gaps are the gaps between the reads, in the order they come.
		gaps []readGap
	}{
		// Open reads the list, the pins, the list, the registry, the list.
		{"Open", true, []readGap{gapBeforePins, gapAfterPins, gapRegistryAsked, gapRegistryAnswered}},
		// A reload reads the list, the registry, the pins, the list.
		{"reload", false, []readGap{gapRegistryAsked, gapBeforePins, gapAfterPins}},
	} {
		for _, form := range []struct {
			name    string
			own     bool
			changes []inputChange
		}{
			{"default list", false, []inputChange{changeList, changePin, changeRow, changeSwitch}},
			{"own list", true, []inputChange{changeList, changePin, changeRow}},
		} {
			var sequences [][]inputStep
			for i, first := range mode.gaps {
				for _, a := range form.changes {
					sequences = append(sequences, []inputStep{{a, first}})
					for _, second := range mode.gaps[i:] {
						for _, b := range form.changes {
							sequences = append(sequences, []inputStep{{a, first}, {b, second}})
						}
					}
				}
			}
			for _, start := range starts {
				for _, steps := range sequences {
					words := make([]string, len(steps))
					for i, step := range steps {
						words[i] = string(step.change) + " " + string(step.gap)
					}
					t.Run(mode.name+"/"+form.name+"/from "+start.String()+"/"+strings.Join(words, ", then "), func(t *testing.T) {
						t.Parallel()
						in := newInputs(t, form.own, start)
						schedule := func() {
							for _, step := range steps {
								in.at[step.gap] = append(in.at[step.gap], step.change)
							}
						}
						if mode.open {
							schedule()
						}
						in.open()
						if !mode.open {
							schedule()
							tick(t, in.f.server, 1)
						}
						if len(in.at) != 0 {
							t.Fatalf("changes never made: %v", in.at)
						}
						if slices.ContainsFunc(in.seen, world.permits) {
							return
						}
						seen := make([]string, len(in.seen))
						for i, w := range in.seen {
							seen[i] = w.String()
						}
						went := strings.Join(seen, ", then ")
						// Alpha's key statement is on file, so a key read that
						// passes answers 200.
						in.f.call("alpha", "PUT", "key", in.f.statement("alpha", "alpha", 1), 204)
						for i, when := range []string{"right after " + mode.name, "one reload after " + mode.name} {
							if i > 0 {
								tick(t, in.f.server, 1)
							}
							if in.reachesAlpha(t, when) {
								t.Fatalf("beta reaches alpha %s, though no state of its inputs during the reads permits it: %s", when, went)
							}
						}
					})
				}
			}
		}
	}
}
