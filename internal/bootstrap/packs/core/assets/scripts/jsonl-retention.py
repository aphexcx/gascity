"""Bound the private, writer-owned local Git archive. Never force a push."""
import fcntl
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile

SNAPSHOT = re.compile(r"backup ([0-9-]+T[0-9:]+Z): exported=([1-9][0-9]*)/\2 records=[0-9]+")
IDENTITY = {"GIT_" + role + "_" + key: value
            for role in ("AUTHOR", "COMMITTER")
            for key, value in (("NAME", "Gas Town Daemon"), ("EMAIL", "daemon@gastown.local"))}


def git(*args, data=None):
    return subprocess.run(["git", "--no-replace-objects", *args], input=data,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, check=True,
                          env={**os.environ, **IDENTITY, "GIT_OPTIONAL_LOCKS": "0"}).stdout.rstrip("\n")


def snapshot(tree):
    entries = {}
    for entry in git("ls-tree", "-r", "-z", tree).split("\0"):
        if not entry:
            continue
        metadata, path = entry.split("\t", 1)
        mode, kind, oid = metadata.split()
        if mode not in ("100644", "100755") or kind != "blob":
            raise ValueError
        entries[path] = oid
    # The flat and scoped files are mirrors, not separate generations.
    scopes = {p[:-6] for p in entries if "/" not in p and p.endswith(".jsonl")}
    if not scopes or any(entries[s + ".jsonl"] != entries.get(s + "/issues.jsonl") for s in scopes):
        raise ValueError
    return scopes


def retain(apply):
    if apply:
        receipts = Path(os.environ.get("GC_RETENTION_RECEIPTS", ""))
        if (not receipts.is_absolute() or receipts.is_symlink() or not receipts.is_dir()
                or not receipts.stat().st_mode & (stat.S_IWUSR | stat.S_IWGRP | stat.S_IWOTH)
                or not os.access(receipts, os.W_OK | os.X_OK)):
            raise ValueError("unsafe or unavailable receipt directory")
    dot = Path(".git")
    if dot.is_symlink() or not dot.is_dir() or Path(git("rev-parse", "--absolute-git-dir")) != dot.resolve():
        return
    if git("remote") or git("rev-parse", "--is-shallow-repository") != "false":
        return
    branch = git("symbolic-ref", "HEAD")
    if (not branch.startswith("refs/heads/") or git("for-each-ref", "--format=%(refname)") != branch
            or git("status", "--porcelain") or (dot / "worktrees").exists()):
        return
    history = git("log", "--format=%H %T %s", "HEAD").splitlines()
    if len(history) < 3:
        return
    # Refuse incomplete exports, spike evidence, merges and unknown history.
    if git("rev-list", "--merges", "--max-count=1", "HEAD"):
        return
    commits = []
    for line in history:
        oid, tree, subject = line.split(" ", 2)
        match = SNAPSHOT.fullmatch(subject)
        if not match:
            return
        commits.append((oid, tree, subject, match))
    newest, previous = commits[:2]
    scopes = snapshot(newest[1])
    if scopes != snapshot(previous[1]) or any(int(c[3][2]) != len(scopes) for c in commits):
        return
    # Exclude the two retained trees, including shared blobs. Packed disk
    # sizes are estimates. Normal Git GC retains its concurrent-writer grace.
    objects = git("rev-list", "--objects", "--no-object-names", commits[2][0],
                  "^" + newest[1], "^" + previous[1])
    sizes = git("cat-file", "--batch-check=%(objectsize:disk)", data=objects + "\n")
    size = sum(int(n) for n in sizes.splitlines())
    line = f"{'removed' if apply else 'would-remove'} jsonl {commits[2][3][1]} bytes={size}"
    if apply:
        git("fsck", "--no-reflogs", "--no-dangling")
        parent = git("commit-tree", previous[1], "-m", previous[2])
        tip = git("commit-tree", newest[1], "-p", parent, "-m", newest[2])
        if (git("rev-parse", tip + "^{tree}") != newest[1]
                or git("rev-parse", tip + "^^{tree}") != previous[1] or git("remote")):
            raise ValueError
        # Prove the directory accepts the complete line before changing HEAD.
        # Delivery only sees receipt-* after the compare-and-swap succeeds.
        out = tempfile.NamedTemporaryFile(mode="w", dir=receipts, prefix=".receipt-", delete=False)
        staged = Path(out.name)
        try:
            with out:
                out.write(line + "\n")
                out.flush()
                os.fsync(out.fileno())
            git("update-ref", branch, tip, newest[0])
        except (OSError, subprocess.CalledProcessError):
            staged.unlink(missing_ok=True)
            raise
        staged.rename(staged.with_name(staged.name[1:]))
    print(line, flush=True)
    if apply:
        git("reflog", "expire", "--expire-unreachable=now", "--rewrite", "HEAD", branch)
        git("gc", "--quiet")


if __name__ == "__main__":
    try:
        apply = sys.argv[1:] == ["--apply"]
        if apply:
            # Only the writer may apply. Require its inherited lock and
            # receipt directory before even constructing replacement commits.
            if (os.environ.get("GC_RETENTION_APPLY") != "1"
                    or Path.cwd().name != "jsonl-archive"
                    or not os.path.samestat(os.fstat(8), Path.cwd().parent.stat())):
                raise ValueError
            fcntl.flock(8, fcntl.LOCK_EX | fcntl.LOCK_NB)
        retain(apply)
    except (OSError, ValueError, subprocess.CalledProcessError):
        sys.exit("jsonl retention stopped: archive or receipt directory could not be verified")
