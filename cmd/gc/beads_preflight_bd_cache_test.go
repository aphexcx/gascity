package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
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
	cache := newBDProbeCache()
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

// Wait until every reader has either entered the probe or joined its flight.
// Distinct keys and cities must all be able to start before any probe returns.
func TestPreflightBDVersionConcurrentColdMisses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newBDProbeCache()
		type probe struct{ city, key string }
		probes := []probe{{"a", "old"}, {"a", "new"}, {"b", "old"}}
		const readers = 8
		started := make(chan probe, readers*len(probes))
		release := make(chan struct{})
		for _, p := range probes {
			for range readers {
				go func() {
					want := p.city + "/" + p.key
					got, err := cache.read(p.city, p.key, func() (string, error) {
						started <- p
						<-release
						return want, nil
					})
					if err != nil || got != want {
						t.Errorf("read %s = %q, %v", want, got, err)
					}
				}()
			}
		}
		synctest.Wait()
		counts := make(map[probe]int)
		for len(started) != 0 {
			counts[<-started]++
		}
		close(release)
		for _, p := range probes {
			if counts[p] != 1 {
				t.Errorf("cold miss for %v ran bd %d times, want 1", p, counts[p])
			}
		}
	})
}

// A run that failed answers nothing, so the next open runs bd again.
func TestPreflightBDVersionReaderDoesNotKeepAFailedRun(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "bd")
	writeFakeBD(t, bin, "bd", time.Now().Add(-time.Hour))
	runner := newCountingRunner("")
	runner.err = errors.New("signal: killed")
	cache := newBDProbeCache()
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
	read := preflightBDVersionReaderCached(runner.run, "/city", func() (string, error) { return "", errBdNotOnPath }, newBDProbeCache())
	if _, err := read(); !errors.Is(err, contract.ErrBDNotFound) {
		t.Fatalf("err = %v, want ErrBDNotFound", err)
	}
	if got := runner.total(); got != 0 {
		t.Fatalf("ran bd %d times for a bd that is not there", got)
	}
}
