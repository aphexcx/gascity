package relay

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
// read just after it both name it. So when the keys directory changes while
// the relay reads the registry, no pair passes on a pin from one state of the
// directory and a list line from another: a pair that neither state permits
// stays refused, at Open and on a reload.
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

	// Open reads the registry after the pins, so it reads the list once more
	// after the registry: beta, pinned nowhere and listed by the registry
	// only in its answer to Open, passes on no pair the list stopped naming
	// during that read, nor on one it named only after the answer. A pair
	// named only after the answer is held, and opens on the next reload,
	// which reads it listed before and after its reads of the keys.
	for _, order := range []struct {
		name, start, change    string
		answerFirst, opensNext bool
	}{
		{name: "list emptied, then beta registered, during Open's registry read", start: "alpha beta\n"},
		{name: "beta registered, then the pair listed, during Open's registry read", change: "alpha beta\n", answerFirst: true, opensNext: true},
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
				reg.reply(200, answer)
				f.call("alpha", "PUT", "key", f.statement("alpha", "alpha", 1), 204)
				refused(f, "after Open")
				tick(t, f.server, 1)
				if !order.opensNext {
					refused(f, "after a reload")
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
// read after the pins.
func TestAllowedPairsListChangedDuringTheRegistryRead(t *testing.T) {
	const spoiled = `allowed pairs copy bad kept=1 reason="line 1: want two city ids"`
	type state struct {
		open, shut []string // alpha's peers that pass and that are refused
		line       string   // the reload's pair line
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
			after: state{[]string{"beta"}, []string{"gamma"}, "allowed pairs copy good listed=2 added=0 removed=0 held=1"},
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
				oneLine(t, pairsLine(t, f.tickLog())+"\n", want.line)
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
