package builtinpacks

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/gastownhall/gascity/internal/fsys"
)

// A passing full check of a synthetic cache is recorded as a receipt: a hash of
// the cache's identity (repository, commit, binary content hash, marker schema)
// and of its stat stamp, the lstat of the root and of every directory and file
// the cache may hold. ValidateSyntheticRepoStamped accepts a cache whose current
// receipt equals a recorded one without walking the tree or reading its files.
//
// Why the stamp sees every change the full check rejects:
//
//   - An edit to a file moves its size, mtime or ctime; a chmod moves its mode
//     and ctime. Size and mtime alone miss an edit that preserves both (cp -p,
//     rsync --times), and no standard syscall lets userspace set ctime back.
//   - A file or directory added, removed or renamed anywhere moves the mtime of
//     the directory holding it, and every directory the cache may hold is
//     stamped. A directory is stamped by its own entry, not by listing it, so
//     the stamp opens no directory.
//   - A file replaced by a symlink or a directory fails the stamp's type check.
//
// The residual blind spot is a change landing in the same coarse timestamp
// granule as the cache's last legitimate write with the same size, mode and
// inode times, which a materialized cache, written once and then only read,
// does not meet.
//
// The verdict lives in this process (verifiedSyntheticRepos), so a long-lived
// process restamps on every question and still finds a file corrupted while it
// runs, and in a receipt file beside the cache directory, so a new process can
// reuse it. The receipt is written only where the stat carries a change time:
// without it the stamp misses the size-and-mtime-preserving edit above, which a
// verdict that dies with the process tolerates (the next process checks in
// full) and one that outlives it must not. It lives beside the directory, not
// in it, so writing it moves nothing the stamp or the file-set check looks at.
//
// The receipt has the cache's own trust boundary: whoever can rewrite the cache
// can rewrite the receipt. It guards against drift and corruption, not against
// an adversary with write access to the gc home.

// syntheticReceiptVersion is folded into every receipt, so a change to what a
// receipt covers retires every receipt written before it.
const syntheticReceiptVersion = "gc-bundled-pack-cache-receipt-v1"

// verifiedSyntheticRepos holds the receipt of the last passing full check of
// each cache directory in this process, by cleaned path.
var verifiedSyntheticRepos sync.Map // string -> string

// syntheticRepoFullChecks counts the full checks (tree walk and content reads)
// this process ran.
var syntheticRepoFullChecks atomic.Int64

// SyntheticRepoFullChecks reports how many full checks of a synthetic cache
// (the tree walk and the content compare) this process has run, through either
// validator. Tests read it to pin what a readiness pass costs.
func SyntheticRepoFullChecks() int64 {
	return syntheticRepoFullChecks.Load()
}

// syntheticReceiptPath returns where the receipt for the cache at dir lives: a
// hidden file beside the directory.
func syntheticReceiptPath(dir string) string {
	clean := filepath.Clean(dir)
	return filepath.Join(filepath.Dir(clean), "."+filepath.Base(clean)+".verified")
}

// syntheticTreeReceipt returns the receipt the cache at dir would carry now:
// the hash of marker's identity and of the stat stamp of every path the
// repository's cache may hold. durable reports whether every stamped entry
// carried a change time, which is what lets the receipt outlive the process. An
// error means an expected path is missing or of the wrong type; the full check
// then names it.
func syntheticTreeReceipt(dir, repository string, marker syntheticMarker) (receipt string, durable bool, err error) {
	entries, err := syntheticStampEntries(repository)
	if err != nil {
		return "", false, err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%d\x00", syntheticReceiptVersion, marker.Repository, marker.Commit, marker.ContentHash, marker.Schema) //nolint:errcheck // hash.Write never errors
	durable = true
	stamp := func(entry syntheticStampEntry) error {
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(entry.rel)))
		if err != nil {
			return err
		}
		if (entry.dir && !info.IsDir()) || (!entry.dir && !info.Mode().IsRegular()) {
			return fmt.Errorf("bundled pack cache entry %q has type %s", entry.rel, info.Mode().Type())
		}
		ctime, ok := fsys.ChangeTimeNanos(info)
		durable = durable && ok
		fmt.Fprintf(h, "%s\x00%d\x00%d\x00%d\x00%d\x00", entry.rel, uint32(info.Mode()), info.Size(), info.ModTime().UnixNano(), ctime) //nolint:errcheck // hash.Write never errors
		return nil
	}
	if err := stamp(syntheticStampEntry{rel: ".", dir: true}); err != nil {
		return "", false, err
	}
	for _, entry := range entries {
		if err := stamp(entry); err != nil {
			return "", false, err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), durable, nil
}

// syntheticRepoVerified reports whether receipt was recorded for dir by a
// passing full check: in this process, or, when the receipt is durable, by any
// process through the receipt file.
func syntheticRepoVerified(dir, receipt string, durable bool) bool {
	key := filepath.Clean(dir)
	if recorded, ok := verifiedSyntheticRepos.Load(key); ok && recorded.(string) == receipt {
		return true
	}
	if !durable {
		return false
	}
	data, err := os.ReadFile(syntheticReceiptPath(dir))
	if err != nil || string(data) != receipt+"\n" {
		return false
	}
	verifiedSyntheticRepos.Store(key, receipt)
	return true
}

// recordSyntheticVerification records a passing full check of dir. The receipt
// file is an optimization: when it cannot be written (a read-only gc home), the
// verdict still holds for this process and the next process runs one full check
// of its own, so the write error is deliberately not the validation's.
func recordSyntheticVerification(dir, receipt string, durable bool) {
	verifiedSyntheticRepos.Store(filepath.Clean(dir), receipt)
	if !durable {
		return
	}
	_ = fsys.WriteFileIfContentOrModeChangedAtomic(fsys.OSFS{}, syntheticReceiptPath(dir), []byte(receipt+"\n"), 0o644)
}

// revokeSyntheticVerification withdraws every verdict recorded for dir after a
// full check failed, so a stamp that missed the failure (see the blind spot
// above) cannot keep vouching for the tree.
func revokeSyntheticVerification(dir string) error {
	verifiedSyntheticRepos.Delete(filepath.Clean(dir))
	if err := os.Remove(syntheticReceiptPath(dir)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("withdrawing bundled pack cache receipt: %w", err)
	}
	return nil
}

// syntheticStampEntry is one path a repository's cache may hold, relative to
// the cache root in slash form.
type syntheticStampEntry struct {
	rel string
	dir bool
}

// syntheticStampEntriesCache memoizes the sorted stamp entries by repository;
// like the allowed-path sets they derive from content embedded in the binary.
var syntheticStampEntriesCache sync.Map // string -> []syntheticStampEntry

// syntheticStampEntries returns every directory and file a cache for
// repository may hold, in a fixed order. Callers must treat it as read-only.
func syntheticStampEntries(repository string) ([]syntheticStampEntry, error) {
	if cached, ok := syntheticStampEntriesCache.Load(repository); ok {
		return cached.([]syntheticStampEntry), nil
	}
	files, dirs, err := syntheticRepoAllowedPaths(repository)
	if err != nil {
		return nil, err
	}
	entries := make([]syntheticStampEntry, 0, len(files)+len(dirs))
	for rel := range dirs {
		entries = append(entries, syntheticStampEntry{rel: rel, dir: true})
	}
	for rel := range files {
		entries = append(entries, syntheticStampEntry{rel: rel})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	if KnownRepository(repository) {
		syntheticStampEntriesCache.Store(repository, entries)
	}
	return entries, nil
}
