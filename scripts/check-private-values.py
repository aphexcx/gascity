#!/usr/bin/env python3
"""Refuse private values this public repository removed, and a run capture it took out.

REVIEW.md: nothing private goes in any file, and no evidence goes on the
branch. Docs and test fixtures of this fork once carried a home-directory
path, people's names, and real chat channel, file and message ids. Each was
replaced with a made-up value. This guard fails when one of them comes back,
whether typed again or carried in by a merge of an older branch that still
holds the old lines. It also fails when the removed run capture is back.

The words are listed as SHA-256 digests, so the guard republishes none of
them. A digest is of one word as WordMatcher splits text: ASCII letters
lowercased, digits kept, every other byte a separator. A short word's digest
can be found by guessing, so the list keeps the words out of view, not out
of reach of a search. To add a word, lowercase it and run

    printf '%s' WORD | shasum -a 256

and never put the word itself in a commit, a pull request or a test.

Not refused, and why: upstream's own home paths, chat ids and release-gate
records. A pattern rule would refuse upstream's lines and every upmerge.

Usage: check-private-values.py [REPO_ROOT]   (default: the git top level)
Exit 0 when clean, 1 on a finding, 2 when the scan cannot run (fails closed).
"""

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

# A hook's environment can point git at another repository or index.
_GIT_LOCATION_ENV = (
    "GIT_DIR",
    "GIT_WORK_TREE",
    "GIT_INDEX_FILE",
    "GIT_OBJECT_DIRECTORY",
    "GIT_COMMON_DIR",
)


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

    def scan(self, rel, data):
        """Return one finding per listed word in data, naming the file and line, never the word."""
        if b"\0" in data[:BINARY_SNIFF_BYTES]:
            return []
        findings = []
        for match in _WORD.finditer(data):
            word = match.group()
            if len(word) > MAX_WORD_LEN:
                continue
            kind = self.kind(word.lower())
            if kind:
                line = data.count(b"\n", 0, match.start()) + 1
                findings.append(
                    f"{rel}:{line}: {kind} that this public repository removed is back; "
                    "use a made-up value"
                )
        return findings


def _git_env():
    return {k: v for k, v in os.environ.items() if k not in _GIT_LOCATION_ENV}


def tracked_files(root):
    """Return the tracked paths of the work tree at root, relative and slash-separated."""
    out = subprocess.run(
        ["git", "-C", root, "ls-files", "-z"],
        check=True,
        stdout=subprocess.PIPE,
        env=_git_env(),
    ).stdout
    return [os.fsdecode(path) for path in out.split(b"\0") if path]


def check(root, digests=None, removed_paths=REMOVED_EVIDENCE_PATHS):
    """Return the findings for the tracked tree at root.

    Tracked symlinks are not followed, and a tracked path missing from the
    work tree is skipped.
    """
    files = tracked_files(root)
    if not files:
        raise RuntimeError(f"git ls-files in {root} listed no files")

    findings = []
    present = set(files)
    for rel in removed_paths:
        if rel in present:
            findings.append(
                f"{rel}: a run capture this repository took out is back; keep captures in "
                "the work item's evidence, outside the repository (REVIEW.md)"
            )

    matcher = WordMatcher(REMOVED_PRIVATE_WORDS if digests is None else digests)
    for rel in files:
        path = os.path.join(root, rel)
        try:
            mode = os.lstat(path).st_mode
        except FileNotFoundError:
            continue
        if not stat.S_ISREG(mode):
            continue
        with open(path, "rb") as handle:
            data = handle.read()
        findings.extend(matcher.scan(rel, data))
    return findings


def _toplevel():
    out = subprocess.run(
        ["git", "rev-parse", "--show-toplevel"],
        check=True,
        stdout=subprocess.PIPE,
        env=_git_env(),
    ).stdout
    return os.fsdecode(out.strip())


def main(argv):
    if len(argv) > 2:
        print("usage: check-private-values.py [REPO_ROOT]", file=sys.stderr)
        return 2
    try:
        root = argv[1] if len(argv) == 2 else _toplevel()
        findings = check(root)
    except (OSError, RuntimeError, subprocess.CalledProcessError) as exc:
        print(f"check-private-values: cannot scan: {exc}", file=sys.stderr)
        return 2
    for finding in findings:
        print(f"check-private-values: {finding}", file=sys.stderr)
    if findings:
        print(f"check-private-values: {len(findings)} finding(s)", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
