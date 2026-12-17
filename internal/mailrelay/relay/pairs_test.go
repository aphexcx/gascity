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

// TestAllowedPairsNeverPassOnMixedKeys samples every trust set one reload
// publishes, for each way the two cities of a pair can change keys on the
// same reload while the pair stays listed, is added or is removed. A pair
// that passes in a sample must pass, on the same two keys, in the set before
// the reload or in the set after it.
func TestAllowedPairsNeverPassOnMixedKeys(t *testing.T) {
	for _, change := range []struct{ name, before, after string }{
		{"pair kept", "beta gamma\n", "beta gamma\n"},
		{"pair added", "", "beta gamma\n"},
		{"pair removed", "beta gamma\n", ""},
	} {
		for _, beta := range keyMoves {
			for _, gamma := range keyMoves {
				t.Run(change.name+"/beta "+beta.name+"/gamma "+gamma.name, func(t *testing.T) {
					t.Parallel()
					checkReloadSnapshots(t, change.before, change.after, map[string]keyMove{"beta": beta, "gamma": gamma})
				})
			}
		}
	}
}

func checkReloadSnapshots(t *testing.T, pairsBefore, pairsAfter string, moves map[string]keyMove) {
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
	apply := func(after bool, pairs string) {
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
		reg.reply(200, list(rows...))
		f.writePairs("alpha beta\nalpha gamma\n" + pairs)
	}
	apply(false, pairsBefore)
	f.open()
	tick(t, f.server, 1)

	apply(true, pairsAfter)
	var mu sync.Mutex
	var samples []*trust
	f.server.published = func(set *trust) {
		mu.Lock()
		defer mu.Unlock()
		samples = append(samples, set)
	}
	before := f.server.trusted.Load()
	tick(t, f.server, 1)
	after := f.server.trusted.Load()
	f.server.published = nil

	passOn := func(set, sample *trust, a, b string) bool {
		return f.server.pair(set, a, b) && bytes.Equal(set.keys[a], sample.keys[a]) && bytes.Equal(set.keys[b], sample.keys[b])
	}
	cities := []string{"hub", "alpha", "beta", "gamma", "delta"}
	mu.Lock()
	defer mu.Unlock()
	if len(samples) == 0 {
		t.Fatal("the reload published no trust set")
	}
	for i, sample := range samples {
		for _, a := range cities {
			for _, b := range cities {
				if f.server.pair(sample, a, b) && !passOn(before, sample, a, b) && !passOn(after, sample, a, b) {
					t.Errorf("snapshot %d of %d: %s reaches %s on keys that pass together in neither the set before the reload nor the set after it", i+1, len(samples), a, b)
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
