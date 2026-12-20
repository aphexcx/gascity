"""Proofs for check-private-values.py, with a made-up word in place of the listed ones."""

import hashlib
import importlib.util
import os
import re
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock


spec = importlib.util.spec_from_file_location(
    "check_private_values", Path(__file__).with_name("check-private-values.py")
)
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)

FIXTURE_WORD = b"zqxfixture7"
FIXTURE_DIGESTS = {hashlib.sha256(FIXTURE_WORD).hexdigest(): "a test word"}


def word_finding(rel, line):
    return (
        f"{rel}:{line}: a test word that this public repository removed is back; "
        "use a made-up value"
    )


class WordMatcherTests(unittest.TestCase):
    def test_finds_whole_words_in_any_case_with_their_lines(self):
        text = (
            b"one\n"
            b"/home/zqxfixture7/.config\n"
            b"ZQXFixture7-review\n"
            b"zqxfixture7s and xzqxfixture7 stay\n"
            b"user_zqxfixture7\n"
            b"last zqxfixture7"
        )
        got = check.WordMatcher(FIXTURE_DIGESTS).scan("f.txt", text)
        self.assertEqual(
            got,
            [
                word_finding("f.txt", 2),
                word_finding("f.txt", 3),
                word_finding("f.txt", 5),
                word_finding("f.txt", 6),
            ],
        )

    def test_never_prints_the_word(self):
        got = check.WordMatcher(FIXTURE_DIGESTS).scan("f.txt", b"zqxfixture7\n")
        self.assertEqual(len(got), 1)
        self.assertNotIn("zqxfixture7", got[0].lower())

    def test_skips_a_binary_file(self):
        got = check.WordMatcher(FIXTURE_DIGESTS).scan("blob.bin", b"a\0zqxfixture7\n")
        self.assertEqual(got, [])

    def test_listed_digests_are_sha256_hex_with_a_kind(self):
        self.assertTrue(check.REMOVED_PRIVATE_WORDS)
        for digest, kind in check.REMOVED_PRIVATE_WORDS.items():
            self.assertRegex(digest, re.compile(r"^[0-9a-f]{64}$"))
            self.assertTrue(kind)


class TreeCheckTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = os.path.join(self.tmp.name, "repo")
        os.mkdir(self.root)
        self.env = {
            k: v for k, v in os.environ.items() if k not in check._GIT_LOCATION_ENV
        }
        self.env["HOME"] = self.tmp.name
        self.env["GIT_CONFIG_NOSYSTEM"] = "1"
        self.git("init", "-q")

    def git(self, *args):
        subprocess.run(["git", "-C", self.root, *args], check=True, env=self.env)

    def write(self, rel, data):
        path = os.path.join(self.root, rel)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "wb") as handle:
            handle.write(data)

    def test_flags_tracked_words_and_a_removed_path_only(self):
        self.write("docs/a.md", b"intro\npath /Users/zqxfixture7/x\n")
        self.write("release-gates/old-capture.md", b"run output\n")
        self.write("notes.txt", b"zqxfixture7, untracked\n")
        self.git("add", "docs/a.md", "release-gates/old-capture.md")

        got = check.check(self.root, FIXTURE_DIGESTS, ("release-gates/old-capture.md",))

        self.assertEqual(len(got), 2)
        self.assertTrue(got[0].startswith("release-gates/old-capture.md: a run capture"))
        self.assertEqual(got[1], word_finding("docs/a.md", 2))

    def test_clean_tree_passes(self):
        self.write("docs/a.md", b"Alice and Bob\n")
        self.git("add", "docs/a.md")
        self.assertEqual(check.check(self.root, FIXTURE_DIGESTS, ("gone.md",)), [])

    def test_a_tracked_symlink_is_not_followed(self):
        outside = os.path.join(self.tmp.name, "outside.txt")
        with open(outside, "wb") as handle:
            handle.write(b"zqxfixture7\n")
        self.write("docs/a.md", b"clean\n")
        os.symlink(outside, os.path.join(self.root, "link.txt"))
        self.git("add", "docs/a.md", "link.txt")
        self.assertEqual(check.check(self.root, FIXTURE_DIGESTS, ()), [])

    def test_main_fails_closed_outside_a_work_tree(self):
        plain = os.path.join(self.tmp.name, "plain")
        os.mkdir(plain)
        with mock.patch.dict(os.environ, {"GIT_CEILING_DIRECTORIES": self.tmp.name}):
            self.assertEqual(check.main(["check-private-values.py", plain]), 2)


if __name__ == "__main__":
    unittest.main()
