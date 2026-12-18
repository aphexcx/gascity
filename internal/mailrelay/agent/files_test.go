package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// fileEntry matches one line the receiving agent adds to a delivered body
// for each file it saved: the path, the size and the sha256.
var fileEntry = regexp.MustCompile(`(?m)^- (/.+) \((\d+) bytes, sha256 ([0-9a-f]{64})\)$`)

// savedFile is one file a delivered body names.
type savedFile struct {
	path   string
	size   int
	sha256 string
}

// savedFiles returns the files a delivered body names, in order.
func savedFiles(t testing.TB, body string) []savedFile {
	t.Helper()
	var out []savedFile
	for _, m := range fileEntry.FindAllStringSubmatch(body, -1) {
		size, err := strconv.Atoi(m[2])
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, savedFile{path: m[1], size: size, sha256: m[3]})
	}
	return out
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// putFile puts data in a new file named name under dir and returns its path.
func putFile(t testing.TB, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Two files ride one relay mail from hub to alpha through a real relay:
// both arrive byte for byte at the paths alpha's delivered mail names, each
// with its size and sha256, and the relay never holds a file's name or bytes.
func TestFilesRideARelayMail(t *testing.T) {
	hub, alpha := newCityFixture(t, "hub"), newCityFixture(t, "alpha")
	hub.pin(alpha)
	alpha.pin(hub)
	hub.keygen()
	alpha.keygen()
	rel := newRelayFixture(t, map[string]ed25519.PublicKey{"hub": hub.public(), "alpha": alpha.public()})
	alphaAPI := newCityAPI(t, "alpha", "reader")
	run := start(t, alpha.settings, alpha.deps(rel.transport, alphaAPI.transport()))
	rel.recorder.await(t, "alpha to publish its key", func() bool { return len(rel.recorder.matching("PUT", "/key")) == 1 })

	binary := make([]byte, 3000)
	for i := range binary {
		binary[i] = byte(i * 7)
	}
	text := []byte("private file sentinel: the build notes\n")
	src := t.TempDir()
	files := []struct {
		name string
		data []byte
	}{
		{"build-notes-sentinel.txt", text},
		{"sealed-blob-sentinel.bin", binary},
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, putFile(t, src, f.name, f.data))
	}

	id, err := Send(context.Background(), hub.settings, hub.deps(rel.transport, nil),
		Outgoing{To: "alpha/reader", From: "writer", Subject: subjectSentinel, Body: bodySentinel, Files: paths})
	if err != nil {
		t.Fatal(err)
	}
	if id == "" {
		t.Fatal("the send printed no id")
	}
	alphaAPI.recorder.await(t, "alpha to file the mail", func() bool { return len(alphaAPI.inbox("reader")) == 1 })
	got := alphaAPI.inbox("reader")[0]
	if !strings.HasPrefix(got.Body, bodySentinel) {
		t.Fatalf("the delivered body does not start with the sent body: %q", got.Body)
	}
	if strings.Contains(got.Body, "GC-MAIL-RELAY FILES") {
		t.Fatalf("the delivered body still carries the files block: %.200q", got.Body)
	}
	saved := savedFiles(t, got.Body)
	if len(saved) != len(files) {
		t.Fatalf("the delivered body names %d files, want %d: %q", len(saved), len(files), got.Body)
	}
	for i, f := range files {
		s := saved[i]
		if s.size != len(f.data) || s.sha256 != sha256Hex(f.data) {
			t.Fatalf("file %d is named with size %d and sha256 %s, want %d and %s", i, s.size, s.sha256, len(f.data), sha256Hex(f.data))
		}
		if filepath.Base(s.path) != f.name {
			t.Fatalf("file %d saved as %s, want the name %s", i, s.path, f.name)
		}
		if !strings.HasPrefix(s.path, alpha.settings.StateDir+string(filepath.Separator)) {
			t.Fatalf("file %d saved at %s, outside alpha's state folder %s", i, s.path, alpha.settings.StateDir)
		}
		data, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(data, f.data) {
			t.Fatalf("file %d at %s differs from the file sent", i, s.path)
		}
	}

	run.stop(t)
	store := rel.storeBytes()
	for _, f := range files {
		for _, secret := range [][]byte{[]byte(f.name), f.data} {
			if bytes.Contains(store, secret) {
				t.Fatalf("the relay store holds %.24q of a file in the clear", secret)
			}
		}
	}
}
