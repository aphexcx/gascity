package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads/contract"
)

// writeFakeBD writes a stand-in bd executable at path with content and an mtime
// of at. It is never run: the readers under test exec through an injected
// runner and only stat the binary.
func writeFakeBD(t *testing.T, path, content string, at time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write fake bd: %v", err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatalf("set fake bd mtime: %v", err)
	}
}

// countingRunner answers every bd command with out and counts the commands it
// was asked to run, by working directory.
type countingRunner struct {
	out  []byte
	err  error
	runs map[string]int
}

func newCountingRunner(out string) *countingRunner {
	return &countingRunner{out: []byte(out), runs: map[string]int{}}
}

func (r *countingRunner) run(dir, _ string, _ ...string) ([]byte, error) {
	r.runs[dir]++
	return r.out, r.err
}

func (r *countingRunner) total() int {
	n := 0
	for _, count := range r.runs {
		n += count
	}
	return n
}

// A long-lived gc process opens stores again and again, and every open builds
// a fresh preflight checker. bd version answers the same for the same binary,
// so the second open runs nothing, and a changed binary is read again.
func TestPreflightBDVersionReaderRunsBdOncePerBinary(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "bd")
	start := time.Now().Add(-time.Hour)
	writeFakeBD(t, bin, "bd 1.3.1", start)
	runner := newCountingRunner("bd version 1.3.1 (abc1234)\n")
	cache := newBDProbeCache[string]()
	binary := func() (string, error) { return bin, nil }

	for open := 1; open <= 2; open++ {
		line, err := preflightBDVersionReaderCached(runner.run, "/city", binary, cache)()
		if err != nil {
			t.Fatalf("open %d: read: %v", open, err)
		}
		if line != "bd version 1.3.1 (abc1234)" {
			t.Fatalf("open %d: line = %q", open, line)
		}
	}
	if got := runner.total(); got != 1 {
		t.Fatalf("two opens ran bd version %d times, want 1", got)
	}

	writeFakeBD(t, bin, "bd 1.4.0 upgraded", start.Add(time.Minute))
	runner.out = []byte("bd version 1.4.0 (def5678)\n")
	line, err := preflightBDVersionReaderCached(runner.run, "/city", binary, cache)()
	if err != nil {
		t.Fatalf("after upgrade: read: %v", err)
	}
	if line != "bd version 1.4.0 (def5678)" {
		t.Fatalf("after upgrade: line = %q, want the new binary's answer", line)
	}
	if got := runner.total(); got != 2 {
		t.Fatalf("a changed binary ran bd version %d times in all, want 2", got)
	}
}

// A run that failed answers nothing, so the next open runs bd again.
func TestPreflightBDVersionReaderDoesNotKeepAFailedRun(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "bd")
	writeFakeBD(t, bin, "bd", time.Now().Add(-time.Hour))
	runner := newCountingRunner("")
	runner.err = errors.New("signal: killed")
	cache := newBDProbeCache[string]()
	binary := func() (string, error) { return bin, nil }

	if _, err := preflightBDVersionReaderCached(runner.run, "/city", binary, cache)(); err == nil {
		t.Fatal("a failed bd version read reported success")
	}
	runner.out, runner.err = []byte("bd version 1.3.1\n"), nil
	line, err := preflightBDVersionReaderCached(runner.run, "/city", binary, cache)()
	if err != nil || line != "bd version 1.3.1" {
		t.Fatalf("read after a failure = %q, %v; want the fresh answer", line, err)
	}
	if got := runner.total(); got != 2 {
		t.Fatalf("ran bd version %d times, want 2 (a failure is not kept)", got)
	}
}

// A city whose bd cannot be found still reports it as not found, without a run.
func TestPreflightBDVersionReaderReportsAMissingBDWithoutRunning(t *testing.T) {
	runner := newCountingRunner("bd version 1.3.1\n")
	read := preflightBDVersionReaderCached(runner.run, "/city", func() (string, error) { return "", errBdNotOnPath }, newBDProbeCache[string]())
	if _, err := read(); !errors.Is(err, contract.ErrBDNotFound) {
		t.Fatalf("err = %v, want ErrBDNotFound", err)
	}
	if got := runner.total(); got != 0 {
		t.Fatalf("ran bd %d times for a bd that is not there", got)
	}
}

const fakeBDContextJSON = `{"backend":"dolt","dolt_mode":"server","bd_version":"1.3.1","schema_version":1}`

// bd context answers from the bd binary and the store's own .beads files, so it
// is kept per store: a second open of the same store runs nothing, while
// another store, a changed store file, a changed binary or another provider
// (which changes the backend gc projects) is read again.
func TestPreflightBDContextReaderRunsBdOncePerStore(t *testing.T) {
	city := t.TempDir()
	rig := filepath.Join(city, "rig")
	for _, scope := range []string{city, rig} {
		if err := os.MkdirAll(filepath.Join(scope, ".beads"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scope, ".beads", "metadata.json"), []byte(`{"backend":"dolt"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(t.TempDir(), "bd")
	start := time.Now().Add(-time.Hour)
	writeFakeBD(t, bin, "bd 1.3.1", start)
	runner := newCountingRunner(fakeBDContextJSON)
	cache := newBDProbeCache[contract.PreflightBDContext]()
	read := func(provider, scope string) contract.PreflightBDContext {
		t.Helper()
		got, err := preflightBDContextReaderWith(runner.run, provider, func(string) (string, error) { return bin, nil }, cache)(scope)
		if err != nil {
			t.Fatalf("read %s: %v", scope, err)
		}
		return got
	}

	want := contract.PreflightBDContext{Backend: "dolt", DoltMode: "server", BDVersion: "1.3.1", SchemaVersion: 1}
	if got := read("bd", city); got != want {
		t.Fatalf("context = %+v, want %+v", got, want)
	}
	if got := read("bd", city); got != want {
		t.Fatalf("second open: context = %+v, want %+v", got, want)
	}
	if runner.runs[city] != 1 {
		t.Fatalf("two opens of one store ran bd context %d times, want 1", runner.runs[city])
	}

	read("bd", rig)
	if runner.runs[rig] != 1 {
		t.Fatalf("another store ran bd context %d times, want 1", runner.runs[rig])
	}

	metadata := filepath.Join(city, ".beads", "metadata.json")
	if err := os.WriteFile(metadata, []byte(`{"backend":"dolt","dolt_mode":"server"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(metadata, start.Add(time.Minute), start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	read("bd", city)
	if runner.runs[city] != 2 {
		t.Fatalf("a changed store file: bd context ran %d times in all, want 2", runner.runs[city])
	}

	writeFakeBD(t, bin, "bd 1.4.0 upgraded", start.Add(2*time.Minute))
	read("bd", city)
	if runner.runs[city] != 3 {
		t.Fatalf("a changed binary: bd context ran %d times in all, want 3", runner.runs[city])
	}

	read("doltlite", city)
	if runner.runs[city] != 4 {
		t.Fatalf("another provider: bd context ran %d times in all, want 4", runner.runs[city])
	}
}

// Output that does not parse is an error and is not kept.
func TestPreflightBDContextReaderDoesNotKeepUnparsableOutput(t *testing.T) {
	scope := t.TempDir()
	bin := filepath.Join(t.TempDir(), "bd")
	writeFakeBD(t, bin, "bd", time.Now().Add(-time.Hour))
	runner := newCountingRunner("not json")
	cache := newBDProbeCache[contract.PreflightBDContext]()
	read := preflightBDContextReaderWith(runner.run, "bd", func(string) (string, error) { return bin, nil }, cache)

	if _, err := read(scope); err == nil {
		t.Fatal("unparsable bd context output reported success")
	}
	runner.out = []byte(fakeBDContextJSON)
	if got, err := read(scope); err != nil || got.Backend != "dolt" {
		t.Fatalf("read after bad output = %+v, %v; want the fresh answer", got, err)
	}
	if got := runner.total(); got != 2 {
		t.Fatalf("ran bd context %d times, want 2 (bad output is not kept)", got)
	}
}

// A scope whose bd cannot be resolved is still read: there is no binary to key
// the answer on, so nothing is kept and each open runs bd as before.
func TestPreflightBDContextReaderRunsEveryTimeWithoutABinaryIdentity(t *testing.T) {
	scope := t.TempDir()
	runner := newCountingRunner(fakeBDContextJSON)
	read := preflightBDContextReaderWith(runner.run, "bd", func(string) (string, error) { return "", errors.New("no bd") }, newBDProbeCache[contract.PreflightBDContext]())
	for i := 0; i < 2; i++ {
		if _, err := read(scope); err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	if got := runner.total(); got != 2 {
		t.Fatalf("ran bd context %d times, want 2", got)
	}
}
