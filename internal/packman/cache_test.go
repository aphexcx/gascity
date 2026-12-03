package packman

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/builtinpacks"
)

func TestEnsureRepoInCacheRefreshFailurePreservesCleanCheckout(t *testing.T) {
	for _, bundled := range []bool{false, true} {
		t.Run(fmt.Sprintf("bundled_%t", bundled), func(t *testing.T) {
			t.Setenv("GC_HOME", t.TempDir())
			source, commit := "https://example.invalid/unreachable.git", "abcdef1234567890abcdef1234567890abcdef12"
			if bundled {
				source = builtinpacks.MustSource("core")
				commit = canonicalBundledCommit(source)
			}
			dir, err := RepoCachePath(source, commit)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "pack.toml"), []byte("[pack]\nname = \"fixture\"\nschema = 1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			lock := filepath.Join(dir, ".git", "index.lock")
			if err := os.WriteFile(lock, []byte("stale lock"), 0o600); err != nil {
				t.Fatal(err)
			}
			var calls []string
			old, oldNetwork := runGit, runNetworkGit
			runNetworkGit = func(_, _, _ string, args ...string) (string, error) {
				calls = append(calls, strings.Join(args, " "))
				return "", fmt.Errorf("source unreachable")
			}
			runGit = func(_ string, args ...string) (string, error) {
				calls = append(calls, strings.Join(args, " "))
				switch args[0] {
				case "rev-parse":
					return commit, nil
				case "status":
					return "", nil
				case "update-index":
					return "", fmt.Errorf("index.lock already exists")
				default:
					return "", fmt.Errorf("source unreachable")
				}
			}
			t.Cleanup(func() { runGit, runNetworkGit = old, oldNetwork })
			_, err = EnsureRepoInCache("", source, commit)
			if err == nil || !strings.Contains(err.Error(), "refreshing cached repo index") {
				t.Errorf("refresh failure must be reported independently: %v", err)
			}
			if data, err := os.ReadFile(lock); err != nil || string(data) != "stale lock" {
				t.Errorf("clean checkout was replaced or deleted: lock=%q err=%v", data, err)
			}
			if want := []string{"rev-parse HEAD", "status --porcelain", "update-index --refresh"}; !reflect.DeepEqual(calls, want) {
				t.Errorf("refresh failure entered recovery: calls=%q", calls)
			}
		})
	}
}

// staleLockTime is when the index-lock tests last modified their lock; each
// test sets the rule's clock against it.
var staleLockTime = time.Date(2026, time.November, 1, 12, 0, 0, 0, time.UTC)

// Each refresh an install runs over a matching clean checkout, by the calls a
// stand-in git records.
var (
	oneRefresh   = []string{"rev-parse HEAD", "status --porcelain", "update-index --refresh"}
	twoRefreshes = []string{"rev-parse HEAD", "status --porcelain", "update-index --refresh", "update-index --refresh"}
)

// useIndexLockClock sets, for the test, when the index-lock rule takes this gc
// process to have started and what time it reads now, and returns the buffer
// the removal lines go to.
func useIndexLockClock(t *testing.T, start, now time.Time) *bytes.Buffer {
	t.Helper()
	notices := captureIndexLockNotices(t)
	oldStart, oldNow := processStart, indexLockNow
	processStart, indexLockNow = start, func() time.Time { return now }
	t.Cleanup(func() { processStart, indexLockNow = oldStart, oldNow })
	return notices
}

// captureIndexLockNotices sends the lines naming each index.lock removed to a
// buffer for the test.
func captureIndexLockNotices(t *testing.T) *bytes.Buffer {
	t.Helper()
	var notices bytes.Buffer
	old := indexLockNotices
	indexLockNotices = &notices
	t.Cleanup(func() { indexLockNotices = old })
	return &notices
}

// cachedCheckoutFixture writes the cached checkout of source at commit, a .git
// directory and the pack's pack.toml, under a fresh GC_HOME. It returns the
// checkout and the path of its index.lock, which it does not create.
func cachedCheckoutFixture(t *testing.T, source, commit string) (string, string) {
	t.Helper()
	t.Setenv("GC_HOME", t.TempDir())
	dir, err := RepoCachePath(source, commit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	packDir := cachedPackDir(source, dir)
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "pack.toml"), []byte("[pack]\nname = \"fixture\"\nschema = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, filepath.Join(dir, ".git", "index.lock")
}

// writeEmptyLock writes an empty index.lock last modified at modified.
func writeEmptyLock(t *testing.T, lock string, modified time.Time) {
	t.Helper()
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(lock, modified, modified); err != nil {
		t.Fatal(err)
	}
}

// stubCacheGit stands in for git over a cached checkout whose index.lock is
// lock, and returns the calls made to it, network calls included. rev-parse
// answers commit and status answers clean. update-index fails with refreshErr
// when it is set; otherwise it fails while anything exists at lock, as git's
// exclusive create of the lock does, and succeeds once nothing does.
func stubCacheGit(t *testing.T, lock, commit string, refreshErr error) *[]string {
	t.Helper()
	calls := &[]string{}
	old, oldNetwork := runGit, runNetworkGit
	runNetworkGit = func(_, _, _ string, args ...string) (string, error) {
		*calls = append(*calls, strings.Join(args, " "))
		return "", fmt.Errorf("source unreachable")
	}
	runGit = func(_ string, args ...string) (string, error) {
		*calls = append(*calls, strings.Join(args, " "))
		switch args[0] {
		case "rev-parse":
			return commit, nil
		case "status":
			return "", nil
		case "update-index":
			if refreshErr != nil {
				return "", refreshErr
			}
			if _, err := os.Lstat(lock); err == nil {
				return "", fmt.Errorf("git update-index --refresh: fatal: Unable to create '%s': File exists", lock)
			}
			return "", nil
		default:
			return "", fmt.Errorf("unexpected git call: %q", args)
		}
	}
	t.Cleanup(func() { runGit, runNetworkGit = old, oldNetwork })
	return calls
}

// realCachedCheckout commits a pack into a real git repository and moves it to
// its place in a fresh repo cache for source, as a clone checked out at that
// commit is. It returns the checkout, the commit and the index.lock path.
func realCachedCheckout(t *testing.T, source string) (string, string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GC_HOME", t.TempDir())
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := defaultRunGit(repo, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	git("init", "--quiet")
	if err := os.WriteFile(filepath.Join(repo, "pack.toml"), []byte("[pack]\nname = \"fixture\"\nschema = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("a pack\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("-c", "user.name=gc test", "-c", "user.email=gc-test@example.invalid", "commit", "--quiet", "-m", "pack fixture")
	// Git's refresh needs index.lock only when it must rewrite the index. An
	// index written in the same second as its files is racy and is rewritten;
	// one written a second later is not, so the lock would not be needed and
	// the tests would turn on the clock. A committed file whose modification
	// time the index did not record, as in a restored checkout, makes every
	// refresh rewrite the index. The file's bytes are unchanged.
	unrecorded := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(repo, "README.md"), unrecorded, unrecorded); err != nil {
		t.Fatal(err)
	}
	commit := git("rev-parse", "HEAD")
	dir, err := RepoCachePath(source, commit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(repo, dir); err != nil {
		t.Fatal(err)
	}
	return dir, commit, filepath.Join(dir, ".git", "index.lock")
}

// checkoutState is what an install must leave as it was in a real checkout:
// HEAD, the worktree status and the bytes of each committed file.
func checkoutState(t *testing.T, dir string) map[string]string {
	t.Helper()
	state := map[string]string{}
	for _, args := range [][]string{{"rev-parse", "HEAD"}, {"status", "--porcelain"}} {
		out, err := defaultRunGit(dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		state[strings.Join(args, " ")] = out
	}
	for _, name := range []string{"pack.toml", "README.md"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		state[name] = string(data)
	}
	return state
}

// With real git, an install over a checkout holding an empty index.lock last
// modified an hour ago, before this gc started, passes: the lock is gone, HEAD
// and the files are as they were, and one line names the lock removed and its
// age.
func TestEnsureRepoInCacheRemovesStaleEmptyIndexLockWithRealGit(t *testing.T) {
	const source = "https://example.invalid/pack.git"
	dir, commit, lock := realCachedCheckout(t, source)
	before := checkoutState(t, dir)
	writeEmptyLock(t, lock, time.Now().Add(-time.Hour))
	notices := captureIndexLockNotices(t)

	if _, err := EnsureRepoInCache("", source, commit); err != nil {
		t.Fatalf("install over a stale empty index.lock: %v", err)
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Errorf("stale empty index.lock was kept: %v", err)
	}
	if after := checkoutState(t, dir); !reflect.DeepEqual(after, before) {
		t.Errorf("checkout changed: before %q, after %q", before, after)
	}
	lines := strings.Split(strings.TrimSuffix(notices.String(), "\n"), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], lock) || !strings.Contains(lines[0], " ago") {
		t.Errorf("want one line naming %s and its age, got %q", lock, notices.String())
	}
}

// With real git, an index.lock that holds bytes is kept however old and the
// refresh failure is returned, as the pin above has it with a stand-in git: a
// lock with content may be a live git's.
func TestEnsureRepoInCacheKeepsNonEmptyIndexLockWithRealGit(t *testing.T) {
	const source = "https://example.invalid/pack.git"
	dir, commit, lock := realCachedCheckout(t, source)
	before := checkoutState(t, dir)
	if err := os.WriteFile(lock, []byte("stale lock"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	notices := captureIndexLockNotices(t)

	_, err := EnsureRepoInCache("", source, commit)
	if !errors.Is(err, errCacheIndexRefresh) {
		t.Errorf("want the refresh failure, got %v", err)
	}
	if data, err := os.ReadFile(lock); err != nil || string(data) != "stale lock" {
		t.Errorf("index.lock with content was not kept: %q, %v", data, err)
	}
	if notices.Len() != 0 {
		t.Errorf("no lock was removed, but gc said %q", notices.String())
	}
	if after := checkoutState(t, dir); !reflect.DeepEqual(after, before) {
		t.Errorf("checkout changed: before %q, after %q", before, after)
	}
}

// An empty index.lock is stale only when it was last modified both before
// this gc process started and at least ten minutes ago: a live git creates the
// lock empty and fills it before the rename, so emptiness alone proves
// nothing. A lock that is not stale is kept and the refresh failure returned.
// The stale rows stand on the far side of each edge of the rule.
func TestEnsureRepoInCacheIndexLockStaleRule(t *testing.T) {
	m := staleLockTime
	for _, tc := range []struct {
		name       string
		start, now time.Time
		stale      bool
	}{
		{"just written after this gc started", m.Add(-time.Hour), m, false},
		{"an hour old but written after this gc started", m.Add(-2 * time.Hour), m.Add(time.Hour), false},
		{"written the instant this gc started", m, m.Add(time.Hour), false},
		{"older than this gc but a second short of ten minutes", m.Add(time.Minute), m.Add(10*time.Minute - time.Second), false},
		{"older than this gc and exactly ten minutes old", m.Add(time.Minute), m.Add(10 * time.Minute), true},
		{"a second older than this gc and an hour old", m.Add(time.Second), m.Add(time.Hour), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const source, commit = "https://example.invalid/pack.git", "abcdef1234567890abcdef1234567890abcdef12"
			_, lock := cachedCheckoutFixture(t, source, commit)
			writeEmptyLock(t, lock, m)
			notices := useIndexLockClock(t, tc.start, tc.now)
			calls := stubCacheGit(t, lock, commit, nil)

			_, err := EnsureRepoInCache("", source, commit)
			_, lockErr := os.Lstat(lock)
			if tc.stale {
				if err != nil || !os.IsNotExist(lockErr) {
					t.Errorf("stale lock: install = %v, lock = %v; want passed and removed", err, lockErr)
				}
				if !reflect.DeepEqual(*calls, twoRefreshes) || strings.Count(notices.String(), "\n") != 1 {
					t.Errorf("stale lock: calls %q, lines %q; want two refreshes and one line", *calls, notices.String())
				}
				return
			}
			if !errors.Is(err, errCacheIndexRefresh) || lockErr != nil {
				t.Errorf("lock not stale: install = %v, lock = %v; want the refresh failure and the lock kept", err, lockErr)
			}
			if !reflect.DeepEqual(*calls, oneRefresh) || notices.Len() != 0 {
				t.Errorf("lock not stale: calls %q, lines %q; want one refresh and no line", *calls, notices.String())
			}
		})
	}
}

// When the refresh still fails after the stale lock is removed, the second
// failure is final: it is returned, the checkout is kept, the lock was removed
// once, and the refresh ran exactly twice.
func TestEnsureRepoInCacheSecondRefreshFailureIsFinal(t *testing.T) {
	const source, commit = "https://example.invalid/pack.git", "abcdef1234567890abcdef1234567890abcdef12"
	dir, lock := cachedCheckoutFixture(t, source, commit)
	writeEmptyLock(t, lock, staleLockTime)
	notices := useIndexLockClock(t, staleLockTime.Add(time.Minute), staleLockTime.Add(time.Hour))
	calls := stubCacheGit(t, lock, commit, errors.New("git update-index --refresh: fatal: index file smaller than expected"))

	_, err := EnsureRepoInCache("", source, commit)
	if !errors.Is(err, errCacheIndexRefresh) || !strings.Contains(err.Error(), "index file smaller than expected") {
		t.Errorf("want the second refresh failure, got %v", err)
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Errorf("stale empty index.lock was kept: %v", err)
	}
	if !reflect.DeepEqual(*calls, twoRefreshes) {
		t.Errorf("calls %q, want exactly two refreshes: %q", *calls, twoRefreshes)
	}
	if got := strings.Count(notices.String(), "\n"); got != 1 {
		t.Errorf("want one removal line, got %q", notices.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "pack.toml")); err != nil {
		t.Errorf("checkout was not kept: %v", err)
	}
}

// An index.lock that is a directory or a symlink is never removed, however
// old: a lock git leaves behind is a regular file. The empty-file row shows
// the same clock removes a file, so the other rows are kept for what they are
// and not for their age.
func TestEnsureRepoInCacheRemovesOnlyARegularFileIndexLock(t *testing.T) {
	for _, tc := range []struct {
		name    string
		create  func(t *testing.T, lock string) string
		removed bool
	}{
		{"a directory", func(t *testing.T, lock string) string {
			if err := os.Mkdir(lock, 0o755); err != nil {
				t.Fatal(err)
			}
			return ""
		}, false},
		{"a symlink to an empty file", func(t *testing.T, lock string) string {
			target := filepath.Join(t.TempDir(), "empty")
			if err := os.WriteFile(target, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, lock); err != nil {
				t.Fatal(err)
			}
			return target
		}, false},
		{"a dangling symlink", func(t *testing.T, lock string) string {
			if err := os.Symlink(filepath.Join(filepath.Dir(lock), "absent"), lock); err != nil {
				t.Fatal(err)
			}
			return ""
		}, false},
		{"an empty regular file", func(t *testing.T, lock string) string {
			if err := os.WriteFile(lock, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			return ""
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const source, commit = "https://example.invalid/pack.git", "abcdef1234567890abcdef1234567890abcdef12"
			_, lock := cachedCheckoutFixture(t, source, commit)
			target := tc.create(t, lock)
			made, err := os.Lstat(lock)
			if err != nil {
				t.Fatal(err)
			}
			// A symlink's own time cannot be set portably, so the clock moves
			// instead: whatever was just made is an hour older than this gc.
			now := time.Now()
			notices := useIndexLockClock(t, now.Add(time.Hour), now.Add(2*time.Hour))
			calls := stubCacheGit(t, lock, commit, nil)

			_, err = EnsureRepoInCache("", source, commit)
			after, lockErr := os.Lstat(lock)
			if tc.removed {
				if err != nil || !os.IsNotExist(lockErr) || !reflect.DeepEqual(*calls, twoRefreshes) {
					t.Errorf("empty file: install = %v, lock = %v, calls %q; want passed, removed, two refreshes", err, lockErr, *calls)
				}
				return
			}
			if !errors.Is(err, errCacheIndexRefresh) {
				t.Errorf("want the refresh failure, got %v", err)
			}
			if lockErr != nil || after.Mode().Type() != made.Mode().Type() {
				t.Errorf("index.lock that is %s was removed or replaced: %v", tc.name, lockErr)
			}
			if target != "" {
				if _, err := os.Stat(target); err != nil {
					t.Errorf("symlink target was touched: %v", err)
				}
			}
			if !reflect.DeepEqual(*calls, oneRefresh) || notices.Len() != 0 {
				t.Errorf("calls %q, lines %q; want one refresh and no line", *calls, notices.String())
			}
		})
	}
}

// An install that finds an empty index.lock last modified long before this gc
// started removes it, says so in one line naming the lock and its age, and
// refreshes once more, by the ordinary and by the bundled caller.
func TestEnsureRepoInCacheRemovesStaleEmptyIndexLock(t *testing.T) {
	for _, bundled := range []bool{false, true} {
		t.Run(fmt.Sprintf("bundled_%t", bundled), func(t *testing.T) {
			source, commit := "https://example.invalid/unreachable.git", "abcdef1234567890abcdef1234567890abcdef12"
			if bundled {
				source = builtinpacks.MustSource("core")
				commit = canonicalBundledCommit(source)
			}
			dir, lock := cachedCheckoutFixture(t, source, commit)
			writeEmptyLock(t, lock, staleLockTime)
			notices := useIndexLockClock(t, staleLockTime.Add(time.Minute), staleLockTime.Add(time.Hour))
			calls := stubCacheGit(t, lock, commit, nil)

			got, err := EnsureRepoInCache("", source, commit)
			if err != nil || got != dir {
				t.Fatalf("EnsureRepoInCache = %q, %v; want %q", got, err, dir)
			}
			if _, err := os.Lstat(lock); !os.IsNotExist(err) {
				t.Errorf("stale empty index.lock was kept: %v", err)
			}
			if !reflect.DeepEqual(*calls, twoRefreshes) {
				t.Errorf("calls %q, want %q", *calls, twoRefreshes)
			}
			want := "gc: removed stale empty git index lock " + lock + " (last modified 1h0m0s ago, before this gc started)\n"
			if notices.String() != want {
				t.Errorf("notice %q, want %q", notices.String(), want)
			}
		})
	}
}

func TestRepoCacheKeyDeterministic(t *testing.T) {
	a := RepoCacheKey("https://github.com/example/repo", "abc123")
	b := RepoCacheKey("https://github.com/example/repo", "abc123")
	c := RepoCacheKey("https://github.com/example/repo", "def456")
	if a != b {
		t.Fatalf("equal inputs produced different keys: %q != %q", a, b)
	}
	if a == c {
		t.Fatalf("different commits produced same key: %q", a)
	}
}

func TestEnsureRepoInCacheInvalidatesValidationAndRefreshesIndex(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GC_HOME", home)
	const source = "https://example.invalid/pack.git"
	const commit = "abcdef1234567890abcdef1234567890abcdef12"
	dir, err := RepoCachePath(source, commit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack.toml"), []byte("[pack]\nname = \"fixture\"\nschema = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(dir, ".git/gc-validation-v1.json")
	if err := os.WriteFile(receipt, []byte("old validation"), 0o600); err != nil {
		t.Fatal(err)
	}
	var refreshed bool
	old := runGit
	runGit = func(_ string, args ...string) (string, error) {
		if _, err := os.Stat(receipt); !os.IsNotExist(err) {
			t.Fatalf("install must invalidate before invoking git: %v", err)
		}
		switch args[0] {
		case "rev-parse":
			return commit, nil
		case "status":
			return "", nil
		case "update-index":
			if !reflect.DeepEqual(args, []string{"update-index", "--refresh"}) {
				t.Fatalf("refresh args: %q", args)
			}
			refreshed = true
			return "", nil
		default:
			t.Fatalf("unexpected git args: %q", args)
			return "", nil
		}
	}
	t.Cleanup(func() { runGit = old })
	if _, err := EnsureRepoInCache("", source, commit); err != nil {
		t.Fatal(err)
	}
	if !refreshed {
		t.Fatal("install did not refresh the index for read-only validation")
	}
}

func TestRepoCachePathUsesHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GC_HOME", filepath.Join(home, ".gc"))
	got, err := RepoCachePath("https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("RepoCachePath: %v", err)
	}
	if !strings.HasPrefix(got, filepath.Join(home, ".gc", "cache", "repos")) {
		t.Fatalf("RepoCachePath = %q", got)
	}
}

func TestRepoCacheKeyNormalizesSubpathSources(t *testing.T) {
	plain := RepoCacheKey("file:///tmp/repo.git", "abc123")
	subpath := RepoCacheKey("file:///tmp/repo.git//packs/base", "abc123")
	if plain != subpath {
		t.Fatalf("RepoCacheKey should ignore subpath for cache identity: %q != %q", plain, subpath)
	}
}

func TestRepoCacheKeyNormalizesGitHubShortcut(t *testing.T) {
	shortcut := RepoCacheKey("github.com/example/repo", "abc123")
	https := RepoCacheKey("https://github.com/example/repo", "abc123")
	if shortcut != https {
		t.Fatalf("RepoCacheKey should normalize bare github shortcut: %q != %q", shortcut, https)
	}
}

func TestEnsureRepoInCacheUsesExistingCloneWhenCheckoutMatches(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GC_HOME", filepath.Join(home, ".gc"))
	path, err := RepoCachePath("https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("RepoCachePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "pack.toml"), []byte("[pack]\nname = \"repo\"\nschema = 1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(pack.toml): %v", err)
	}

	var calls [][]string
	prev := runGit
	runGit = func(_ string, args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		if reflect.DeepEqual(args, []string{"rev-parse", "HEAD"}) {
			return "abc123", nil
		}
		if reflect.DeepEqual(args, []string{"status", "--porcelain"}) || reflect.DeepEqual(args, []string{"update-index", "--refresh"}) {
			return "", nil
		}
		return "", fmt.Errorf("unexpected git call: %v", args)
	}
	t.Cleanup(func() { runGit = prev })

	got, err := EnsureRepoInCache("", "https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("EnsureRepoInCache: %v", err)
	}
	if got != path {
		t.Fatalf("EnsureRepoInCache path = %q, want %q", got, path)
	}
	want := [][]string{
		{"rev-parse", "HEAD"},
		{"status", "--porcelain"},
		{"update-index", "--refresh"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("git calls = %#v, want %#v", calls, want)
	}
}

func TestEnsureRepoInCacheRepairsDirtyMatchingCheckout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GC_HOME", filepath.Join(home, ".gc"))
	path, err := RepoCachePath("https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("RepoCachePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "pack.toml"), []byte("not toml"), 0o644); err != nil {
		t.Fatalf("WriteFile(pack.toml): %v", err)
	}

	var calls [][]string
	prev := runGit
	runGit = func(_ string, args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		switch args[0] {
		case "rev-parse":
			return "abc123", nil
		case "status":
			return " M pack.toml", nil
		case "reset":
			if err := os.WriteFile(filepath.Join(path, "pack.toml"), []byte("[pack]\nname = \"repo\"\nschema = 1\n"), 0o644); err != nil {
				return "", err
			}
			return "", nil
		case "clean", "update-index":
			return "", nil
		default:
			return "", fmt.Errorf("unexpected git call: %v", args)
		}
	}
	t.Cleanup(func() { runGit = prev })

	got, err := EnsureRepoInCache("", "https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("EnsureRepoInCache: %v", err)
	}
	if got != path {
		t.Fatalf("EnsureRepoInCache path = %q, want %q", got, path)
	}
	want := [][]string{
		{"rev-parse", "HEAD"},
		{"status", "--porcelain"},
		{"reset", "--hard", "--quiet", "abc123"},
		{"clean", "-ffdx", "--quiet"},
		{"update-index", "--refresh"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("git calls = %#v, want %#v", calls, want)
	}
}

func TestEnsureRepoInCacheRepairsExistingCloneCheckout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GC_HOME", filepath.Join(home, ".gc"))
	path, err := RepoCachePath("https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("RepoCachePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "pack.toml"), []byte("[pack]\nname = \"repo\"\nschema = 1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(pack.toml): %v", err)
	}

	var calls [][]string
	prev := runGit
	runGit = func(_ string, args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		switch args[0] {
		case "rev-parse":
			return "def456", nil
		case "checkout":
			return "", nil
		case "reset":
			return "", nil
		case "clean", "update-index":
			return "", nil
		default:
			return "", fmt.Errorf("unexpected git call: %v", args)
		}
	}
	t.Cleanup(func() { runGit = prev })

	got, err := EnsureRepoInCache("", "https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("EnsureRepoInCache: %v", err)
	}
	if got != path {
		t.Fatalf("EnsureRepoInCache path = %q, want %q", got, path)
	}
	want := [][]string{
		{"rev-parse", "HEAD"},
		{"checkout", "--quiet", "abc123"},
		{"reset", "--hard", "--quiet", "abc123"},
		{"clean", "-ffdx", "--quiet"},
		{"update-index", "--refresh"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("git calls = %#v, want %#v", calls, want)
	}
}

func TestEnsureRepoInCacheReclonesInvalidExistingCache(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GC_HOME", filepath.Join(home, ".gc"))
	path, err := RepoCachePath("https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("RepoCachePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	var calls [][]string
	prev := runGit
	runGit = func(_ string, args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		switch args[0] {
		case "rev-parse":
			return "abc123", nil
		case "status":
			return "", nil
		case "checkout", "update-index":
			return "", nil
		default:
			return "", fmt.Errorf("unexpected git call: %v", args)
		}
	}
	t.Cleanup(func() { runGit = prev })
	prevNet := runNetworkGit
	runNetworkGit = func(_, _, _ string, args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		if args[0] == "clone" {
			target := args[len(args)-1]
			if err := os.MkdirAll(filepath.Join(target, ".git"), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(target, "pack.toml"), []byte("[pack]\nname = \"repo\"\nschema = 1\n"), 0o644); err != nil {
				return "", err
			}
			return "", nil
		}
		return "", fmt.Errorf("unexpected network git call: %v", args)
	}
	t.Cleanup(func() { runNetworkGit = prevNet })

	got, err := EnsureRepoInCache("", "https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("EnsureRepoInCache: %v", err)
	}
	if got != path {
		t.Fatalf("EnsureRepoInCache path = %q, want %q", got, path)
	}
	want := [][]string{
		{"rev-parse", "HEAD"},
		{"status", "--porcelain"},
		{"update-index", "--refresh"},
		{"clone", "--quiet", "https://github.com/example/repo", path},
		{"checkout", "--quiet", "abc123"},
		{"update-index", "--refresh"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("git calls = %#v, want %#v", calls, want)
	}
}

func TestEnsureRepoInCacheCleansFreshCloneAfterPackValidationFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GC_HOME", filepath.Join(home, ".gc"))
	path, err := RepoCachePath("https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("RepoCachePath: %v", err)
	}

	prev := runGit
	runGit = func(_ string, args ...string) (string, error) {
		switch args[0] {
		case "checkout", "update-index":
			return "", nil
		default:
			return "", fmt.Errorf("unexpected git call: %v", args)
		}
	}
	t.Cleanup(func() { runGit = prev })
	prevNet := runNetworkGit
	runNetworkGit = func(_, _, _ string, args ...string) (string, error) {
		if args[0] == "clone" {
			target := args[len(args)-1]
			if err := os.MkdirAll(filepath.Join(target, ".git"), 0o755); err != nil {
				return "", err
			}
			return "", nil
		}
		return "", fmt.Errorf("unexpected network git call: %v", args)
	}
	t.Cleanup(func() { runNetworkGit = prevNet })

	if _, err := EnsureRepoInCache("", "https://github.com/example/repo", "abc123"); err == nil {
		t.Fatal("EnsureRepoInCache succeeded, want pack validation error")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cache path still exists after validation failure: %v", err)
	}
}

func TestEnsureRepoInCacheReclonesCacheDirWithoutGit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GC_HOME", filepath.Join(home, ".gc"))
	path, err := RepoCachePath("https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("RepoCachePath: %v", err)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "leftover.txt"), []byte("stale"), 0o644); err != nil {
		t.Fatalf("WriteFile(leftover): %v", err)
	}

	var calls [][]string
	prev := runGit
	runGit = func(_ string, args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		switch args[0] {
		case "checkout", "update-index":
			return "", nil
		default:
			return "", fmt.Errorf("unexpected git call: %v", args)
		}
	}
	t.Cleanup(func() { runGit = prev })
	prevNet := runNetworkGit
	runNetworkGit = func(_, _, _ string, args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		if args[0] == "clone" {
			target := args[len(args)-1]
			if _, err := os.Stat(filepath.Join(target, "leftover.txt")); !os.IsNotExist(err) {
				return "", fmt.Errorf("stale cache directory was not removed before clone")
			}
			if err := os.MkdirAll(filepath.Join(target, ".git"), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(target, "pack.toml"), []byte("[pack]\nname = \"repo\"\nschema = 1\n"), 0o644); err != nil {
				return "", err
			}
			return "", nil
		}
		return "", fmt.Errorf("unexpected network git call: %v", args)
	}
	t.Cleanup(func() { runNetworkGit = prevNet })

	got, err := EnsureRepoInCache("", "https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("EnsureRepoInCache: %v", err)
	}
	if got != path {
		t.Fatalf("EnsureRepoInCache path = %q, want %q", got, path)
	}
	want := [][]string{
		{"clone", "--quiet", "https://github.com/example/repo", path},
		{"checkout", "--quiet", "abc123"},
		{"update-index", "--refresh"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("git calls = %#v, want %#v", calls, want)
	}
}

func TestEnsureRepoInCacheReclonesCacheFileWithoutGit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GC_HOME", filepath.Join(home, ".gc"))
	path, err := RepoCachePath("https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("RepoCachePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
		t.Fatalf("WriteFile(cachePath): %v", err)
	}

	prev := runGit
	runGit = func(_ string, args ...string) (string, error) {
		switch args[0] {
		case "checkout", "update-index":
			return "", nil
		default:
			return "", fmt.Errorf("unexpected git call: %v", args)
		}
	}
	t.Cleanup(func() { runGit = prev })
	prevNet := runNetworkGit
	runNetworkGit = func(_, _, _ string, args ...string) (string, error) {
		if args[0] == "clone" {
			target := args[len(args)-1]
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				return "", fmt.Errorf("stale cache file was not removed before clone")
			}
			if err := os.MkdirAll(filepath.Join(target, ".git"), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(target, "pack.toml"), []byte("[pack]\nname = \"repo\"\nschema = 1\n"), 0o644); err != nil {
				return "", err
			}
			return "", nil
		}
		return "", fmt.Errorf("unexpected network git call: %v", args)
	}
	t.Cleanup(func() { runNetworkGit = prevNet })

	got, err := EnsureRepoInCache("", "https://github.com/example/repo", "abc123")
	if err != nil {
		t.Fatalf("EnsureRepoInCache: %v", err)
	}
	if got != path {
		t.Fatalf("EnsureRepoInCache path = %q, want %q", got, path)
	}
}

// TestDefaultRunGitBlocksDisallowedTransport is the regression for the API
// pack-import SSRF hardening: defaultRunGit drives the attacker-influenced
// clone/ls-remote, so it must constrain git transports. An ext:: URL (which
// would otherwise execute an arbitrary command) must be refused by the
// protocol allowlist rather than run.
func TestDefaultRunGitBlocksDisallowedTransport(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// ext:: is not in the allowlist; git must refuse it before running the
	// command. Without the hardening, git would execute `true` and fail with a
	// different (protocol-parse) error instead.
	_, err := defaultRunGit("", "ls-remote", "ext::true")
	if err == nil {
		t.Fatal("defaultRunGit ran a disallowed ext:: transport; want a protocol block")
	}
	msg := err.Error()
	blocked := strings.Contains(msg, "ext") &&
		(strings.Contains(msg, "not allowed") || strings.Contains(msg, "protocol"))
	if !blocked {
		t.Fatalf("error = %q; want a git transport 'ext' not allowed / protocol block", msg)
	}
}
