#!/usr/bin/env python3
"""Refuse private values this public repository removed, and a run capture it took out.

REVIEW.md: nothing private goes in any file, and no evidence goes on the
branch. Docs and test fixtures of this fork once carried a home-directory
path, people's names, and real chat channel, file and message ids. Each was
replaced with a made-up value. This guard fails when one of them comes back,
whether typed again or carried in by a merge of an older branch that still
holds the old lines. It also fails when the removed run capture is back.

What is scanned, from git's top level: every tracked path's name, every
tracked regular file's contents, and every tracked symlink's target string.
Git publishes all three. No symlink is followed: a tracked symlink's target
is read as a string, and a folder above a tracked path that is now a symlink
is not entered; a top level that is a symlink by the time it is opened
fails the scan. A tracked path git does not see in the work tree (gone, or
under a folder that is gone, a regular file or a symlink) is checked by its
name only. A word in a folder's name is one finding for the folder, not one
per tracked path under it.

The words are listed as SHA-256 digests, so the guard republishes none of
them. A digest is of one word as WordMatcher splits text: ASCII letters
lowercased, digits kept, every other byte a separator. A short word's digest
can be found by guessing, so the list keeps the words out of view, not out
of reach of a search. To add a word, lowercase it and run

    printf '%s' WORD | shasum -a 256

and never put the word itself in a commit, a pull request or a test. The
guard's messages name the path, the line and the kind of value; a listed
word inside a path or any other text they print becomes [redacted].

Not refused, and why: upstream's own home paths, chat ids and release-gate
records. A pattern rule would refuse upstream's lines and every upmerge.

Usage: check-private-values.py [DIR]   (default: the current directory)
DIR may be any directory of the work tree; the whole tree is scanned.
Exit 0 when clean, 1 on a finding, 2 when the scan cannot run (fails closed).
"""

import errno
import hashlib
import os
import re
import stat
import subprocess
import sys

REMOVED_PRIVATE_WORDS = {
    "a4fb39948517687f78a97d128b1b7e06e728e84eb4d6f03be16060234c4ef19d": "a home-directory user name",
    "403d2fae34c2864bc684886011a47f783bb7a8da8e2aba921d20097f6e92310f": "a person's name",
    "ce4e149f7e786b226e23bbefe9e0075a96b4abcda9dfb36a08a136205386d21c": "a person's name",
    "8e924025a26c584ad4ac6365116e09b852ae6b7016da4c0851e269348d93c228": "a person's name",
    "e215516ccb426384413a11fe11f555cc5632ec48fd80187b8f2939d01f00ecc3": "a chat channel id",
    "c520101a88432a63d223ef25ac7740fe42bc509ada06cf43ac27f19ecc67e038": "a chat channel id",
    "e16df8e7f961661fd59b911a02f35dae73a3323b5904f16752f0d46cf83c0d7e": "a chat channel id",
    "83b78579ca359a54e693675768303223a7eaae64dfef190c7865ee57ff6455af": "a chat file id",
    "87dcc213d98dc252a039bd60a2fd030421cffcf8139e1da2907e4282c97a18c3": "a chat message time",
    "d98b30aa04e0f6b394427833370dd39697f5e6421a85bfb98f2fab99692fe0d4": "a chat message time",
    "b794c7571d360f5b7fb4211102ed341fdcce3d0ee8fe130a1006a65623725148": "a chat message time",
}

# Run captures taken out of the tree. Upstream still carries this file and
# the fork's copy came in by a cherry-pick, so the first upmerge of the
# upstream commit that added it adds it again; delete it in that merge.
REMOVED_EVIDENCE_PATHS = ("release-gates/renew-october-test-policy-waivers-gate.md",)

# Every listed word is far shorter. Longer runs (base64, hashes in a built
# bundle) are skipped instead of hashed.
MAX_WORD_LEN = 64

# git's own test: a NUL byte in the first 8000 bytes makes a file binary.
BINARY_SNIFF_BYTES = 8000

_WORD = re.compile(rb"[A-Za-z0-9]+")
# The same split over printed text (a str): its words are the same ASCII runs.
_TEXT_WORD = re.compile(r"[A-Za-z0-9]+")

# What a message prints in place of a listed word.
REDACTED = "[redacted]"

# A hook's environment can point git at another repository or index.
_GIT_LOCATION_ENV = (
    "GIT_DIR",
    "GIT_WORK_TREE",
    "GIT_INDEX_FILE",
    "GIT_OBJECT_DIRECTORY",
    "GIT_COMMON_DIR",
)

# A tracked path is reached from git's top level one name at a time, each
# opened without following a symlink. O_NONBLOCK: a FIFO put in a path's
# place never hangs the open.
_NO_FOLLOW = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC


def _search_only(module):
    """Return the flag that opens a folder for search only, or O_RDONLY where module has none.

    module is os (a stand-in in tests). A search-only descriptor needs no
    read permission on the folder, and a path is reached through it with
    the folder's search permission, as git reaches it; a read open needs
    the read permission too. O_PATH is Linux's, O_SEARCH macOS's and the
    BSDs'.
    """
    return getattr(module, "O_PATH", 0) or getattr(module, "O_SEARCH", 0) or module.O_RDONLY


# How a folder is opened, git's top level among them: for search only where
# the platform can, never through a symlink.
_FOLDER = _search_only(os) | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC

# Opening a folder above a tracked path fails with one of these when git sees
# no such path in the work tree: the folder is gone, or is a regular file or
# a symlink now (ENOTDIR or ELOOP, by platform).
_NOT_IN_WORK_TREE = frozenset((errno.ENOENT, errno.ENOTDIR, errno.ELOOP))


class WordMatcher:
    """Finds words whose SHA-256 digest is listed, remembering each word's answer."""

    def __init__(self, digests):
        self._digests = dict(digests)
        self._seen = {}

    def kind(self, word):
        """Return what the listed word was, or "" when word is not listed."""
        kind = self._seen.get(word)
        if kind is None:
            kind = self._digests.get(hashlib.sha256(word).hexdigest(), "")
            self._seen[word] = kind
        return kind

    def listed(self, data):
        """Yield (offset, kind) for each listed word in the bytes data."""
        for match in _WORD.finditer(data):
            word = match.group()
            if len(word) > MAX_WORD_LEN:
                continue
            kind = self.kind(word.lower())
            if kind:
                yield match.start(), kind

    def redact(self, text):
        """Return text with every listed word in it replaced by REDACTED."""

        def shown(match):
            word = match.group()
            return REDACTED if self.kind(word.lower().encode("ascii")) else word

        return _TEXT_WORD.sub(shown, text)

    def scan(self, rel, data):
        """Return one finding per listed word in data, naming the file and line, never the word."""
        if b"\0" in data[:BINARY_SNIFF_BYTES]:
            return []
        findings = []
        for start, kind in self.listed(data):
            line = data.count(b"\n", 0, start) + 1
            findings.append(
                f"{self.redact(rel)}:{line}: {kind} that this public repository removed "
                "is back; use a made-up value"
            )
        return findings

    def scan_name(self, rel, data, where):
        """Return one finding per listed word in data, the path's name or the symlink's target."""
        return [
            f"{self.redact(rel)}: {kind} that this public repository removed is back in "
            f"{where}; use a made-up value"
            for _, kind in self.listed(data)
        ]


def _git_env():
    return {k: v for k, v in os.environ.items() if k not in _GIT_LOCATION_ENV}


def _git(*args):
    """Return git's stdout; a failure raises RuntimeError with git's own message in it.

    An argument may be a str, bytes or a path object; each is decoded to a
    str first, so the message can join them.
    """
    args = [os.fsdecode(arg) for arg in args]
    done = subprocess.run(
        ["git", *args],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=_git_env(),
    )
    if done.returncode != 0:
        said = done.stderr.decode("utf-8", "replace").strip()
        raise RuntimeError(f"git {' '.join(args)} exited {done.returncode}: {said}")
    return done.stdout


def toplevel(root):
    """Return the top level of the git work tree that holds the directory root."""
    out = _git("-C", root, "rev-parse", "--show-toplevel")
    # git ends its answer with one newline; a newline before it is the name's own.
    top = os.fsdecode(out.removesuffix(b"\n"))
    if not top:
        raise RuntimeError(f"{os.fsdecode(root)} is not in a git work tree")
    return top


def tracked_files(top):
    """Return the tracked paths of the work tree at top, relative and slash-separated."""
    out = _git("-C", top, "ls-files", "-z")
    return [os.fsdecode(path) for path in out.split(b"\0") if path]


def check(root, digests=None, removed_paths=REMOVED_EVIDENCE_PATHS):
    """Return the findings for the tracked tree of the work tree that holds root.

    The scan starts at git's top level, so a subdirectory never narrows it.
    Each folder's name is matched once and each tracked path's own name once.
    What the work tree holds at a tracked path is matched as _scan_entry
    reads it, never through a symlink. A listed word in a printed path is
    redacted.
    """
    top = toplevel(root)
    files = tracked_files(top)
    if not files:
        raise RuntimeError(f"git ls-files in {top} listed no files")

    matcher = WordMatcher(REMOVED_PRIVATE_WORDS if digests is None else digests)
    findings = []
    present = set(files)
    for rel in removed_paths:
        if rel in present:
            findings.append(
                f"{matcher.redact(rel)}: a run capture this repository took out is back; "
                "keep captures in the work item's evidence, outside the repository (REVIEW.md)"
            )

    for path, name, where in _names(files):
        findings.extend(matcher.scan_name(path, os.fsencode(name), where))

    # The top level is opened like any folder under it: a symlink put in its
    # place since git named it is never followed. git names it resolved, so
    # a checkout reached through a symlinked parent still opens.
    try:
        top_fd = os.open(top, _FOLDER)
    except OSError as exc:
        raise _cannot_read(matcher, top, exc) from None
    try:
        for rel in files:
            try:
                findings.extend(_scan_entry(matcher, top_fd, rel))
            except OSError as exc:
                raise _cannot_read(matcher, rel, exc) from None
    finally:
        os.close(top_fd)
    return findings


def _names(files):
    """Yield (path, name, where) once for each folder of the tracked paths and once per path.

    path is what a finding prints, name the last part of it to match.
    """
    folders = set()
    for rel in files:
        parts = rel.split("/")
        for depth in range(1, len(parts)):
            folder = "/".join(parts[:depth])
            if folder not in folders:
                folders.add(folder)
                yield folder, parts[depth - 1], "the folder's name"
        yield rel, parts[-1], "the path's name"


def _scan_entry(matcher, top_fd, rel):
    """Return the findings in what the work tree holds at the tracked path rel.

    A symlink's target string is matched and a regular file's contents are.
    Nothing is read when git sees no such path in the work tree, or for any
    other kind (a submodule's folder). An error reading it raises OSError.
    """
    *folders, name = rel.split("/")
    folder_fd = _open_folder(top_fd, folders)
    if folder_fd is None:
        return []
    try:
        try:
            mode = os.stat(name, dir_fd=folder_fd, follow_symlinks=False).st_mode
        except FileNotFoundError:
            return []
        if stat.S_ISLNK(mode):
            target = os.readlink(os.fsencode(name), dir_fd=folder_fd)
            return matcher.scan_name(rel, target, "the symlink's target")
        if not stat.S_ISREG(mode):
            return []
        # A symlink put in its place since the stat makes this open fail
        # (ELOOP). Anything else put there (a FIFO, whose nonblocking read
        # can return nothing at all) is refused before a read.
        with open(os.open(name, _NO_FOLLOW, dir_fd=folder_fd), "rb") as handle:
            if not stat.S_ISREG(os.fstat(handle.fileno()).st_mode):
                raise OSError(errno.EINVAL, "not a regular file since its stat")
            return matcher.scan(rel, handle.read())
    finally:
        os.close(folder_fd)


def _open_folder(top_fd, folders):
    """Return a new descriptor of the folder the names in folders lead to from top_fd.

    Each folder is opened without following a symlink. Return None when one
    of them is not a folder in the work tree: git sees no path under it then.
    """
    fd = os.dup(top_fd)
    for name in folders:
        try:
            child = os.open(name, _FOLDER, dir_fd=fd)
        except OSError as exc:
            if exc.errno in _NOT_IN_WORK_TREE:
                return None
            raise
        finally:
            os.close(fd)
        fd = child
    return fd


def _cannot_read(matcher, path, exc):
    """Return the error for a path the scan cannot read, its listed words redacted.

    path is a tracked path, or git's top level. Never the OSError's own
    text: it quotes the path with repr(), whose escapes (a tab as \\t, a
    byte as \\xa9) join a listed word to the letters before it, so the
    redaction would not see the word.
    """
    return RuntimeError(f"{matcher.redact(path)}: {exc.strerror or type(exc).__name__}")


def main(argv):
    if len(argv) > 2:
        print("usage: check-private-values.py [DIR]", file=sys.stderr)
        return 2
    try:
        findings = check(argv[1] if len(argv) == 2 else os.curdir)
    except (OSError, RuntimeError) as exc:
        # An error opening the top level or reading a tracked path comes
        # redacted (_cannot_read); git's own message and the directory given
        # can still name a path, so redact the text too.
        said = WordMatcher(REMOVED_PRIVATE_WORDS).redact(str(exc))
        print(f"check-private-values: cannot scan: {said}", file=sys.stderr)
        return 2
    for finding in findings:
        print(f"check-private-values: {finding}", file=sys.stderr)
    if findings:
        print(f"check-private-values: {len(findings)} finding(s)", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
