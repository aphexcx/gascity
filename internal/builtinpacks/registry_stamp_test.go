package builtinpacks

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/fsys/fsystest"
)

// modelFreshProcess forgets every verdict this process holds, so the next
// validation answers the way a new gc process would: from the cache tree and
// the receipt beside it alone.
func modelFreshProcess(t *testing.T) {
	t.Helper()
	verifiedSyntheticRepos.Clear()
}

// requireChangeTime skips a test that relies on a receipt outliving the
// process: receipts are written only where a stat carries a change time.
func requireChangeTime(t *testing.T, dir string) {
	t.Helper()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("Lstat(%q): %v", dir, err)
	}
	if _, ok := fsys.ChangeTimeNanos(info); !ok {
		t.Skipf("%s exposes no change time, so no receipt outlives the process", runtime.GOOS)
	}
}

func fullChecksDuring(t *testing.T, fn func()) int64 {
	t.Helper()
	before := syntheticRepoFullChecks.Load()
	fn()
	return syntheticRepoFullChecks.Load() - before
}

func mustValidateStamped(t *testing.T, dst string) {
	t.Helper()
	if err := ValidateSyntheticRepoStamped(dst, Repository, testCommit); err != nil {
		t.Fatalf("ValidateSyntheticRepoStamped: %v", err)
	}
}

// TestValidateSyntheticRepoStampedChecksAnUnchangedCacheOnce is the
// performance contract: once a full check has passed, an unchanged cache is
// not walked or read again in the same process.
func TestValidateSyntheticRepoStampedChecksAnUnchangedCacheOnce(t *testing.T) {
	dst := materializeTestRepo(t)

	if n := fullChecksDuring(t, func() { mustValidateStamped(t, dst) }); n != 1 {
		t.Fatalf("first stamped validation ran %d full checks, want 1", n)
	}
	if n := fullChecksDuring(t, func() { mustValidateStamped(t, dst) }); n != 0 {
		t.Fatalf("stamped validation of an unchanged cache ran %d full checks, want 0", n)
	}
}

// TestValidateSyntheticRepoStampedReusesAVerdictFromAnotherProcess is the same
// contract across processes, which is what every short-lived gc command needs:
// the receipt a full check left beside the cache lets a new process skip the
// walk and the content reads.
func TestValidateSyntheticRepoStampedReusesAVerdictFromAnotherProcess(t *testing.T) {
	dst := materializeTestRepo(t)
	requireChangeTime(t, dst)

	if err := ValidateSyntheticRepo(dst, Repository, testCommit); err != nil {
		t.Fatalf("ValidateSyntheticRepo: %v", err)
	}
	modelFreshProcess(t)

	if n := fullChecksDuring(t, func() { mustValidateStamped(t, dst) }); n != 0 {
		t.Fatalf("a fresh process ran %d full checks of a cache another process verified, want 0", n)
	}
}

// TestValidateSyntheticRepoAlwaysRunsTheFullCheck pins that the strict variant
// stays strict: inspection and repair callers never take a receipt's word.
func TestValidateSyntheticRepoAlwaysRunsTheFullCheck(t *testing.T) {
	dst := materializeTestRepo(t)
	mustValidateStamped(t, dst)

	n := fullChecksDuring(t, func() {
		if err := ValidateSyntheticRepo(dst, Repository, testCommit); err != nil {
			t.Fatalf("ValidateSyntheticRepo: %v", err)
		}
	})
	if n != 1 {
		t.Fatalf("ValidateSyntheticRepo ran %d full checks after a stamped pass, want 1", n)
	}
}

// TestValidateSyntheticRepoStampedNoticesEveryChange is the self-heal contract.
// Each change below is one ValidateSyntheticRepo rejects; the stamped variant
// must notice it after a cache was verified, both later in the same process (a
// long-lived supervisor) and in a new process that has only the receipt.
func TestValidateSyntheticRepoStampedNoticesEveryChange(t *testing.T) {
	const packRoot = "internal/bootstrap/packs/core"
	changes := []struct {
		name         string
		needsCtime   bool
		change       func(t *testing.T, dst string)
		wantInReason string
	}{
		{
			name: "content rewritten at a new size",
			change: func(t *testing.T, dst string) {
				writeFile(t, filepath.Join(dst, corruptionTarget), "[pack]\nname = \"tampered\"\n")
			},
			wantInReason: "content differs",
		},
		{
			name:       "content rewritten at the same size with its mtime put back",
			needsCtime: true,
			change: func(t *testing.T, dst string) {
				target := filepath.Join(dst, corruptionTarget)
				rewriteKeepingSizeAndMtime(t, target)
			},
			wantInReason: "content differs",
		},
		{
			name: "a file's mode changed",
			change: func(t *testing.T, dst string) {
				if err := os.Chmod(filepath.Join(dst, corruptionTarget), 0o600); err != nil {
					t.Fatalf("Chmod: %v", err)
				}
			},
			wantInReason: "mode",
		},
		{
			name: "a file deleted",
			change: func(t *testing.T, dst string) {
				if err := os.Remove(filepath.Join(dst, corruptionTarget)); err != nil {
					t.Fatalf("Remove: %v", err)
				}
			},
			wantInReason: corruptionTarget,
		},
		{
			name: "an empty directory added deep in a pack",
			change: func(t *testing.T, dst string) {
				if err := os.Mkdir(filepath.Join(dst, packRoot, "stray-dir"), 0o755); err != nil {
					t.Fatalf("Mkdir: %v", err)
				}
			},
			wantInReason: "unexpected directory",
		},
		{
			name: "a file added deep in a pack",
			change: func(t *testing.T, dst string) {
				writeFile(t, filepath.Join(dst, packRoot, "stray.toml"), "x = 1\n")
			},
			wantInReason: "unexpected file",
		},
		{
			name: "a file added at the cache root",
			change: func(t *testing.T, dst string) {
				writeFile(t, filepath.Join(dst, "stray.txt"), "x\n")
			},
			wantInReason: "unexpected file",
		},
		{
			name: "a file replaced by a symlink to the same content",
			change: func(t *testing.T, dst string) {
				target := filepath.Join(dst, corruptionTarget)
				copyPath := filepath.Join(t.TempDir(), "pack.toml")
				data, err := os.ReadFile(target)
				if err != nil {
					t.Fatalf("ReadFile: %v", err)
				}
				writeFile(t, copyPath, string(data))
				if err := os.Remove(target); err != nil {
					t.Fatalf("Remove: %v", err)
				}
				if err := os.Symlink(copyPath, target); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			},
			wantInReason: "symlink",
		},
	}
	for _, mode := range []string{"same process", "fresh process"} {
		for _, tc := range changes {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				dst := materializeTestRepo(t)
				if tc.needsCtime || mode == "fresh process" {
					requireChangeTime(t, dst)
				}
				mustValidateStamped(t, dst)
				fsystest.WaitForClockPast(t, dst)

				tc.change(t, dst)
				if mode == "fresh process" {
					modelFreshProcess(t)
				}

				err := ValidateSyntheticRepoStamped(dst, Repository, testCommit)
				if err == nil {
					t.Fatal("a changed cache validated clean on the strength of an earlier verdict")
				}
				if !strings.Contains(err.Error(), tc.wantInReason) {
					t.Fatalf("error = %v, want it to mention %q", err, tc.wantInReason)
				}
			})
		}
	}
}

// TestValidateSyntheticRepoStampedRepairedCacheValidates pins the other half of
// self-heal: a failed verdict is never remembered, so once the cache is
// rewritten the next check passes.
func TestValidateSyntheticRepoStampedRepairedCacheValidates(t *testing.T) {
	dst := materializeTestRepo(t)
	mustValidateStamped(t, dst)
	fsystest.WaitForClockPast(t, dst)
	writeFile(t, filepath.Join(dst, corruptionTarget), "[pack]\nname = \"tampered\"\n")
	if err := ValidateSyntheticRepoStamped(dst, Repository, testCommit); err == nil {
		t.Fatal("corrupted cache validated clean")
	}

	if err := MaterializeSyntheticRepo(dst, Repository, testCommit); err != nil {
		t.Fatalf("re-materializing: %v", err)
	}
	mustValidateStamped(t, dst)
}

// TestValidateSyntheticRepoStampedKeepsTheReceiptOutsideTheCache pins where the
// receipt lives: beside the cache directory, never in it, so writing it changes
// nothing the stamp or the strict file-set check looks at.
func TestValidateSyntheticRepoStampedKeepsTheReceiptOutsideTheCache(t *testing.T) {
	dst := materializeTestRepo(t)
	requireChangeTime(t, dst)
	mustValidateStamped(t, dst)

	receipt := syntheticReceiptPath(dst)
	if filepath.Dir(receipt) != filepath.Dir(dst) {
		t.Fatalf("receipt %s is not beside the cache directory %s", receipt, dst)
	}
	if _, err := os.Stat(receipt); err != nil {
		t.Fatalf("no receipt after a passing full check: %v", err)
	}
	if err := ValidateSyntheticRepo(dst, Repository, testCommit); err != nil {
		t.Fatalf("the strict check rejects the cache after a receipt was written: %v", err)
	}
	modelFreshProcess(t)
	if n := fullChecksDuring(t, func() { mustValidateStamped(t, dst) }); n != 0 {
		t.Fatalf("writing the receipt invalidated it: a fresh process ran %d full checks, want 0", n)
	}
}

// TestValidateSyntheticRepoStampedIgnoresAForeignReceipt pins that a receipt
// only vouches for the exact tree and identity it was written for.
func TestValidateSyntheticRepoStampedIgnoresAForeignReceipt(t *testing.T) {
	dst := materializeTestRepo(t)
	requireChangeTime(t, dst)
	mustValidateStamped(t, dst)
	modelFreshProcess(t)

	if err := os.WriteFile(syntheticReceiptPath(dst), []byte("not a receipt for this tree\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if n := fullChecksDuring(t, func() { mustValidateStamped(t, dst) }); n != 1 {
		t.Fatalf("a foreign receipt was trusted: %d full checks, want 1", n)
	}
	modelFreshProcess(t)
	if n := fullChecksDuring(t, func() { mustValidateStamped(t, dst) }); n != 0 {
		t.Fatalf("the full check did not rewrite the foreign receipt: %d full checks, want 0", n)
	}
}

// TestValidateSyntheticRepoFailureRevokesTheReceipt pins what happens when the
// stamp misses a corruption (a receipt that vouches for a bad tree, here forged
// for it): the strict check still finds it, and it must withdraw the receipt so
// the stamped variant stops trusting the tree.
func TestValidateSyntheticRepoFailureRevokesTheReceipt(t *testing.T) {
	dst := materializeTestRepo(t)
	requireChangeTime(t, dst)
	mustValidateStamped(t, dst)
	fsystest.WaitForClockPast(t, dst)

	writeFile(t, filepath.Join(dst, corruptionTarget), "[pack]\nname = \"tampered\"\n")
	marker, err := checkSyntheticMarker(dst, Repository, testCommit)
	if err != nil {
		t.Fatalf("checkSyntheticMarker: %v", err)
	}
	forged, ok, err := syntheticTreeReceipt(dst, Repository, marker)
	if err != nil || !ok {
		t.Fatalf("computing the corrupted tree's receipt: ok=%v err=%v", ok, err)
	}
	recordSyntheticVerification(dst, forged, true)
	modelFreshProcess(t)
	if err := ValidateSyntheticRepoStamped(dst, Repository, testCommit); err != nil {
		t.Fatalf("premise: the forged receipt should be trusted, got %v", err)
	}

	if err := ValidateSyntheticRepo(dst, Repository, testCommit); err == nil {
		t.Fatal("the strict check accepted a corrupted cache")
	}
	if _, err := os.Stat(syntheticReceiptPath(dst)); !os.IsNotExist(err) {
		t.Fatalf("the receipt survived a failed strict check (stat err %v)", err)
	}
	if err := ValidateSyntheticRepoStamped(dst, Repository, testCommit); err == nil {
		t.Fatal("the stamped check still trusts a tree the strict check rejected")
	}
}

// TestValidateSyntheticRepoFailureWritesNoReceipt pins that only a passing full
// check publishes a verdict.
func TestValidateSyntheticRepoFailureWritesNoReceipt(t *testing.T) {
	dst := materializeTestRepo(t)
	writeFile(t, filepath.Join(dst, corruptionTarget), "[pack]\nname = \"tampered\"\n")

	if err := ValidateSyntheticRepoStamped(dst, Repository, testCommit); err == nil {
		t.Fatal("corrupted cache validated clean")
	}
	if _, err := os.Stat(syntheticReceiptPath(dst)); !os.IsNotExist(err) {
		t.Fatalf("a failed check left a receipt (stat err %v)", err)
	}
}

// TestValidateSyntheticRepoStampedToleratesAnUnwritableReceipt pins that the
// receipt is only an optimization: a cache root the process cannot write still
// validates, it just costs the next process a full check.
func TestValidateSyntheticRepoStampedToleratesAnUnwritableReceipt(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions enforced on the caller")
	}
	dst := materializeTestRepo(t)
	parent := filepath.Dir(dst)
	if err := os.Chmod(parent, 0o555); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })

	mustValidateStamped(t, dst)
	if _, err := os.Stat(syntheticReceiptPath(dst)); !os.IsNotExist(err) {
		t.Fatalf("a receipt appeared in a read-only directory (stat err %v)", err)
	}
}

// rewriteKeepingSizeAndMtime replaces target's bytes with different bytes of
// the same length and puts its mtime back, the way cp -p or rsync --times
// would: only the change time still moves.
func rewriteKeepingSizeAndMtime(t *testing.T, target string) {
	t.Helper()
	original, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	before, err := os.Lstat(target)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	changed := []byte(strings.Repeat("#", len(original)))
	if string(changed) == string(original) {
		t.Fatal("the rewrite must change the content")
	}
	if err := os.WriteFile(target, changed, before.Mode().Perm()); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chtimes(target, before.ModTime(), before.ModTime()); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	after, err := os.Lstat(target)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("premise: size and mtime must be unchanged (%d/%v -> %d/%v)",
			before.Size(), before.ModTime(), after.Size(), after.ModTime())
	}
}
