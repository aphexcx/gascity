"""Proofs for check-private-values.py, with a made-up word in place of the listed ones."""

import contextlib
import errno
import hashlib
import importlib.util
import io
import os
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock


SCRIPT = Path(__file__).with_name("check-private-values.py")
spec = importlib.util.spec_from_file_location("check_private_values", SCRIPT)
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)

FIXTURE_WORD = b"zqxfixture7"
FIXTURE_DIGESTS = {hashlib.sha256(FIXTURE_WORD).hexdigest(): "a test word"}


def word_finding(rel, line):
    return (
        f"{rel}:{line}: a test word that this public repository removed is back; "
        "use a made-up value"
    )


def name_finding(rel):
    return (
        f"{rel}: a test word that this public repository removed is back in the "
        "path's name; use a made-up value"
    )


def link_finding(rel):
    return (
        f"{rel}: a test word that this public repository removed is back in the "
        "symlink's target; use a made-up value"
    )


def run_main(*args):
    """Run main() in-process with the test word listed; return its exit code and stderr."""
    stderr = io.StringIO()
    with mock.patch.object(check, "REMOVED_PRIVATE_WORDS", FIXTURE_DIGESTS):
        with contextlib.redirect_stderr(stderr):
            code = check.main(["check-private-values.py", *args])
    return code, stderr.getvalue()


# A child Python that lists only the test word, so a test reads everything the
# process writes to stderr, git's own messages included.
_CHILD = (
    "import importlib.util, sys\n"
    "spec = importlib.util.spec_from_file_location('c', sys.argv[1])\n"
    "c = importlib.util.module_from_spec(spec)\n"
    "spec.loader.exec_module(c)\n"
    "c.REMOVED_PRIVATE_WORDS = {sys.argv[2]: 'a test word'}\n"
    "sys.exit(c.main(['check-private-values.py', *sys.argv[3:]]))\n"
)


def run_child(env, *args):
    (digest,) = FIXTURE_DIGESTS
    return subprocess.run(
        [sys.executable, "-S", "-c", _CHILD, str(SCRIPT), digest, *args],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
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
            code, stderr = run_main(plain)
        self.assertEqual(code, 2)
        self.assertIn("cannot scan", stderr)

    def test_flags_a_word_in_a_tracked_path_name(self):
        self.write("docs/zqxfixture7-notes.txt", b"clean\n")
        self.git("add", "docs/zqxfixture7-notes.txt")

        got = check.check(self.root, FIXTURE_DIGESTS, ())

        self.assertEqual(got, [name_finding("docs/[redacted]-notes.txt")])

    def test_flags_a_word_in_a_tracked_symlink_target_and_never_opens_the_link(self):
        self.write("docs/a.md", b"clean\n")
        os.symlink("/Users/zqxfixture7/project", os.path.join(self.root, "docs", "project"))
        self.git("add", "docs/a.md", "docs/project")
        opened = []

        def spy(path, *args, **kwargs):
            opened.append(os.fspath(path))
            return open(path, *args, **kwargs)

        with mock.patch.object(check, "open", spy, create=True):
            got = check.check(self.root, FIXTURE_DIGESTS, ())

        self.assertEqual(got, [link_finding("docs/project")])
        self.assertEqual([p for p in opened if p.endswith(os.sep + "project")], [])
        self.assertTrue([p for p in opened if p.endswith(os.sep + "a.md")])

    def test_never_prints_a_listed_word_inside_a_path(self):
        self.write("docs/zqxfixture7.txt", b"intro\nzqxfixture7 again\n")
        self.git("add", "docs/zqxfixture7.txt")

        got = check.check(self.root, FIXTURE_DIGESTS, ())
        code, stderr = run_main(self.root)

        self.assertEqual(
            got,
            [name_finding("docs/[redacted].txt"), word_finding("docs/[redacted].txt", 2)],
        )
        self.assertEqual(code, 1)
        self.assertIn("docs/[redacted].txt:2: a test word", stderr)
        for message in got + [stderr]:
            self.assertNotIn("zqxfixture7", message.lower())

    def test_a_file_it_cannot_read_fails_closed_without_printing_the_word(self):
        self.write("docs/zqxfixture7.txt", b"clean\n")
        self.git("add", "docs/zqxfixture7.txt")

        def refuse(path, *args, **kwargs):
            raise PermissionError(errno.EACCES, "Permission denied", os.fspath(path))

        with mock.patch.object(check, "open", refuse, create=True):
            code, stderr = run_main(self.root)

        self.assertEqual(code, 2)
        self.assertIn("cannot scan", stderr)
        self.assertIn("[redacted]", stderr)
        self.assertNotIn("zqxfixture7", stderr.lower())

    def test_a_file_it_cannot_read_never_prints_the_word_after_an_escaped_character(self):
        # An OSError's text quotes the path with repr(): "\t" there becomes
        # a backslash and a letter that would join the word.
        rel = "docs/\tzqxfixture7.txt"
        self.write(rel, b"clean\n")
        self.git("add", rel)

        def refuse(path, *args, **kwargs):
            raise PermissionError(errno.EACCES, "Permission denied", os.fspath(path))

        with mock.patch.object(check, "open", refuse, create=True):
            code, stderr = run_main(self.root)

        self.assertEqual(code, 2)
        self.assertIn("cannot scan", stderr)
        self.assertNotIn("zqxfixture7", stderr.lower())

    def test_a_path_it_cannot_stat_never_prints_the_word_after_an_escaped_character(self):
        rel = "docs/\tzqxfixture7/f.txt"
        self.write(rel, b"clean\n")
        self.git("add", rel)
        real_lstat = os.lstat

        def refuse(path, *args, **kwargs):
            if os.fsdecode(path).endswith(os.sep + "f.txt"):
                raise PermissionError(errno.EACCES, "Permission denied", path)
            return real_lstat(path, *args, **kwargs)

        with mock.patch.object(check.os, "lstat", refuse):
            code, stderr = run_main(self.root)

        self.assertEqual(code, 2)
        self.assertIn("cannot scan", stderr)
        self.assertNotIn("zqxfixture7", stderr.lower())

    def test_a_symlink_it_cannot_read_never_prints_the_word_after_a_non_ascii_byte(self):
        rel = "docs/\u00e9zqxfixture7.lnk"
        self.write("docs/a.md", b"clean\n")
        os.symlink("elsewhere", os.path.join(self.root, rel))
        self.git("add", "docs/a.md", rel)

        def refuse(path):
            raise PermissionError(errno.EACCES, "Permission denied", path)

        with mock.patch.object(check.os, "readlink", refuse):
            code, stderr = run_main(self.root)

        self.assertEqual(code, 2)
        self.assertIn("cannot scan", stderr)
        self.assertNotIn("zqxfixture7", stderr.lower())

    def test_a_root_it_cannot_scan_is_never_printed_with_the_word(self):
        gone = os.path.join(self.tmp.name, "zqxfixture7", "gone")

        done = run_child(self.env, gone)

        self.assertEqual(done.returncode, 2, done.stderr)
        self.assertIn(b"cannot scan", done.stderr)
        self.assertNotIn(FIXTURE_WORD, done.stderr.lower())

    def test_a_subdirectory_root_scans_the_whole_work_tree(self):
        self.write("docs/a.md", b"clean\n")
        self.write("src/b.txt", b"zqxfixture7\n")
        self.git("add", "docs/a.md", "src/b.txt")
        sub = os.path.join(self.root, "docs")

        got = check.check(sub, FIXTURE_DIGESTS, ())
        code, stderr = run_main(sub)

        self.assertEqual(got, [word_finding("src/b.txt", 1)])
        self.assertEqual(code, 1)
        self.assertIn(word_finding("src/b.txt", 1), stderr)


if __name__ == "__main__":
    unittest.main()
