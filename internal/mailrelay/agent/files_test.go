package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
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
	// The recorder notes the key PUT before the relay commits it; the
	// published line is written only after the relay answers.
	alpha.log.await(t, "published ")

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

	// The log names each saved file by its name, size and sha256, and
	// carries no path, no file byte and no body.
	lines := alpha.log.lines("saved ")
	if len(lines) != len(files) {
		t.Fatalf("alpha logged %d saved lines, want %d: %q", len(lines), len(files), lines)
	}
	for i, f := range files {
		want := fmt.Sprintf("file=%q size=%d sha256=%s", f.name, len(f.data), sha256Hex(f.data))
		if !strings.Contains(lines[i], want) || !strings.Contains(lines[i], fmt.Sprintf("id=%q from=hub", id)) {
			t.Fatalf("saved line %q lacks %q", lines[i], want)
		}
	}
	for _, city := range []*cityFixture{hub, alpha} {
		log := city.log.String()
		for _, secret := range []string{string(text), bodySentinel, subjectSentinel, alpha.settings.StateDir, src} {
			if strings.Contains(log, secret) {
				t.Fatalf("%s log carries %.32q", city.id, secret)
			}
		}
	}
}

// attach is a file as a sender's agent carries it.
func attach(name string, data []byte) attachment {
	return attachment{name: name, size: len(data), sum: sha256.Sum256(data), data: data}
}

// receive has alpha take each sealed mail from hub, in order, through a
// scripted relay, and returns what it filed for reader.
func receive(t *testing.T, hub, alpha *cityFixture, mails ...envelope.Mail) []mail.Message {
	t.Helper()
	rel := newScriptedRelay()
	city := newCityAPI(t, "alpha", "reader")
	for i, m := range mails {
		rel.add(int64(i+1), seal(t, hub, alpha, m.ID, time.Now(), m))
	}
	run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
	city.recorder.await(t, "alpha to file every mail", func() bool { return len(city.inbox("reader")) == len(mails) })
	run.stop(t)
	return city.inbox("reader")
}

// filesMail is a mail from hub's writer to alpha's reader with body.
func filesMail(id, body string) envelope.Mail {
	return envelope.Mail{From: "writer", To: "reader", Subject: subjectSentinel, Body: body, ID: id}
}

// A file whose bytes do not match the sha256 its block states refuses the
// mail's files, all of them: none is saved, the body is filed with one
// sentence saying so, and the log names the file by name, size and the
// sha256 it stated.
func TestFilesWithAShaMismatchAreAllRefused(t *testing.T) {
	hub, alpha := pair(t)
	good := attach("good.txt", []byte("good file sentinel\n"))
	bad := attach("bad.bin", []byte{0, 1, 2, 3, 4, 5})
	stated := sha256.Sum256([]byte("other bytes"))
	body := carryFiles(bodySentinel, "m1", []attachment{good, bad})
	body = strings.Replace(body, hex.EncodeToString(bad.sum[:]), hex.EncodeToString(stated[:]), 1)

	got := receive(t, hub, alpha, filesMail("m1", body))[0]
	want := bodySentinel + "\n\nThe mail relay agent refused this mail's files: \"bad.bin\" did not match its sha256; no file was saved.\n"
	if got.Body != want {
		t.Fatalf("filed body %q, want %q", got.Body, want)
	}
	if _, err := os.Stat(filepath.Join(alpha.settings.StateDir, filesDir)); !os.IsNotExist(err) {
		t.Fatalf("a refused mail made the files folder: %v", err)
	}
	refused := alpha.log.lines("files-refused ")
	if len(refused) != 1 || !strings.Contains(refused[0], fmt.Sprintf(`reason=sha256-mismatch file="bad.bin" size=6 sha256=%x`, stated)) {
		t.Fatalf("files-refused log: %q", refused)
	}
	if saved := alpha.log.lines("saved "); len(saved) != 0 {
		t.Fatalf("alpha logged saved files: %q", saved)
	}
}

// refusedSend sends one mail with files from hub and returns the refusal;
// the relay must see no request and hub's state folder must not be made.
func refusedSend(t *testing.T, hub *cityFixture, body string, paths []string) error {
	t.Helper()
	rel := newScriptedRelay()
	_, err := Send(context.Background(), hub.settings, hub.deps(rel.transport(), nil),
		Outgoing{To: "alpha/reader", From: "writer", Subject: subjectSentinel, Body: body, Files: paths})
	if err == nil {
		t.Fatal("the send went through")
	}
	if !errors.Is(err, errUnfitMail) || strings.Contains(err.Error(), "\n") {
		t.Fatalf("refusal %q is not one sentence refusing the mail", err)
	}
	if reqs := rel.recorder.all(); len(reqs) != 0 {
		t.Fatalf("the relay saw %d requests for a refused mail", len(reqs))
	}
	if _, statErr := os.Stat(hub.settings.StateDir); !os.IsNotExist(statErr) {
		t.Fatalf("a refused mail made the state folder: %v", statErr)
	}
	return err
}

// A file over the bound refuses the mail before any request. The sentence
// says what does fit, and that larger files are not carried yet; the room
// it names is exact for one file.
func TestFilesOverTheBoundAreRefusedBeforeAnyRequest(t *testing.T) {
	hub, _ := pair(t)
	src := t.TempDir()
	big := putFile(t, src, "release.tar", bytes.Repeat([]byte{7}, 100*1024))
	err := refusedSend(t, hub, bodySentinel, []string{big})
	room := regexp.MustCompile(`room for about (\d+) bytes of files`).FindStringSubmatch(err.Error())
	if room == nil || !strings.Contains(err.Error(), "its files come to 102400 bytes") || !strings.HasSuffix(err.Error(), "larger files are not carried yet") {
		t.Fatalf("refusal %q does not say what fits and that larger files are not carried", err)
	}
	fit, _ := strconv.Atoi(room[1])
	if fit < 90*1024 {
		t.Fatalf("with a short body only %d bytes of files fit", fit)
	}
	id := strings.Repeat("I", 26)
	for _, n := range []int{fit, fit + 1} {
		path := putFile(t, t.TempDir(), "release.tar", bytes.Repeat([]byte{7}, n))
		body, err := withFiles(bodySentinel, id, []string{path})
		switch {
		case n == fit && (err != nil || len(body) > maxStoreBody):
			t.Fatalf("%d bytes, the room the refusal names, did not fit: %v, %d bytes", n, err, len(body))
		case n > fit && err == nil:
			t.Fatalf("%d bytes fit, past the room the refusal names", n)
		}
	}
}

// sizedFile makes the file at path size zero bytes long and returns path.
func sizedFile(t *testing.T, path string, size int) string {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, int64(size)); err != nil {
		t.Fatal(err)
	}
	return path
}

// roomNamed returns the room for files a refusal names, which must be below
// the total it refused.
func roomNamed(t *testing.T, err error, total int) int {
	t.Helper()
	m := regexp.MustCompile(`its files come to (\d+) bytes and.* has room for about (\d+) bytes of files`).FindStringSubmatch(err.Error())
	if m == nil || m[1] != strconv.Itoa(total) {
		t.Fatalf("refusal %q does not name %d bytes of files and the room for them", err, total)
	}
	room, _ := strconv.Atoi(m[2])
	if room >= total {
		t.Fatalf("the refusal of %d bytes of files names room for %d", total, room)
	}
	return room
}

// The room a refusal names really fits, with this body and this many files:
// files whose sizes add up to it fit however that total is split among
// them, and it is below the total refused. For one file it is the most that
// fits (read 7's two cases: one file of 10 MiB, two files of 50 KiB).
func TestTheRoomARefusalNamesFitsHoweverItIsSplit(t *testing.T) {
	hub, _ := pair(t)
	id := strings.Repeat("I", 26)
	t.Run("one file of 10 MiB with no body", func(t *testing.T) {
		src := t.TempDir()
		err := refusedSend(t, hub, "", []string{sizedFile(t, filepath.Join(src, "big.bin"), 10<<20)})
		room := roomNamed(t, err, 10<<20)
		path := filepath.Join(t.TempDir(), "big.bin")
		for _, n := range []int{room, room + 1} {
			body, err := withFiles("", id, []string{sizedFile(t, path, n)})
			switch {
			case n == room && (err != nil || len(body) > maxStoreBody):
				t.Fatalf("%d bytes, the room the refusal names, did not fit: %v, %d bytes", n, err, len(body))
			case n > room && err == nil:
				t.Fatalf("%d bytes fit, past the room the refusal names", n)
			}
		}
	})
	t.Run("two files of 50 KiB", func(t *testing.T) {
		src := t.TempDir()
		err := refusedSend(t, hub, bodySentinel, []string{
			sizedFile(t, filepath.Join(src, "a.bin"), 50<<10), sizedFile(t, filepath.Join(src, "b.bin"), 50<<10),
		})
		room := roomNamed(t, err, 100<<10)
		if !strings.Contains(err.Error(), "with this body and 2 files, a relay mail has room") {
			t.Errorf("refusal %q does not say the room is for this many files", err)
		}
		// read 7's split, then the first and last few hundred splits and
		// those around the middle: every remainder of a base64 group and of
		// a line, for each file.
		splits := []int{10001}
		for i := 0; i <= 300; i++ {
			splits = append(splits, i, room/2-150+i, room-i)
		}
		dir := t.TempDir()
		a, b := filepath.Join(dir, "a.bin"), filepath.Join(dir, "b.bin")
		for _, n := range splits {
			body, err := withFiles(bodySentinel, id, []string{sizedFile(t, a, n), sizedFile(t, b, room-n)})
			if err != nil || len(body) > maxStoreBody {
				t.Fatalf("files of %d and %d bytes, the %d bytes of room the refusal names, did not fit: %v", n, room-n, room, err)
			}
		}
	})
}

// Each file that cannot go refuses the whole mail in one sentence, before
// any request.
func TestSendRefusesUnfitFiles(t *testing.T) {
	hub, _ := pair(t)
	src := t.TempDir()
	ok := putFile(t, src, "ok.txt", []byte("ok"))
	other := t.TempDir()
	cases := []struct {
		name  string
		paths []string
		want  string
	}{
		{"missing", []string{ok, filepath.Join(src, "missing.txt")}, "cannot read the file"},
		{"a folder", []string{ok, other}, "is not a regular file"},
		{"a control character", []string{putFile(t, src, "bad\x01name", []byte("x"))}, "control character"},
		{"a backslash", []string{putFile(t, src, `a\b`, []byte("x"))}, "slash or a backslash"},
		{"two equal names", []string{ok, putFile(t, other, "ok.txt", []byte("other"))}, `two of its files are named "ok.txt"`},
		{"seventeen files", slices.Repeat([]string{ok}, maxFiles+1), "carries at most 16"},
	}
	if os.Geteuid() != 0 {
		locked := putFile(t, src, "locked.txt", []byte("x"))
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		cases = append(cases, struct {
			name  string
			paths []string
			want  string
		}{"unreadable", []string{locked}, "permission denied"})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := refusedSend(t, hub, bodySentinel, tc.paths); !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refusal %q does not say %q", err, tc.want)
			}
		})
	}
}

// Names from the far side are never paths. Each file lands in a numbered
// folder of its own inside its mail's folder, under its last name element
// or "file" when that is unfit; nothing is written elsewhere and an earlier
// mail's file of the same name is left as it was.
func TestHostileFileNamesAreSavedSafely(t *testing.T) {
	hub, alpha := pair(t)
	first := attach("notes.txt", []byte("first notes"))
	hostile := []attachment{
		attach("../escape", []byte("1")),
		attach("/abs/name", []byte("2")),
		attach(`dir\inner`, []byte("3")),
		attach("..", []byte("4")),
		attach("ctl\x1bname", []byte("5")),
		attach("notes.txt", []byte("second notes")),
		attach("notes.txt", []byte("third notes")),
		attach(strings.Repeat("n", 300), []byte("8")),
	}
	saved := []string{"escape", "name", "inner", "file", "file", "notes.txt", "notes.txt", "file"}
	got := receive(t, hub, alpha,
		filesMail("m1", carryFiles("first", "m1", []attachment{first})),
		filesMail("m2", carryFiles("second", "m2", hostile)))

	root := filepath.Join(alpha.settings.StateDir, filesDir)
	firstFiles := savedFiles(t, got[0].Body)
	if len(firstFiles) != 1 || firstFiles[0].path != filepath.Join(root, "hub", mailFolder("m1"), "1", "notes.txt") {
		t.Fatalf("first mail's files: %+v", firstFiles)
	}
	files := savedFiles(t, got[1].Body)
	if len(files) != len(hostile) {
		t.Fatalf("the second mail names %d files, want %d: %q", len(files), len(hostile), got[1].Body)
	}
	for i, f := range files {
		if want := filepath.Join(root, "hub", mailFolder("m2"), strconv.Itoa(i+1), saved[i]); f.path != want {
			t.Fatalf("file %d saved at %s, want %s", i, f.path, want)
		}
		if data, err := os.ReadFile(f.path); err != nil || !bytes.Equal(data, hostile[i].data) {
			t.Fatalf("file %d at %s: %q, %v", i, f.path, data, err)
		}
	}
	if data, err := os.ReadFile(firstFiles[0].path); err != nil || string(data) != "first notes" {
		t.Fatalf("the earlier mail's notes.txt now holds %q, %v", data, err)
	}
	// Every file under the files folder sits at hub/<mail>/<n>/<name>, owner
	// only, and no folder is open to group or others.
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		switch {
		case d.IsDir() && info.Mode().Perm() != privateDirMode:
			t.Errorf("folder %s has mode %#o", rel, info.Mode().Perm())
		case !d.IsDir() && (!info.Mode().IsRegular() || info.Mode().Perm() != privateFileMode || len(strings.Split(rel, string(filepath.Separator))) != 4):
			t.Errorf("file %s has mode %s", rel, info.Mode())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, outside := range []string{filepath.Join(root, "hub", "escape"), filepath.Join(root, "escape"), filepath.Join(alpha.settings.StateDir, "escape")} {
		if _, err := os.Lstat(outside); !os.IsNotExist(err) {
			t.Fatalf("%s exists: %v", outside, err)
		}
	}
}

// An older agent opens the mail as it always has: the body passes its text
// rules, fits its store, and carries the text, a sentence saying what follows
// and each file in base64 after its size, sha256 and name, which decode by
// hand to the files sent.
func TestOlderPeerFilesTheBlockAsText(t *testing.T) {
	hub, alpha := pair(t)
	rel := newRelayFixture(t, map[string]ed25519.PublicKey{"hub": hub.public(), "alpha": alpha.public()})
	run := start(t, alpha.settings, alpha.deps(rel.transport, newCityAPI(t, "alpha", "reader").transport()))
	// The recorder notes the key PUT before the relay commits it; the
	// published line is written only after the relay answers.
	alpha.log.await(t, "published ")
	src := t.TempDir()
	sent := map[string][]byte{"a.txt": []byte("text file\n"), "b.bin": bytes.Repeat([]byte{0, 255, 9}, 400)}
	id, err := Send(context.Background(), hub.settings, hub.deps(rel.transport, nil), Outgoing{
		To: "alpha/reader", From: "writer", Subject: subjectSentinel, Body: bodySentinel,
		Files: []string{putFile(t, src, "a.txt", sent["a.txt"]), putFile(t, src, "b.bin", sent["b.bin"])},
	})
	if err != nil {
		t.Fatal(err)
	}
	run.stop(t)
	posts := rel.recorder.matching("POST", "/envelopes")
	if len(posts) != 1 {
		t.Fatalf("hub posted %d envelopes", len(posts))
	}
	env, err := envelope.ParseEnvelope(posts[0].body)
	if err != nil {
		t.Fatal(err)
	}
	ring, err := loadKeyRing(alpha.settings.EncryptionKeysDir, "alpha", alpha.public())
	if err != nil {
		t.Fatal(err)
	}
	m, err := envelope.Open(env, "alpha", ring.private, "hub", hub.public(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if rule, bad := unfitText(m); bad || len(m.Body) > maxStoreBody {
		t.Fatalf("an older agent could not file the body: rule %q, %d bytes", rule.name, len(m.Body))
	}
	head := bodySentinel + "\n-----BEGIN GC-MAIL-RELAY FILES " + id + "-----\nThis mail carries 2 files."
	if !strings.HasPrefix(m.Body, head) || !strings.Contains(m.Body, "base64 -d") || !strings.HasSuffix(m.Body, "-----END GC-MAIL-RELAY FILES "+id+"-----\n") {
		t.Fatalf("the body an older agent files: %.400q", m.Body)
	}
	// Decode by hand, the way a reader would.
	found := map[string][]byte{}
	lines := strings.Split(m.Body, "\n")
	for i, line := range lines {
		fields := strings.SplitN(line, " ", 4)
		if fields[0] != "file" || len(fields) != 4 {
			continue
		}
		var b64 strings.Builder
		for _, more := range lines[i+1:] {
			if strings.HasPrefix(more, "file ") || strings.HasPrefix(more, "-----END") {
				break
			}
			b64.WriteString(more)
		}
		data, err := base64.StdEncoding.DecodeString(b64.String())
		if err != nil || strconv.Itoa(len(data)) != fields[1] || sha256Hex(data) != fields[2] {
			t.Fatalf("file %s does not decode to its size and sha256: %v", fields[3], err)
		}
		found[fields[3]] = data
	}
	if len(found) != len(sent) {
		t.Fatalf("decoded %d files, want %d", len(found), len(sent))
	}
	for name, data := range sent {
		if !bytes.Equal(found[name], data) {
			t.Fatalf("%s decodes to other bytes", name)
		}
	}
}

// A files block quoted from another mail carries that mail's id and is
// filed as text; nothing is saved.
func TestAQuotedFilesBlockStaysText(t *testing.T) {
	hub, alpha := pair(t)
	quoted := carryFiles("you sent:", "EARLIERMAIL", []attachment{attach("x.txt", []byte("x"))})
	got := receive(t, hub, alpha, filesMail("m1", quoted))[0]
	if got.Body != quoted {
		t.Fatalf("filed %q, want the body as sent", got.Body)
	}
	if _, err := os.Stat(filepath.Join(alpha.settings.StateDir, filesDir)); !os.IsNotExist(err) {
		t.Fatalf("a quoted block made the files folder: %v", err)
	}
}

// A mail whose filing is tried again finds its files saved by the first
// try: the folder is used again, the same body is filed once, and each file
// is logged as saved once.
func TestReceivedFilesSurviveAFilingRetry(t *testing.T) {
	hub, alpha := pair(t)
	rel := newScriptedRelay()
	city := newCityAPI(t, "alpha", "reader")
	files := []attachment{attach("one.txt", []byte("one")), attach("two.bin", []byte{2, 0, 2})}
	m := filesMail("m1", carryFiles(bodySentinel, "m1", files))
	rel.add(1, seal(t, hub, alpha, "m1", time.Now(), m))
	var failed atomic.Bool
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && failed.CompareAndSwap(false, true) {
			return nil, errors.New("connection reset by peer")
		}
		return city.transport().RoundTrip(req)
	})
	run := start(t, alpha.settings, alpha.deps(rel.transport(), api))
	city.recorder.await(t, "alpha to file the mail", func() bool { return len(city.inbox("reader")) == 1 })
	run.stop(t)
	if n := len(alpha.log.lines("file-failed ")); n == 0 {
		t.Fatal("the first filing did not fail")
	}
	got := savedFiles(t, city.inbox("reader")[0].Body)
	if len(got) != len(files) {
		t.Fatalf("filed body names %d files", len(got))
	}
	for i, f := range got {
		if data, err := os.ReadFile(f.path); err != nil || !bytes.Equal(data, files[i].data) {
			t.Fatalf("file %d: %q, %v", i, data, err)
		}
	}
	if saved := alpha.log.lines("saved "); len(saved) != len(files) {
		t.Fatalf("logged %d saved lines over two tries, want %d", len(saved), len(files))
	}
	left, _ := filepath.Glob(filepath.Join(alpha.settings.StateDir, filesDir, "hub", partialPrefix+"*"))
	if len(left) != 0 {
		t.Fatalf("unfinished folders left: %q", left)
	}
}

// The block a sender writes reads back to the same files, and the length
// the sender counts before reading any file is the length it writes.
func TestFilesBlockRoundTrip(t *testing.T) {
	id := "ROUNDTRIP"
	var files []attachment
	for i, n := range []int{0, 1, 56, 57, 58, 114, 1000} {
		files = append(files, attach(fmt.Sprintf("f%d name.txt", i), bytes.Repeat([]byte{byte(i + 1)}, n)))
	}
	for _, text := range []string{"", "body", "body\n"} {
		body := carryFiles(text, id, files)
		sized := make([]attachment, len(files))
		want := 0
		for i, f := range files {
			sized[i] = attachment{name: f.name, size: f.size}
			want += encodedLen(f.size)
		}
		if got := len(carryFiles(text, id, sized)) + want; got != len(body) {
			t.Fatalf("counted %d bytes, wrote %d", got, len(body))
		}
		gotText, block, found := splitFiles(body, id)
		if !found || gotText != text {
			t.Fatalf("split %q, %v", gotText, found)
		}
		back, refusal := parseFiles(block, id)
		if refusal != nil || len(back) != len(files) {
			t.Fatalf("parsed %d files, %+v", len(back), refusal)
		}
		for i := range files {
			if back[i].name != files[i].name || !bytes.Equal(back[i].data, files[i].data) {
				t.Fatalf("file %d came back as %q", i, back[i].name)
			}
		}
	}
}

// A block that does not read cleanly refuses every file.
func TestParseFilesRefusesBadBlocks(t *testing.T) {
	id := "BLOCK"
	one := attach("a.txt", []byte("hello"))
	good := carryFiles("", id, []attachment{one})
	_, block, _ := splitFiles(good, id)
	sum := hex.EncodeToString(one.sum[:])
	many := make([]attachment, maxFiles+1)
	for i := range many {
		many[i] = attach(fmt.Sprintf("f%d", i), []byte{byte(i)})
	}
	_, manyBlock, _ := splitFiles(carryFiles("", id, many), id)
	for _, tc := range []struct {
		name, block, code string
	}{
		{"no file", strings.Replace(block, "file 5 "+sum+" a.txt\naGVsbG8=\n", "", 1), "malformed"},
		{"no sentence", strings.Replace(block, "This mail carries 1 file.", "file 5 "+sum+" b.txt", 1), "malformed"},
		{"a size with a leading zero", strings.Replace(block, "file 5 ", "file 05 ", 1), "malformed"},
		{"a negative size", strings.Replace(block, "file 5 ", "file -5 ", 1), "malformed"},
		{"an upper-case sha256", strings.Replace(block, sum, strings.ToUpper(sum), 1), "malformed"},
		{"a short sha256", strings.Replace(block, sum, sum[:62], 1), "malformed"},
		{"bad base64", strings.Replace(block, "aGVsbG8=", "aGVsbG8", 1), "malformed"},
		{"another id at the end", strings.Replace(block, "END GC-MAIL-RELAY FILES "+id, "END GC-MAIL-RELAY FILES OTHER", 1), "malformed"},
		{"the wrong size", strings.Replace(block, "file 5 ", "file 4 ", 1), "size-mismatch"},
		{"the wrong sha256", strings.Replace(block, sum, strings.Repeat("0", 64), 1), "sha256-mismatch"},
		{"seventeen files", manyBlock, "too-many"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.block == block {
				t.Fatal("the case changed nothing")
			}
			files, refusal := parseFiles(tc.block, id)
			if refusal == nil || refusal.code != tc.code || files != nil {
				t.Fatalf("parsed %d files, refusal %+v, want %s", len(files), refusal, tc.code)
			}
		})
	}
	// A body that ends with this mail's end marker but has no start is a
	// malformed block, not text.
	body := "text\n" + filesEnd + id + markerTail + "\n"
	text, broken, found := splitFiles(body, id)
	if !found || text != body {
		t.Fatalf("split %q, %v", text, found)
	}
	if _, refusal := parseFiles(broken, id); refusal == nil || refusal.code != "malformed" {
		t.Fatalf("refusal %+v", refusal)
	}
}

func TestSavedNameAndMailFolder(t *testing.T) {
	for name, want := range map[string]string{
		"notes.txt": "notes.txt", "../up": "up", "/abs/path": "path", `win\dir\f`: "f", "..": "file",
		".": "file", "": "file", "dir/": "file", "a\x00b": "file", "\u2028": "file", "\xff": "file",
		strings.Repeat("x", 255): strings.Repeat("x", 255), strings.Repeat("x", 256): "file", "résumé v2.pdf": "résumé v2.pdf",
	} {
		if got := savedName(name); got != want {
			t.Errorf("savedName(%q) = %q, want %q", name, got, want)
		}
	}
	for id, plain := range map[string]bool{
		"ABCDEFGHIJKLMNOPQRSTUVWXYZ": true, "M1": true, strings.Repeat("A", 64): true,
		strings.Repeat("A", 65): false, "m1": false, strings.Repeat("a", 64): false,
		"M-1": false, "../x": false, "a/b": false, ".": false, "": false,
	} {
		got := mailFolder(id)
		if plain != (got == id) || !plain && (!strings.HasPrefix(got, "id-") || len(got) != 35) {
			t.Errorf("mailFolder(%q) = %q", id, got)
		}
	}
}

// Saving a received file never opens a file or folder that is already
// there, a link included, so nothing outside a fresh folder is written.
func TestWriteReceivedNeverOpensAnExistingFile(t *testing.T) {
	dir := t.TempDir()
	elsewhere := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "1"), privateDirMode); err != nil {
		t.Fatal(err)
	}
	kept := putFile(t, filepath.Join(dir, "1"), "name", []byte("kept"))
	if err := os.Symlink(elsewhere, filepath.Join(dir, "2")); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"1", "2"} {
		if _, err := writeReceived(filepath.Join(dir, sub), "name", []byte("new")); err == nil {
			t.Fatalf("wrote %s/name over what was there", sub)
		}
	}
	if data, err := os.ReadFile(kept); err != nil || string(data) != "kept" {
		t.Fatalf("the existing file now holds %q, %v", data, err)
	}
	if entries, err := os.ReadDir(elsewhere); err != nil || len(entries) != 0 {
		t.Fatalf("wrote through the link: %v, %v", entries, err)
	}
	// With the numbered folder new, the file itself must be new too.
	sub := filepath.Join(dir, "3")
	if err := os.Mkdir(sub, privateDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(kept, filepath.Join(sub, "name")); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(sub, "name"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err == nil {
		_ = f.Close()
		t.Fatal("O_EXCL opened through a link")
	}
}

// A mail set aside for an ambiguous recipient keeps its files: the late
// filing finds the folder the first try saved and files the same paths.
func TestSetAsideMailFilesItsFilesLate(t *testing.T) {
	hub, alpha := pair(t)
	rel := newScriptedRelay()
	clock := newTestClock()
	city := newSessionCity(t, "reader", "twin", "twin")
	late := attach("late.txt", []byte("late file sentinel"))
	held := mailTo("twin")
	held.Body = carryFiles(held.Body, "held", []attachment{late})
	rel.add(1, seal(t, hub, alpha, "held", clock.Now(), held))
	rel.add(2, seal(t, hub, alpha, "later", clock.Now(), mailTo("reader")))
	run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), city.transport())))
	rel.recorder.await(t, "the held mail to be set aside", func() bool {
		return slices.Contains(rel.recorder.reads(), 2) || clock.elapsed() > 6*time.Minute
	})
	run.stop(t)
	if lines := alpha.log.lines("set-aside "); len(lines) != 1 {
		t.Fatalf("set-aside log: %q", lines)
	}

	recovered := newSessionCity(t, "reader", "twin")
	again := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), recovered.transport())))
	alpha.log.await(t, "filed-late ")
	again.stop(t)
	inbox := recovered.inbox("twin")
	if len(inbox) != 1 {
		t.Fatalf("filed %d held mails", len(inbox))
	}
	got := savedFiles(t, inbox[0].Body)
	want := filepath.Join(alpha.settings.StateDir, filesDir, "hub", mailFolder("held"), "1", "late.txt")
	if len(got) != 1 || got[0].path != want || got[0].sha256 != hex.EncodeToString(late.sum[:]) {
		t.Fatalf("the late filing names %+v, want %s", got, want)
	}
	if data, err := os.ReadFile(want); err != nil || !bytes.Equal(data, late.data) {
		t.Fatalf("%s holds %q, %v", want, data, err)
	}
	if saved := alpha.log.lines("saved "); len(saved) != 1 {
		t.Fatalf("logged %d saved lines, want 1: %q", len(saved), saved)
	}
}

// filesUnder returns every file under root, by its path from root.
func filesUnder(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && path == root {
				return filepath.SkipDir
			}
			return err
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			out = append(out, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A mail the city refuses for good keeps none of the files its try saved,
// and a later mail under the same id is filed naming only its own files,
// with no file of the refused mail beside them (read 1's sequence).
func TestRefusedMailLeavesNoFilesAndASameIDMailFilesOnlyItsOwn(t *testing.T) {
	hub, alpha := pair(t)
	city := newSessionCity(t, "reader")
	rel := newScriptedRelay()
	a := attach("a.txt", []byte("file A"))
	b := attach("b.txt", []byte("file-B-secret"))
	refused := mailTo("nobody")
	refused.Body = carryFiles(refused.Body, "m-dup", []attachment{a, b})
	filed := mailTo("reader")
	filed.Body = carryFiles(filed.Body, "m-dup", []attachment{a})
	rel.add(1, seal(t, hub, alpha, "m-dup", time.Now(), refused))
	rel.add(2, seal(t, hub, alpha, "m-dup", time.Now(), filed))
	run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
	city.recorder.await(t, "alpha to file the second mail", func() bool { return len(city.inbox("reader")) == 1 })
	run.stop(t)
	if n := countDrops(alpha.log, "m-dup", "refused"); n != 1 {
		t.Fatalf("dropped the refused mail %d times: %q", n, alpha.log.lines("drop "))
	}
	root := filepath.Join(alpha.settings.StateDir, filesDir)
	want := filepath.Join(root, "hub", mailFolder("m-dup"), "1", "a.txt")
	got := savedFiles(t, city.inbox("reader")[0].Body)
	if len(got) != 1 || got[0].path != want {
		t.Fatalf("the filed mail names %+v, want only %s", got, want)
	}
	if left := filesUnder(t, root); len(left) != 1 || filepath.Join(root, left[0]) != want {
		t.Fatalf("files on disk: %q, want only the filed mail's a.txt", left)
	}
}

// The folder a mail's files were saved in is used again only when it holds
// exactly those files and nothing else: an extra numbered folder, an extra
// file in a numbered folder or an extra entry beside them is other content.
func TestSavedFolderIsReusedOnlyForExactlyTheSameFiles(t *testing.T) {
	files := []attachment{attach("a.txt", []byte("A")), attach("b.txt", []byte("B"))}
	for _, tc := range []struct {
		name  string
		extra func(t *testing.T, mailDir string)
	}{
		{"nothing more", func(*testing.T, string) {}},
		{"an extra numbered folder", func(t *testing.T, mailDir string) {
			if err := os.Mkdir(filepath.Join(mailDir, "3"), privateDirMode); err != nil {
				t.Fatal(err)
			}
			putFile(t, filepath.Join(mailDir, "3"), "c.txt", []byte("C"))
		}},
		{"an extra file in a numbered folder", func(t *testing.T, mailDir string) {
			putFile(t, filepath.Join(mailDir, "2"), "c.txt", []byte("C"))
		}},
		{"an extra entry beside the numbered folders", func(t *testing.T, mailDir string) {
			putFile(t, mailDir, "notes", []byte("C"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if _, fresh, refusal, err := saveFiles(root, "hub", "M1", files); err != nil || !fresh || refusal != nil {
				t.Fatalf("first save: fresh %v, refusal %+v, %v", fresh, refusal, err)
			}
			tc.extra(t, filepath.Join(root, "hub", mailFolder("M1")))
			paths, fresh, refusal, err := saveFiles(root, "hub", "M1", files)
			switch {
			case err != nil || fresh:
				t.Fatalf("second save: fresh %v, %v", fresh, err)
			case tc.name == "nothing more" && (refusal != nil || len(paths) != len(files)):
				t.Fatalf("the same files were not used again: %+v", refusal)
			case tc.name != "nothing more" && (refusal == nil || refusal.code != "conflict"):
				t.Fatalf("a folder with %s was used again: %q, %+v", tc.name, paths, refusal)
			}
		})
	}
}

// Two mails from one peer whose ids differ only in case are two mails: each
// saves its own files, and neither is refused or meets the other's folder,
// on a volume that folds case as on one that does not (read 3's sequence).
func TestMailIDsThatDifferOnlyInCaseKeepTheirOwnFiles(t *testing.T) {
	hub, alpha := pair(t)
	sent := map[string]attachment{
		"MailAlpha": attach("notes.txt", []byte("upper notes")),
		"mailalpha": attach("notes.txt", []byte("lower notes")),
	}
	got := receive(t, hub, alpha,
		filesMail("MailAlpha", carryFiles("MailAlpha", "MailAlpha", []attachment{sent["MailAlpha"]})),
		filesMail("mailalpha", carryFiles("mailalpha", "mailalpha", []attachment{sent["mailalpha"]})))
	if refused := alpha.log.lines("files-refused "); len(refused) != 0 {
		t.Fatalf("files refused: %q", refused)
	}
	paths := map[string]bool{}
	for _, m := range got {
		id, _, _ := strings.Cut(m.Body, "\n")
		files := savedFiles(t, m.Body)
		if len(files) != 1 {
			t.Fatalf("mail %s names %d files: %q", id, len(files), m.Body)
		}
		if data, err := os.ReadFile(files[0].path); err != nil || !bytes.Equal(data, sent[id].data) {
			t.Fatalf("mail %s's file at %s holds %q, %v", id, files[0].path, data, err)
		}
		paths[strings.ToLower(files[0].path)] = true
	}
	if len(paths) != 2 {
		t.Fatalf("the two mails' files share a folder under case folding: %v", paths)
	}
}

// Ids that differ only in case never get folder names that are equal under
// case folding, and the sending agent's own ids keep their readable name.
func TestMailFolderNamesNeverMeetUnderCaseFolding(t *testing.T) {
	for _, ids := range [][2]string{
		{"MailAlpha", "mailalpha"},
		{"M1", "m1"},
		{"ABC", "abc"},
		{"abc", "aBc"},
		{strings.Repeat("A", 64), strings.Repeat("a", 64)},
		{"ID-X", "id-x"},
	} {
		if a, b := mailFolder(ids[0]), mailFolder(ids[1]); strings.EqualFold(a, b) {
			t.Errorf("mailFolder(%q) = %q and mailFolder(%q) = %q meet under case folding", ids[0], a, ids[1], b)
		}
	}
	if id := rand.Text(); mailFolder(id) != id {
		t.Errorf("the sending agent's id %q is saved under %q", id, mailFolder(id))
	}
}

// Unfinished folders are found by a literal read of the one folder: a state
// folder whose path holds a glob character neither reaches a sibling path
// nor stops the sweep, and only that folder's own .partial- entries go
// (read 6's sequences).
func TestRemovePartialsReadsOnlyItsOwnFolder(t *testing.T) {
	for _, tc := range []struct{ dir, sibling string }{
		{"state[1]", "state1"}, {"dir[a]", "dira"}, {"city[1", ""},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			base := t.TempDir()
			cityDir := filepath.Join(base, tc.dir, filesDir, "hub")
			left := filepath.Join(cityDir, partialPrefix+"left")
			if err := os.MkdirAll(left, privateDirMode); err != nil {
				t.Fatal(err)
			}
			putFile(t, left, "half", []byte("half written"))
			kept := []string{
				putFile(t, cityDir, "notes", []byte("kept")),
				putFile(t, cityDir, ".partial", []byte("kept")),
			}
			if err := os.Mkdir(filepath.Join(cityDir, "M1"), privateDirMode); err != nil {
				t.Fatal(err)
			}
			kept = append(kept, putFile(t, filepath.Join(cityDir, "M1"), "a.txt", []byte("kept")))
			if tc.sibling != "" {
				other := filepath.Join(base, tc.sibling, filesDir, "hub")
				if err := os.MkdirAll(other, privateDirMode); err != nil {
					t.Fatal(err)
				}
				kept = append(kept, putFile(t, other, partialPrefix+"sibling", []byte("a sibling's")))
			}
			if err := removePartials(cityDir); err != nil {
				t.Fatalf("removePartials: %v", err)
			}
			if _, err := os.Lstat(left); !os.IsNotExist(err) {
				t.Fatalf("the unfinished folder is still there: %v", err)
			}
			for _, path := range kept {
				if data, err := os.ReadFile(path); err != nil || len(data) == 0 {
					t.Fatalf("%s was removed: %v", path, err)
				}
			}
		})
	}
}

// A state folder named state[1] receives a file and leaves the unfinished
// folder of the sibling path state1 as it was (G1's sequence).
func TestAGlobCharacterInTheStateFolderReachesNoSibling(t *testing.T) {
	hub, alpha := pair(t)
	alpha.settings.StateDir = filepath.Join(alpha.dir, "state[1]")
	siblingDir := filepath.Join(alpha.dir, "state1", filesDir, "hub")
	if err := os.MkdirAll(siblingDir, privateDirMode); err != nil {
		t.Fatal(err)
	}
	sibling := putFile(t, siblingDir, partialPrefix+"notes", []byte("a sibling's notes"))
	sent := attach("a.txt", []byte("received"))
	got := receive(t, hub, alpha, filesMail("M1", carryFiles(bodySentinel, "M1", []attachment{sent})))[0]
	files := savedFiles(t, got.Body)
	if len(files) != 1 {
		t.Fatalf("the filed mail names %d files: %q", len(files), got.Body)
	}
	if data, err := os.ReadFile(files[0].path); err != nil || !bytes.Equal(data, sent.data) {
		t.Fatalf("the saved file holds %q, %v", data, err)
	}
	if data, err := os.ReadFile(sibling); err != nil || string(data) != "a sibling's notes" {
		t.Fatalf("the sibling's unfinished folder was removed: %v", err)
	}
}

// sealedCopies returns the sealed copies of the mails a city set aside.
func sealedCopies(t *testing.T, alpha *cityFixture) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(alpha.settings.StateDir, "set-aside"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			out = append(out, e.Name())
		}
	}
	return out
}

// A mail whose files cannot be saved does not stop the mail after it: it is
// held and, at the hold limit, set aside with its sealed copy kept, and the
// plain mail after it is filed. The set-aside retry tries the save again,
// and files the mail with its file once the save can be made (G2's
// sequence).
func TestAMailWhoseFilesCannotBeSavedIsSetAside(t *testing.T) {
	hub, alpha := pair(t)
	if err := os.MkdirAll(alpha.settings.StateDir, privateDirMode); err != nil {
		t.Fatal(err)
	}
	// A plain file where the files folder belongs: no file can be saved.
	blocker := putFile(t, alpha.settings.StateDir, filesDir, []byte("not a folder"))
	rel := newScriptedRelay()
	clock := newTestClock()
	city := newCityAPI(t, "alpha", "reader")
	carried := attach("kept.txt", []byte("kept file sentinel"))
	withFile := mailTo("reader")
	withFile.Body = carryFiles(withFile.Body, "M1", []attachment{carried})
	rel.add(1, seal(t, hub, alpha, "M1", clock.Now(), withFile))
	rel.add(2, seal(t, hub, alpha, "M2", clock.Now(), mailTo("reader")))
	run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), city.transport())))
	rel.recorder.await(t, "the place to pass both mails", func() bool {
		return slices.Contains(rel.recorder.reads(), 2) || clock.elapsed() > 6*time.Minute
	})
	run.stop(t)
	if inbox := city.inbox("reader"); len(inbox) != 1 || inbox[0].Body != bodySentinel {
		t.Fatalf("filed %d mails, want only the plain mail; %d state-failed lines", len(inbox), len(alpha.log.lines("state-failed ")))
	}
	aside := alpha.log.lines("set-aside ")
	if len(aside) != 1 || !strings.Contains(aside[0], `id="M1"`) || !strings.Contains(aside[0], "reason=files-not-saved") {
		t.Fatalf("set-aside log: %q", aside)
	}
	if sealed := sealedCopies(t, alpha); len(sealed) != 1 {
		t.Fatalf("sealed copies kept: %q", sealed)
	}

	// The set-aside retry tries the save again; while it still cannot be
	// made, the sealed copy stays.
	again := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), city.transport())))
	alpha.log.await(t, "set-aside-retry-failed ")
	again.stop(t)
	if sealed := sealedCopies(t, alpha); len(sealed) != 1 || len(city.inbox("reader")) != 1 {
		t.Fatalf("after a failed retry: sealed copies %q, %d mails filed", sealed, len(city.inbox("reader")))
	}

	// Once the files can be saved, the late filing saves and names them.
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	last := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), city.transport())))
	alpha.log.await(t, "filed-late ")
	last.stop(t)
	var named []savedFile
	for _, m := range city.inbox("reader") {
		named = append(named, savedFiles(t, m.Body)...)
	}
	if len(named) != 1 || named[0].sha256 != sha256Hex(carried.data) {
		t.Fatalf("the late filing names %+v", named)
	}
	if data, err := os.ReadFile(named[0].path); err != nil || !bytes.Equal(data, carried.data) {
		t.Fatalf("%s holds %q, %v", named[0].path, data, err)
	}
	if sealed := sealedCopies(t, alpha); len(sealed) != 0 {
		t.Fatalf("the sealed copy stayed after the late filing: %q", sealed)
	}
}

// storeLimited is a city's mail API in front of a store that takes no body
// over maxStoreBody: it refuses a longer body the way such a city does.
func storeLimited(next http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/mail") {
			return next.RoundTrip(r)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		_ = r.Body.Close()
		var req struct {
			Body string `json:"body"`
		}
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, err
		}
		if len(req.Body) > maxStoreBody {
			return problemWith(http.StatusBadRequest, "invalid-request", mail.StoreSizeDetail)(r)
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		return next.RoundTrip(r)
	})
}

// receiveLimited has alpha take each sealed mail from hub, in order, and
// file it through a city whose store takes no body over maxStoreBody; a
// longer body is held and set aside on alpha's own clock. It returns what
// alpha filed for reader.
func receiveLimited(t *testing.T, hub, alpha *cityFixture, mails ...envelope.Mail) []mail.Message {
	t.Helper()
	rel := newScriptedRelay()
	city := newCityAPI(t, "alpha", "reader")
	clock := newTestClock()
	for i, m := range mails {
		rel.add(int64(i+1), seal(t, hub, alpha, m.ID, clock.Now(), m))
	}
	run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), storeLimited(city.transport()))))
	last := int64(len(mails))
	rel.recorder.await(t, "alpha to pass every mail", func() bool {
		return slices.Contains(rel.recorder.reads(), last) || clock.elapsed() > time.Duration(last)*6*time.Minute
	})
	run.stop(t)
	if aside := alpha.log.lines("set-aside "); len(aside) != 0 {
		t.Errorf("mails set aside: %q", aside)
	}
	return city.inbox("reader")
}

// textOf is a body text of n bytes in lines of 100.
func textOf(n int) string {
	return strings.Repeat(strings.Repeat("x", 99)+"\n", n/100) + strings.Repeat("x", n%100)
}

// pathOfLength returns an absolute folder path of exactly n bytes under a
// new temporary folder.
func pathOfLength(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	for n-len(dir) >= 2 {
		dir = filepath.Join(dir, strings.Repeat("s", min(200, n-len(dir)-1)))
	}
	if len(dir) != n {
		t.Fatalf("cannot make a %d-byte path under %s", n, t.TempDir())
	}
	return dir
}

// Every body the sending agent accepts is filed at or under the store's
// limit after a receiver whose state folder path is rewriteStateDir bytes
// long writes each saved file's path into it, against a city that refuses a
// longer body: the most text that goes with 1 and with 16 empty files, and
// the largest file that goes with no text, from the longest city id (read
// 2's first case, as a table).
func TestEveryAcceptedBodyFitsTheStoreAfterTheReceiversRewrite(t *testing.T) {
	hub, alpha := newCityFixture(t, strings.Repeat("h", 40)), newCityFixture(t, "alpha")
	alpha.pin(hub)
	hub.pin(alpha)
	hub.keygen()
	alpha.keygen()
	alpha.settings.StateDir = pathOfLength(t, rewriteStateDir)
	src := t.TempDir()
	var empty []string
	for i := range maxFiles {
		empty = append(empty, putFile(t, src, fmt.Sprintf("e%02d.bin", i+1), nil))
	}
	// most returns the largest n for which fits(n) holds, fits(0) being true.
	most := func(fits func(n int) bool) int {
		lo, hi := 0, maxStoreBody
		for lo < hi {
			if mid := (lo + hi + 1) / 2; fits(mid) {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		return lo
	}
	type sent struct {
		name  string
		text  string
		paths []string
	}
	var cases []sent
	for _, k := range []int{1, maxFiles} {
		n := most(func(n int) bool { _, err := withFiles(textOf(n), rand.Text(), empty[:k]); return err == nil })
		cases = append(cases, sent{fmt.Sprintf("the most text with %s", fileCount(k)), textOf(n), empty[:k]})
	}
	size := most(func(n int) bool {
		path := filepath.Join(t.TempDir(), "big.bin")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, int64(n)); err != nil {
			t.Fatal(err)
		}
		_, err := withFiles("", rand.Text(), []string{path})
		return err == nil
	})
	cases = append(cases, sent{"the largest file with no text", "", []string{putFile(t, src, "big.bin", bytes.Repeat([]byte{9}, size))}})

	var mails []envelope.Mail
	files := map[string]int{}
	for _, c := range cases {
		id := rand.Text()
		body, err := withFiles(c.text, id, c.paths)
		if err != nil || len(body) > maxStoreBody || mail.CheckStoreArgs(c.name, body) != nil {
			t.Fatalf("%s: the sending agent refuses its own body: %v, %d bytes", c.name, err, len(body))
		}
		mails = append(mails, envelope.Mail{From: "writer", To: "reader", Subject: c.name, Body: body, ID: id})
		files[c.name] = len(c.paths)
	}
	got := receiveLimited(t, hub, alpha, mails...)
	if len(got) != len(cases) {
		t.Fatalf("filed %d of %d mails", len(got), len(cases))
	}
	for _, m := range got {
		if len(m.Body) > maxStoreBody || len(savedFiles(t, m.Body)) != files[m.Subject] {
			t.Errorf("%s: filed %d bytes naming %d files", m.Subject, len(m.Body), len(savedFiles(t, m.Body)))
		}
	}
}

// Every refused body is at or under the store's limit, however the body a
// peer sealed at that limit ends, and its sentence quotes no unbounded name
// (read 2's second case, as a table).
func TestEveryRefusedBodyFitsTheStore(t *testing.T) {
	hub, alpha := pair(t)
	long := attach(strings.Repeat(`"`, 300), []byte("named with quotes"))
	stated := sha256.Sum256([]byte("other bytes"))
	tails := map[string]func(id string) string{
		"an end marker with no start": func(id string) string { return "\n" + filesEnd + id + markerTail + "\n" },
		"a block too small to read": func(id string) string {
			return "\n" + filesBegin + id + markerTail + "\n" + filesEnd + id + markerTail + "\n"
		},
		"a long quoted name with the wrong sha256": func(id string) string {
			_, block, _ := splitFiles(carryFiles("", id, []attachment{long}), id)
			return "\n" + strings.Replace(block, hex.EncodeToString(long.sum[:]), hex.EncodeToString(stated[:]), 1)
		},
	}
	var mails []envelope.Mail
	for name, tail := range tails {
		id := fmt.Sprintf("R%d", len(mails)+1)
		end := tail(id)
		body := textOf(maxStoreBody-len(end)) + end
		if len(body) != maxStoreBody {
			t.Fatalf("%s: built %d bytes", name, len(body))
		}
		mails = append(mails, envelope.Mail{From: "writer", To: "reader", Subject: name, Body: body, ID: id})
	}
	got := receiveLimited(t, hub, alpha, mails...)
	if len(got) != len(mails) {
		t.Fatalf("filed %d of %d refused mails", len(got), len(mails))
	}
	for _, m := range got {
		if len(m.Body) > maxStoreBody {
			t.Errorf("%s: filed %d bytes", m.Subject, len(m.Body))
		}
		if strings.Contains(m.Body, strings.Repeat(`\"`, 2)) {
			t.Errorf("%s: the refusal quotes the peer's name as sent", m.Subject)
		}
	}
	if n := len(alpha.log.lines("files-refused ")); n != len(mails) {
		t.Fatalf("logged %d refusals, want %d", n, len(mails))
	}
}

// The room each file keeps is what the receiver's line for an empty file
// adds over its entry, to the byte, at the longest city id, a digest folder
// name, the largest file number and a state folder path of rewriteStateDir
// bytes.
func TestFileRewriteRoomCoversTheReceiversLine(t *testing.T) {
	if !envelope.ValidCityID(strings.Repeat("a", maxSenderCity)) || envelope.ValidCityID(strings.Repeat("a", maxSenderCity+1)) {
		t.Fatalf("the longest relay city id is not %d bytes", maxSenderCity)
	}
	if len(mailFolder("not plain")) != maxRewriteFolder || len(mailFolder(rand.Text())) > maxRewriteFolder {
		t.Fatalf("a mail's folder name is longer than %d bytes", maxRewriteFolder)
	}
	if len(strconv.Itoa(maxFiles)) != maxFileNumber {
		t.Fatalf("file numbers run past %d digits", maxFileNumber)
	}
	f := attach("name.bin", nil)
	var entry string
	for _, line := range strings.SplitAfter(carryFiles("", "ID", []attachment{f}), "\n") {
		if strings.HasPrefix(line, fileLine) {
			entry = line
		}
	}
	state := "/" + strings.Repeat("s", rewriteStateDir-1)
	path := filepath.Join(state, filesDir, strings.Repeat("c", maxSenderCity), mailFolder("not plain"), strconv.Itoa(maxFiles), f.name)
	line := strings.TrimPrefix(deliveredBody("", []string{path}, []attachment{f}), "Files (1), saved by the mail relay agent:\n")
	if grow := len(line) - len(entry); grow != fileRewriteRoom {
		t.Fatalf("the receiver's line %q adds %d bytes over the entry %q, want %d", line, grow, entry, fileRewriteRoom)
	}
}

// loggedFile matches the quoted name a log line gives a file.
var loggedFile = regexp.MustCompile(` file=("(?:[^"\\]|\\.)*")`)

// A peer's file name reaches the log only as the name the file is saved
// under: bounded in length, quoted and never a path, for a saved file and
// for a refused one (read 4's names). A name the volume refused is logged as
// sent= too, cut and quoted alike: TestARefusedNameIsSavedUnderAPlainOne.
func TestPeerFileNamesAreLoggedBounded(t *testing.T) {
	hub, alpha := pair(t)
	long := strings.Repeat("n", 300)
	saved := []attachment{attach("dir/inner.txt", []byte("1")), attach(long, []byte("2")), attach(`up\..\x`, []byte("3"))}
	bad := attach("bad/"+strings.Repeat("b", 300), []byte("4"))
	stated := sha256.Sum256([]byte("other bytes"))
	refused := carryFiles("refused", "M2", []attachment{bad})
	refused = strings.Replace(refused, hex.EncodeToString(bad.sum[:]), hex.EncodeToString(stated[:]), 1)
	receive(t, hub, alpha, filesMail("M1", carryFiles("saved", "M1", saved)), filesMail("M2", refused))
	lines := append(alpha.log.lines("saved "), alpha.log.lines("files-refused ")...)
	want := []string{"inner.txt", unnamedFile, "x", unnamedFile}
	if len(lines) != len(want) {
		t.Fatalf("logged %d file lines, want %d: %q", len(lines), len(want), lines)
	}
	for i, line := range lines {
		m := loggedFile.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("line %q names no file", line)
		}
		name, err := strconv.Unquote(m[1])
		if err != nil || name != want[i] || len(name) > maxFileName || strings.ContainsAny(name, `/\`) {
			t.Fatalf("line %q logs the file as %q, want %q", line, name, want[i])
		}
	}
	for _, raw := range []string{"dir/", long, "bad/", `up\\..`} {
		if strings.Contains(alpha.log.String(), raw) {
			t.Fatalf("the log carries %.40q of a peer's file name", raw)
		}
	}
}

// awaitAny returns the first log line that starts with one of the prefixes,
// waking on each write until one does.
func awaitAny(t testing.TB, b *syncBuffer, prefixes ...string) string {
	t.Helper()
	var found string
	awaitLog(t, b, fmt.Sprintf("a log line starting with one of %q", prefixes), func() bool {
		for _, prefix := range prefixes {
			if lines := b.lines(prefix); len(lines) > 0 {
				found = lines[0]
				return true
			}
		}
		return false
	})
	return found
}

// awaitLog waits until cond holds, checking it again on each write to the
// log.
func awaitLog(t testing.TB, b *syncBuffer, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(testTimeout)
	for !cond() {
		b.mu.Lock()
		written := b.signal()
		b.mu.Unlock()
		select {
		case <-written:
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// A set-aside mail whose saved file the agent cannot read for a moment is
// not refused: the late filing fails and the sealed copy stays, and once the
// file reads again the mail is filed naming it (G3's sequence).
func TestAnUnreadableSavedFileIsRetriedNotRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file of any mode")
	}
	hub, alpha := pair(t)
	rel := newScriptedRelay()
	clock := newTestClock()
	city := newSessionCity(t, "reader", "twin", "twin")
	late := attach("late.txt", []byte("late file sentinel"))
	held := mailTo("twin")
	held.Body = carryFiles(held.Body, "HELD", []attachment{late})
	rel.add(1, seal(t, hub, alpha, "HELD", clock.Now(), held))
	run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), city.transport())))
	rel.recorder.await(t, "the held mail to be set aside", func() bool {
		return slices.Contains(rel.recorder.reads(), 1) || clock.elapsed() > 6*time.Minute
	})
	run.stop(t)
	if sealed := sealedCopies(t, alpha); len(sealed) != 1 {
		t.Fatalf("sealed copies: %q; set-aside log %q", sealed, alpha.log.lines("set-aside "))
	}
	saved := filepath.Join(alpha.settings.StateDir, filesDir, "hub", mailFolder("HELD"), "1", "late.txt")
	if err := os.Chmod(saved, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(saved, privateFileMode) })

	recovered := newSessionCity(t, "reader", "twin")
	again := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), recovered.transport())))
	awaitAny(t, alpha.log, "set-aside-retry-failed ", "filed-late ")
	again.stop(t)
	if inbox := recovered.inbox("twin"); len(inbox) != 0 {
		t.Fatalf("filed while its saved file could not be read: %q", inbox[0].Body)
	}
	if sealed := sealedCopies(t, alpha); len(sealed) != 1 {
		t.Fatalf("the sealed copy was not kept: %q", sealed)
	}

	if err := os.Chmod(saved, privateFileMode); err != nil {
		t.Fatal(err)
	}
	last := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), recovered.transport())))
	alpha.log.await(t, "filed-late ")
	last.stop(t)
	inbox := recovered.inbox("twin")
	if len(inbox) != 1 {
		t.Fatalf("filed %d held mails", len(inbox))
	}
	if got := savedFiles(t, inbox[0].Body); len(got) != 1 || got[0].path != saved || got[0].sha256 != sha256Hex(late.data) {
		t.Fatalf("the late filing names %+v, want %s: %q", got, saved, inbox[0].Body)
	}
	if sealed := sealedCopies(t, alpha); len(sealed) != 0 {
		t.Fatalf("the sealed copy stayed after the late filing: %q", sealed)
	}
}

// putFiles puts each file in a new folder, for a send to read, and returns
// their paths.
func putFiles(t *testing.T, files []attachment) []string {
	t.Helper()
	dir := t.TempDir()
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = putFile(t, dir, f.name, f.data)
	}
	return paths
}

// listHub puts hub on the wake list of a recipient in alpha, whose mail city
// files: the list decides each turn asked for that recipient's mail.
func listHub(alpha *cityFixture, city *cityAPI, recipient string) {
	alpha.gc.lists = map[string][]string{recipient: {"city:hub"}}
	alpha.gc.mailTo = city.recipientOf
}

// wantFilesAndOneWake checks that the mail alpha filed for recipient has both
// things it was sent with: it names every file, each saved with its own
// bytes, and it is the one mail alpha asked a turn for, which the recipient's
// wake list gave.
func wantFilesAndOneWake(t *testing.T, alpha *cityFixture, recipient string, got mail.Message, files []attachment) {
	t.Helper()
	saved := savedFiles(t, got.Body)
	if len(saved) != len(files) || strings.Contains(got.Body, "GC-MAIL-RELAY FILES") {
		t.Errorf("the filed mail names %d files, want %d in place of the files block: %.300q", len(saved), len(files), got.Body)
	} else {
		for i, f := range files {
			data, err := os.ReadFile(saved[i].path)
			if err != nil || !bytes.Equal(data, f.data) || filepath.Base(saved[i].path) != f.name || saved[i].size != f.size || saved[i].sha256 != hex.EncodeToString(f.sum[:]) {
				t.Errorf("file %d, sent as %s with %d bytes, is filed as %+v holding %d bytes: %v", i+1, f.name, f.size, saved[i], len(data), err)
			}
		}
	}
	if cmds := alpha.gc.commands(); len(cmds) != 1 || !isWakeRequest(cmds[0], "hub", got.ID) {
		t.Errorf("gc commands %q, want one wake request for %s", cmds, got.ID)
	}
	if woken := alpha.gc.wokenRecipients(); !slices.Equal(woken, []string{recipient}) {
		t.Errorf("woken %q, want only %s", woken, recipient)
	}
}

// deliverWithNotify sends one mail with files and notify set from hub to
// alpha's reader, whose wake list names hub, through a real relay and into a
// store that takes no body over maxStoreBody. It returns the mail alpha filed
// once alpha has asked its turn, which it does beside passing the mail.
func deliverWithNotify(t *testing.T, body string, files []attachment) (*cityFixture, mail.Message) {
	t.Helper()
	hub, alpha, rel := sendPair(t)
	city := newCityAPI(t, "alpha", "reader")
	listHub(alpha, city, "reader")
	_, err := Send(context.Background(), hub.settings, hub.deps(rel.transport, nil),
		Outgoing{To: "alpha/reader", From: "writer", Subject: subjectSentinel, Body: body, Notify: true, Files: putFiles(t, files)})
	if err != nil {
		t.Fatal(err)
	}
	run := start(t, alpha.settings, alpha.deps(rel.transport, storeLimited(city.transport())))
	rel.recorder.await(t, "alpha to pass the mail", func() bool {
		return slices.ContainsFunc(rel.recorder.reads(), func(after int64) bool { return after > 0 })
	})
	alpha.log.await(t, "told ")
	run.stop(t)
	inbox := city.inbox("reader")
	if len(inbox) != 1 {
		t.Fatalf("alpha filed %d mails: %q", len(inbox), alpha.log.lines("drop "))
	}
	return alpha, inbox[0]
}

// One mail sent with both files and notify arrives with both: every file
// saved and named in the filed mail, and one turn asked for that mail.
func TestAMailWithFilesAndNotifyArrivesWithBoth(t *testing.T) {
	files := []attachment{
		attach("notes.txt", []byte("the build notes\n")),
		attach("blob.bin", bytes.Repeat([]byte{0, 255, 9}, 1000)),
	}
	alpha, got := deliverWithNotify(t, bodySentinel, files)
	if !strings.HasPrefix(got.Body, bodySentinel) {
		t.Errorf("the filed body does not start with the sent body: %.300q", got.Body)
	}
	wantFilesAndOneWake(t, alpha, "reader", got, files)
}

// fullRoom is the size of the largest file a mail with no body text carries.
const fullRoom = 96531

// Notify takes no room from the files: with it set, a file of fullRoom bytes
// goes with an empty body and arrives with the turn request, and one byte
// more is refused in the same words as without it, before any request.
func TestNotifyTakesNoRoomFromFiles(t *testing.T) {
	hub, _ := pair(t)
	over := []string{sizedFile(t, filepath.Join(t.TempDir(), "big.bin"), fullRoom+1)}
	plain := refusedSend(t, hub, "", over)
	if room := roomNamed(t, plain, fullRoom+1); room != fullRoom {
		t.Fatalf("the refusal names room for %d bytes, want %d", room, fullRoom)
	}
	rel := newScriptedRelay()
	_, err := Send(context.Background(), hub.settings, hub.deps(rel.transport(), nil),
		Outgoing{To: "alpha/reader", From: "writer", Subject: subjectSentinel, Notify: true, Files: over})
	if err == nil || err.Error() != plain.Error() || len(rel.recorder.all()) != 0 {
		t.Fatalf("with notify, one byte over the room gave %v after %d requests, want %q before any", err, len(rel.recorder.all()), plain)
	}

	full := []attachment{attach("big.bin", bytes.Repeat([]byte{7}, fullRoom))}
	alpha, got := deliverWithNotify(t, "", full)
	wantFilesAndOneWake(t, alpha, "reader", got, full)
}

// sentWire has hub send m to alpha at the time now gives, and returns the
// envelope hub posts, as a relay hands it on.
func sentWire(t *testing.T, hub, alpha *cityFixture, now func() time.Time, m Outgoing) []byte {
	t.Helper()
	ring, err := loadKeyRing(alpha.settings.EncryptionKeysDir, alpha.id, alpha.public())
	if err != nil {
		t.Fatal(err)
	}
	posted := newRecorder()
	deps := hub.deps(posted.wrap(handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write(ring.newestWire)
	})}), nil)
	deps.Now = now
	if _, err := Send(context.Background(), hub.settings, deps, m); err != nil {
		t.Fatal(err)
	}
	posts := posted.matching(http.MethodPost, "/envelopes")
	if len(posts) != 1 {
		t.Fatalf("hub posted %d envelopes", len(posts))
	}
	return posts[0].body
}

// A mail sent with both files and notify, set aside for an ambiguous
// recipient and filed by the hourly retry, is late but whole: it names every
// file, and its one turn is asked for when it is filed, not before.
func TestSetAsideMailWithFilesAndNotifyIsFiledLateWithBoth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		// The held read outlasts the hour, so the retry files the mail.
		alpha.settings.Wait, alpha.settings.RequestLimit = 2*time.Hour, 3*time.Hour
		clock := newTestClock()
		files := []attachment{attach("late.txt", []byte("late file")), attach("late.bin", bytes.Repeat([]byte{0, 255}, 700))}
		rel := newScriptedRelay()
		rel.add(1, sentWire(t, hub, alpha, clock.Now, Outgoing{
			To: "alpha/twin", From: "writer", Subject: subjectSentinel, Body: bodySentinel, Notify: true, Files: putFiles(t, files),
		}))
		ambiguous, fixed := newSessionCity(t, "twin", "twin"), newSessionCity(t, "twin")
		listHub(alpha, fixed.cityAPI, "twin")
		var resolved atomic.Bool
		city := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if resolved.Load() {
				return fixed.transport().RoundTrip(r)
			}
			return ambiguous.transport().RoundTrip(r)
		})
		run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), city)))
		rel.recorder.await(t, "the mail to be set aside", func() bool {
			return slices.Contains(rel.recorder.reads(), 1) || clock.elapsed() > 6*time.Minute
		})
		synctest.Wait()
		if aside := alpha.log.lines("set-aside "); len(aside) != 1 {
			t.Fatalf("set-aside log: %q", aside)
		}
		if cmds := alpha.gc.commands(); len(cmds) != 0 {
			t.Fatalf("gc commands %q for a mail that is not filed", cmds)
		}
		resolved.Store(true)
		<-time.After(time.Hour)
		synctest.Wait()
		run.stop(t)
		inbox := fixed.inbox("twin")
		if len(inbox) != 1 || len(alpha.log.lines("filed-late ")) != 1 {
			t.Fatalf("the retry filed %d mails: %q", len(inbox), alpha.log.lines("filed-late "))
		}
		wantFilesAndOneWake(t, alpha, "twin", inbox[0], files)
	})
}

// refusedNames are two names the sender may send and a macOS volume does not
// take: each holds a code point the volume does not know.
var refusedNames = []string{"report\u0378.txt", "plan\ufffe.txt"}

// skipIfVolumeTakes skips a test of a volume's own refusal on a volume that
// takes the names, as most of Linux's do.
func skipIfVolumeTakes(t *testing.T, names ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateFileMode)
		if err == nil {
			_ = f.Close()
			t.Skipf("this volume takes the name %q", name)
		}
	}
}

// deliverRefusedNames has alpha take M1, which carries a file under each of
// refusedNames and one under a plain name, and the plain mail M2 behind it,
// on a test clock. It returns alpha, its city and the time both took.
func deliverRefusedNames(t *testing.T) (*cityFixture, *cityAPI, []attachment, time.Duration) {
	t.Helper()
	hub, alpha := pair(t)
	rel, clock := newScriptedRelay(), newTestClock()
	city := newCityAPI(t, "alpha", "reader")
	files := []attachment{
		attach(refusedNames[0], []byte("first refused")),
		attach("plain.txt", []byte("plain")),
		attach(refusedNames[1], []byte("second refused")),
	}
	carrier := mailTo("reader")
	carrier.Body = carryFiles(carrier.Body, "M1", files)
	rel.add(1, seal(t, hub, alpha, "M1", clock.Now(), carrier))
	rel.add(2, seal(t, hub, alpha, "M2", clock.Now(), mailTo("reader")))
	run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), city.transport())))
	rel.recorder.await(t, "the place to pass both mails", func() bool {
		return slices.Contains(rel.recorder.reads(), 2) || clock.elapsed() > 6*time.Minute
	})
	run.stop(t)
	return alpha, city, files, clock.elapsed()
}

// wantRefusedNamesDelivered checks that both mails of deliverRefusedNames
// were filed with no hold, M1 with its text, its files under plain names and
// the names they were sent under.
func wantRefusedNamesDelivered(t *testing.T, alpha *cityFixture, city *cityAPI, files []attachment, took time.Duration) {
	t.Helper()
	inbox := city.inbox("reader")
	if aside := alpha.log.lines("set-aside "); len(inbox) != 2 || took > time.Minute || len(aside) != 0 {
		t.Fatalf("filed %d of 2 mails after %s; set aside: %q; failed saves: %q", len(inbox), took, aside, alpha.log.lines("files-failed "))
	}
	body := inbox[0].Body
	if !strings.HasPrefix(body, bodySentinel+"\n") || inbox[1].Body != bodySentinel {
		t.Fatalf("filed bodies %q and %q", body, inbox[1].Body)
	}
	got := savedFiles(t, body)
	if len(got) != len(files) {
		t.Fatalf("the filed body names %d files, want %d: %q", len(got), len(files), body)
	}
	mailDir := filepath.Join(alpha.settings.StateDir, filesDir, "hub", mailFolder("M1"))
	for i, name := range []string{unnamedFile, "plain.txt", unnamedFile} {
		if want := filepath.Join(mailDir, strconv.Itoa(i+1), name); got[i].path != want {
			t.Fatalf("file %d saved at %s, want %s", i+1, got[i].path, want)
		}
		if data, err := os.ReadFile(got[i].path); err != nil || !bytes.Equal(data, files[i].data) {
			t.Fatalf("file %d holds %q, %v", i+1, data, err)
		}
	}
	saved := alpha.log.lines("saved ")
	if len(saved) != len(files) {
		t.Fatalf("logged %d saved lines, want %d: %q", len(saved), len(files), saved)
	}
	for i, f := range files {
		sent := fmt.Sprintf("sent as %q", f.name)
		if renamed := i != 1; strings.Contains(body, sent) != renamed || strings.Contains(saved[i], fmt.Sprintf("sent=%q", f.name)) != renamed {
			t.Fatalf("file %d: want its sent name told only if it was saved under another; body %q, log %q", i+1, body, saved[i])
		}
	}
}

// A file name the receiver's own disk refuses holds up no mail: the file is
// saved under a plain name, the mail is filed with its text and the name the
// file was sent under, and the mail behind it is filed at once.
func TestANameTheVolumeRefusesHoldsNoLaterMail(t *testing.T) {
	skipIfVolumeTakes(t, refusedNames...)
	alpha, city, files, took := deliverRefusedNames(t)
	wantRefusedNamesDelivered(t, alpha, city, files, took)
}

// refuseCreates makes every create of a received file whose name refused
// picks fail with errno, until the test ends.
func refuseCreates(t *testing.T, errno syscall.Errno, refused func(name string) bool) {
	t.Helper()
	create := openFile
	t.Cleanup(func() { openFile = create })
	openFile = func(path string, flag int, perm fs.FileMode) (*os.File, error) {
		if refused(filepath.Base(path)) {
			return nil, &fs.PathError{Op: "open", Path: path, Err: errno}
		}
		return create(path, flag, perm)
	}
}

// The errors a volume refuses a name with, on any volume: the mail is
// delivered as on a macOS disk.
func TestARefusedNameIsSavedUnderAPlainOne(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EILSEQ, syscall.EINVAL, syscall.ENAMETOOLONG} {
		t.Run(errno.Error(), func(t *testing.T) {
			refuseCreates(t, errno, func(name string) bool { return slices.Contains(refusedNames, name) })
			alpha, city, files, took := deliverRefusedNames(t)
			wantRefusedNamesDelivered(t, alpha, city, files, took)
		})
	}
}

// A disk that is full or broken is no refusal of a name, and neither is an
// error the plain name meets too: the mail is held and set aside as before,
// and nothing of it is saved.
func TestADiskFaultIsNoRefusedName(t *testing.T) {
	sentOnly := func(name string) bool { return slices.Contains(refusedNames, name) }
	every := func(string) bool { return true }
	for _, tc := range []struct {
		errno   syscall.Errno
		refused func(string) bool
	}{{syscall.ENOSPC, sentOnly}, {syscall.EIO, sentOnly}, {syscall.EROFS, sentOnly}, {syscall.EILSEQ, every}, {syscall.EINVAL, every}, {syscall.ENAMETOOLONG, every}} {
		t.Run(tc.errno.Error(), func(t *testing.T) {
			refuseCreates(t, tc.errno, tc.refused)
			alpha, city, _, _ := deliverRefusedNames(t)
			aside := alpha.log.lines("set-aside ")
			if len(aside) != 1 || !strings.Contains(aside[0], `id="M1"`) || !strings.Contains(aside[0], "reason=files-not-saved") {
				t.Fatalf("set-aside log: %q", aside)
			}
			if inbox := city.inbox("reader"); len(inbox) != 1 || inbox[0].Body != bodySentinel {
				t.Fatalf("filed %d mails, want only the plain mail", len(inbox))
			}
			if left := filesUnder(t, filepath.Join(alpha.settings.StateDir, filesDir)); len(left) != 0 {
				t.Fatalf("files left of a mail that was not saved: %q", left)
			}
		})
	}
}

// A second try of a mail finds the file its first try saved under a plain
// name, and names the same paths.
func TestAFileSavedUnderAPlainNameIsUsedAgain(t *testing.T) {
	refuseCreates(t, syscall.EILSEQ, func(name string) bool { return slices.Contains(refusedNames, name) })
	root := t.TempDir()
	files := []attachment{attach("a.txt", []byte("A")), attach(refusedNames[0], []byte("B"))}
	first, fresh, refusal, err := saveFiles(root, "hub", "M1", files)
	if err != nil || !fresh || refusal != nil {
		t.Fatalf("first save: fresh %v, refusal %+v, %v", fresh, refusal, err)
	}
	second, fresh, refusal, err := saveFiles(root, "hub", "M1", files)
	if err != nil || fresh || refusal != nil || !slices.Equal(first, second) || filepath.Base(second[1]) != unnamedFile {
		t.Fatalf("second save: %q after %q, fresh %v, refusal %+v, %v", second, first, fresh, refusal, err)
	}
	files[1] = attach(refusedNames[0], []byte("C"))
	if _, _, refusal, err := saveFiles(root, "hub", "M1", files); err != nil || refusal == nil || refusal.code != "conflict" {
		t.Fatalf("other bytes under the same id: refusal %+v, %v", refusal, err)
	}
}

// The lines of sent names never take a body past the store's limit: one that
// has no room for them is filed without them.
func TestSentNamesNeverTakeABodyPastTheStoresLimit(t *testing.T) {
	files := []attachment{attach(refusedNames[0], nil)}
	paths := []string{"/state/files/hub/M1/1/" + unnamedFile}
	sent := fmt.Sprintf("  sent as %q\n", refusedNames[0])
	room := maxStoreBody - len(deliveredBody("x", paths, files)) + 1
	if body := deliveredBody(strings.Repeat("x", room), paths, files); len(body) != maxStoreBody || !strings.HasSuffix(body, sent) {
		t.Fatalf("a body with just room for the sent name is %d bytes and ends %q", len(body), body[len(body)-40:])
	}
	if body := deliveredBody(strings.Repeat("x", room+1), paths, files); len(body) != maxStoreBody+1-len(sent) || strings.Contains(body, "sent as") {
		t.Fatalf("a body with no room for the sent name is %d bytes and ends %q", len(body), body[len(body)-40:])
	}
}

// No size a file system can report wraps a sum before the bound is checked:
// such files are refused by their size, before any of them is read.
func TestFileSizesNeverWrapTheBoundCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sizes []int64
		total int64
	}{
		{"past a 32-bit int's base64", []int64{1_800_000_000}, 1_800_000_000},
		{"past a 32-bit int", []int64{1 << 32}, 1 << 32},
		{"past a 64-bit int's base64", []int64{7 << 60}, 7 << 60},
		{"the largest", []int64{math.MaxInt64}, math.MaxInt64},
		{"sixteen that sum past a 64-bit int", slices.Repeat([]int64{1 << 59}, maxFiles), math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := make([]string, len(tc.sizes))
			for i := range names {
				names[i] = fmt.Sprintf("f%d", i)
			}
			files, err := fitFiles(bodySentinel, "ID", names, tc.sizes)
			if files != nil || !errors.Is(err, errUnfitMail) || !strings.Contains(err.Error(), fmt.Sprintf("its files come to %d bytes and", tc.total)) {
				t.Fatalf("files of %d bytes: %d files fit, %v", tc.sizes, len(files), err)
			}
		})
	}
}

// A body that leaves no room even for empty files is told so, not that it has
// room for 0 bytes; a body with room for an empty file and no more has that.
func TestABodyWithNoRoomForFilesIsToldSo(t *testing.T) {
	hub, _ := pair(t)
	empty := []string{sizedFile(t, filepath.Join(t.TempDir(), "empty.txt"), 0)}
	most := maxStoreBody - (len(carryFiles("", strings.Repeat("I", 26), []attachment{{name: "empty.txt"}})) + fileRewriteRoom)
	if _, err := withFiles(textOf(most), strings.Repeat("I", 26), empty); err != nil {
		t.Fatalf("the longest body an empty file goes with: %v", err)
	}
	err := refusedSend(t, hub, textOf(most+1), empty)
	if !strings.Contains(err.Error(), "its files come to 0 bytes and, with this body and 1 file, a relay mail has no room for files") {
		t.Errorf("one byte longer: %v", err)
	}
	one := []string{sizedFile(t, filepath.Join(t.TempDir(), "empty.txt"), 1)}
	if room := roomNamed(t, refusedSend(t, hub, textOf(most), one), 1); room != 0 {
		t.Errorf("one byte with the longest body: room for %d bytes, want 0", room)
	}

	// The same for many files: empty ones go with the longest body.
	dir := t.TempDir()
	var eight []attachment
	var paths []string
	for i := range 8 {
		name := fmt.Sprintf("f%d", i)
		eight = append(eight, attachment{name: name})
		paths = append(paths, sizedFile(t, filepath.Join(dir, name), 0))
	}
	most = maxStoreBody - (len(carryFiles("", strings.Repeat("I", 26), eight)) + len(eight)*fileRewriteRoom)
	if _, err := withFiles(textOf(most), strings.Repeat("I", 26), paths); err != nil {
		t.Fatalf("the longest body eight empty files go with: %v", err)
	}
	sizedFile(t, paths[0], 1)
	if room := roomNamed(t, refusedSend(t, hub, textOf(most), paths), 1); room != 0 {
		t.Errorf("one byte in eight files with the longest body: room for %d bytes, want 0", room)
	}
}

// The receiver holds a files block to the bound the sending agent keeps: a
// signed mail over it is filed with its text and no file. A mail at the bound
// keeps its files, and a long mail without a block is filed as it came.
func TestABlockOverTheBoundIsRefusedOnReceipt(t *testing.T) {
	hub, alpha := pair(t)
	body := func(id string, over int) string {
		text := strings.TrimSuffix(bodySentinel, "\n")
		room := maxStoreBody - len(carryFiles(text, id, []attachment{attach("big.bin", nil)}))
		data := bytes.Repeat([]byte{7}, room*3/4*76/77-8)
		sent := carryFiles(text, id, []attachment{attach("big.bin", data)})
		return carryFiles(text+strings.Repeat("x", maxStoreBody-len(sent)+over), id, []attachment{attach("big.bin", data)})
	}
	at, past := body("M1", 0), body("M2", 1)
	if len(at) != maxStoreBody || len(past) != maxStoreBody+1 {
		t.Fatalf("bodies of %d and %d bytes, want %d and one more", len(at), len(past), maxStoreBody)
	}
	large := carryFiles(bodySentinel, "M3", []attachment{attach("large.bin", bytes.Repeat([]byte{7}, 140_000))})
	plain := textOf(maxStoreBody + 1000)
	got := receive(t, hub, alpha, filesMail("M1", at), filesMail("M2", past), filesMail("M3", large), filesMail("M4", plain))
	for i, m := range got {
		refused := strings.Contains(m.Body, "refused this mail's files: with them the mail is over the 131071 bytes a mail with files may have; no file was saved.")
		if want := i == 1 || i == 2; refused != want || (len(savedFiles(t, m.Body)) == 1) != (i == 0) {
			t.Errorf("mail %d: refused %v, want %v; filed as %.120q", i+1, refused, want, m.Body)
		}
	}
	if got[3].Body != plain {
		t.Errorf("the plain mail was filed as %d bytes, want the %d it came with", len(got[3].Body), len(plain))
	}
	if left := filesUnder(t, filepath.Join(alpha.settings.StateDir, filesDir)); !slices.Equal(left, []string{"hub/M1/1/big.bin"}) {
		t.Errorf("files on disk: %q", left)
	}
}

// Files that can be saved again after the hold's five minutes are up are
// saved and the mail is filed at once, not an hour later. A city that is down
// just then does not set the mail aside either; a city that refuses it does.
func TestAMailIsFiledOnceItsFilesAreSaved(t *testing.T) {
	down := problemWith(http.StatusServiceUnavailable, "store-unavailable", "")
	ambiguous := problemWith(http.StatusBadRequest, "invalid-request", "ambiguous session identifier")
	for _, tc := range []struct {
		name   string
		answer func(*http.Request) (*http.Response, error) // the city's to the first ten filings
		aside  string
	}{
		{"the city takes it", nil, ""},
		{"the city is down", down, ""},
		{"the city refuses it", ambiguous, "reason=ambiguous-recipient"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub, alpha := pair(t)
			rel, clock := newScriptedRelay(), newTestClock()
			city := newCityAPI(t, "alpha", "reader")
			carried := attach("a.txt", []byte("file A"))
			rel.add(1, seal(t, hub, alpha, "M1", clock.Now(), filesMail("M1", carryFiles(bodySentinel, "M1", []attachment{carried}))))
			// The first save fails, and the wait after it outlasts the hold.
			var saves atomic.Int32
			create := openFile
			t.Cleanup(func() { openFile = create })
			openFile = func(path string, flag int, perm fs.FileMode) (*os.File, error) {
				if saves.Add(1) == 1 {
					return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.ENOSPC}
				}
				return create(path, flag, perm)
			}
			var filings atomic.Int32
			api := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if tc.answer != nil && filings.Add(1) <= 10 {
					return tc.answer(r)
				}
				return city.transport().RoundTrip(r)
			})
			deps := clock.use(alpha.deps(rel.transport(), api))
			deps.Sleep = func(ctx context.Context, d time.Duration) error {
				if saves.Load() == 1 {
					d = max(d, holdLimit)
				}
				return clock.Sleep(ctx, d)
			}
			run := start(t, alpha.settings, deps)
			rel.recorder.await(t, "the place to pass the mail", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
			run.stop(t)
			aside := alpha.log.lines("set-aside ")
			if tc.aside != "" {
				if len(aside) != 1 || !strings.Contains(aside[0], tc.aside) || filings.Load() != 1 {
					t.Fatalf("set aside %q after %d filings, want %s after one", aside, filings.Load(), tc.aside)
				}
				return
			}
			if inbox := city.inbox("reader"); len(aside) != 0 || len(inbox) != 1 || len(savedFiles(t, inbox[0].Body)) != 1 {
				t.Fatalf("filed %d mails, want the one with its file; set aside: %q", len(inbox), aside)
			}
		})
	}
}
