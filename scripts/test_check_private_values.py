"""Proofs for check-private-values.py, with a made-up word in place of the listed ones."""

import contextlib
import errno
import hashlib
import importlib.util
import io
import os
import re
import shutil
import subprocess
import sys
import tempfile
import types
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


def folder_finding(rel):
    return (
        f"{rel}: a test word that this public repository removed is back in the "
        "folder's name; use a made-up value"
    )


def run_main(*args):
    """Run main() in-process with the test word listed; return its exit code and stderr."""
    stderr = io.StringIO()
    with mock.patch.object(check, "REMOVED_PRIVATE_WORDS", FIXTURE_DIGESTS):
        with contextlib.redirect_stderr(stderr):
            code = check.main(["check-private-values.py", *args])
    return code, stderr.getvalue()


def refusing(real, suffix):
    """Return real, refusing with EACCES each path that ends in suffix, named as the OS names it."""

    def call(path, *args, **kwargs):
        if os.fsdecode(path).endswith(suffix):
            raise PermissionError(errno.EACCES, "Permission denied", path)
        return real(path, *args, **kwargs)

    return call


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

    def git(self, *args, root=None):
        subprocess.run(["git", "-C", root or self.root, *args], check=True, env=self.env)

    def write(self, rel, data, root=None):
        path = os.path.join(root or self.root, rel)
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
        # The target is a real file holding the word too: following the link
        # would add a finding for its contents.
        outside = os.path.join(self.tmp.name, "zqxfixture7")
        os.mkdir(outside)
        with open(os.path.join(outside, "project"), "wb") as handle:
            handle.write(b"zqxfixture7\n")
        self.write("docs/a.md", b"clean\n")
        os.symlink(os.path.join(outside, "project"), os.path.join(self.root, "docs", "project"))
        self.git("add", "docs/a.md", "docs/project")
        opened = []
        real_open = os.open

        def spy(path, *args, **kwargs):
            opened.append(os.path.basename(os.fsdecode(path)))
            return real_open(path, *args, **kwargs)

        with mock.patch.object(check.os, "open", spy):
            got = check.check(self.root, FIXTURE_DIGESTS, ())

        self.assertEqual(got, [link_finding("docs/project")])
        self.assertNotIn("project", opened)
        self.assertIn("a.md", opened)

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

        with mock.patch.object(check.os, "open", refusing(os.open, ".txt")):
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

        with mock.patch.object(check.os, "open", refusing(os.open, ".txt")):
            code, stderr = run_main(self.root)

        self.assertEqual(code, 2)
        self.assertIn("cannot scan", stderr)
        self.assertNotIn("zqxfixture7", stderr.lower())

    def test_a_path_it_cannot_stat_never_prints_the_word_after_an_escaped_character(self):
        rel = "docs/\tzqxfixture7.md"
        self.write(rel, b"clean\n")
        self.git("add", rel)

        with mock.patch.object(check.os, "stat", refusing(os.stat, ".md")):
            code, stderr = run_main(self.root)

        self.assertEqual(code, 2)
        self.assertIn("cannot scan", stderr)
        self.assertNotIn("zqxfixture7", stderr.lower())

    def test_a_folder_it_cannot_open_never_prints_the_word_after_an_escaped_character(self):
        rel = "docs/\tzqxfixture7/f.txt"
        self.write(rel, b"clean\n")
        self.git("add", rel)

        with mock.patch.object(check.os, "open", refusing(os.open, "zqxfixture7")):
            code, stderr = run_main(self.root)

        self.assertEqual(code, 2)
        self.assertIn("cannot scan", stderr)
        self.assertNotIn("zqxfixture7", stderr.lower())

    def test_a_symlink_it_cannot_read_never_prints_the_word_after_a_non_ascii_byte(self):
        rel = "docs/\u00e9zqxfixture7.lnk"
        self.write("docs/a.md", b"clean\n")
        os.symlink("elsewhere", os.path.join(self.root, rel))
        self.git("add", "docs/a.md", rel)

        with mock.patch.object(check.os, "readlink", refusing(os.readlink, ".lnk")):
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

    def test_a_root_it_cannot_open_never_prints_the_word_after_an_escaped_character(self):
        # git prints the top level resolved, so the refused open is matched
        # by the top folder's own name, not by the path the test built.
        named = os.path.join(self.tmp.name, "r\tzqxfixture7")
        os.mkdir(named)
        self.git("init", "-q", root=named)
        self.write("a.md", b"clean\n", root=named)
        self.git("add", "a.md", root=named)

        with mock.patch.object(check.os, "open", refusing(os.open, "/r\tzqxfixture7")):
            code, stderr = run_main(named)

        self.assertEqual(code, 2)
        self.assertIn("cannot scan", stderr)
        self.assertIn("[redacted]", stderr)
        self.assertNotIn("zqxfixture7", stderr.lower())

    def test_a_root_swapped_for_a_symlink_after_the_listing_is_never_followed(self):
        self.write("a.md", b"clean\n")
        self.git("add", "a.md")
        other = os.path.join(self.tmp.name, "other")
        os.mkdir(other)
        with open(os.path.join(other, "a.md"), "wb") as handle:
            handle.write(b"zqxfixture7\n")
        real_listing = check.tracked_files
        swapped = []

        def listing_then_swap(top):
            files = real_listing(top)
            os.rename(top, top + ".moved")
            os.symlink(other, top)
            swapped.append(top)
            return files

        with mock.patch.object(check, "tracked_files", listing_then_swap):
            code, stderr = run_main(self.root)

        self.assertTrue(swapped)
        self.assertEqual(code, 2, stderr)
        self.assertIn("cannot scan", stderr)
        self.assertNotIn(word_finding("a.md", 1), stderr)

    def test_a_checkout_reached_through_a_symlinked_parent_still_scans(self):
        # git names the top level resolved, so only its last name is opened
        # without following a symlink.
        self.write("a.md", b"zqxfixture7\n")
        self.git("add", "a.md")
        alias = os.path.join(self.tmp.name, "alias")
        os.symlink(self.tmp.name, alias)
        through = os.path.join(alias, "repo")

        got = check.check(through, FIXTURE_DIGESTS, ())
        code, stderr = run_main(through)

        self.assertEqual(got, [word_finding("a.md", 1)])
        self.assertEqual(code, 1)
        self.assertIn(word_finding("a.md", 1), stderr)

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

    def test_a_root_whose_name_ends_in_a_newline_scans_that_tree_not_its_sibling(self):
        # git ends its answer with one newline; the one before it is the name's own.
        self.write("a.md", b"clean\n")
        self.git("add", "a.md")
        named = self.root + "\n"
        os.mkdir(named)
        self.git("init", "-q", root=named)
        self.write("a.md", b"zqxfixture7\n", root=named)
        self.git("add", "a.md", root=named)

        got = check.check(named, FIXTURE_DIGESTS, ())
        code, stderr = run_main(named)

        self.assertEqual(got, [word_finding("a.md", 1)])
        self.assertEqual(code, 1)
        self.assertIn(word_finding("a.md", 1), stderr)

    def test_main_given_a_missing_path_object_fails_closed(self):
        code, stderr = run_main(Path(self.tmp.name, "gone"))

        self.assertEqual(code, 2)
        self.assertIn("cannot scan", stderr)
        self.assertIn("gone", stderr)

    def test_a_folder_swapped_for_a_symlink_is_never_followed(self):
        # git sees no docs/a.md behind a docs that is now a symlink.
        self.write("docs/a.md", b"clean\n")
        self.git("add", "docs/a.md")
        outside = os.path.join(self.tmp.name, "outside")
        os.mkdir(outside)
        with open(os.path.join(outside, "a.md"), "wb") as handle:
            handle.write(b"zqxfixture7\n")
        shutil.rmtree(os.path.join(self.root, "docs"))
        os.symlink(outside, os.path.join(self.root, "docs"))

        self.assertEqual(check.check(self.root, FIXTURE_DIGESTS, ()), [])

    def test_a_file_swapped_for_a_symlink_after_its_stat_is_never_followed(self):
        self.write("docs/a.md", b"clean\n")
        self.git("add", "docs/a.md")
        outside = os.path.join(self.tmp.name, "outside.txt")
        with open(outside, "wb") as handle:
            handle.write(b"zqxfixture7\n")
        tracked = os.path.join(self.root, "docs", "a.md")
        swapped = []

        def swap_after(real):
            def call(path, *args, **kwargs):
                seen = real(path, *args, **kwargs)
                if not swapped and os.fsdecode(path).endswith("a.md"):
                    swapped.append(path)
                    os.remove(tracked)
                    os.symlink(outside, tracked)
                return seen

            return call

        with mock.patch.object(check.os, "stat", swap_after(os.stat)):
            with mock.patch.object(check.os, "lstat", swap_after(os.lstat)):
                code, stderr = run_main(self.root)

        self.assertTrue(swapped)
        self.assertEqual(code, 2, stderr)
        self.assertIn("cannot scan", stderr)
        self.assertNotIn(word_finding("docs/a.md", 1), stderr)

    @unittest.skipUnless(hasattr(os, "mkfifo"), "this platform has no mkfifo")
    def test_a_file_swapped_for_a_fifo_after_its_stat_fails_closed(self):
        # A FIFO whose writer is connected but idle: a nonblocking read of it
        # has nothing to return.
        self.write("docs/a.md", b"clean\n")
        self.git("add", "docs/a.md")
        tracked = os.path.join(self.root, "docs", "a.md")
        writers = []

        def swap_after(real):
            def call(path, *args, **kwargs):
                seen = real(path, *args, **kwargs)
                if not writers and os.fsdecode(path).endswith("a.md"):
                    os.remove(tracked)
                    os.mkfifo(tracked)
                    # A writer connects only while a reader is open; it stays.
                    reader = os.open(tracked, os.O_RDONLY | os.O_NONBLOCK)
                    try:
                        writers.append(os.open(tracked, os.O_WRONLY | os.O_NONBLOCK))
                    finally:
                        os.close(reader)
                return seen

            return call

        try:
            with mock.patch.object(check.os, "stat", swap_after(os.stat)):
                code, stderr = run_main(self.root)
        finally:
            for fd in writers:
                os.close(fd)

        self.assertTrue(writers)
        self.assertEqual(code, 2, stderr)
        self.assertIn("cannot scan", stderr)
        self.assertIn("docs/a.md", stderr)

    def test_a_path_under_a_folder_now_a_regular_file_is_checked_by_its_name_only(self):
        self.write("docs/zqxfixture7.md", b"clean\n")
        self.git("add", "docs/zqxfixture7.md")
        shutil.rmtree(os.path.join(self.root, "docs"))
        self.write("docs", b"a file now\n")

        got = check.check(self.root, FIXTURE_DIGESTS, ())

        self.assertEqual(got, [name_finding("docs/[redacted].md")])

    def test_a_word_in_a_folder_name_is_one_finding_for_the_folder(self):
        self.write("docs/zqxfixture7/a.md", b"clean\n")
        self.write("docs/zqxfixture7/sub/b.md", b"clean\n")
        self.write("docs/zqxfixture7.md", b"clean\n")
        self.git("add", "docs")

        got = check.check(self.root, FIXTURE_DIGESTS, ())

        self.assertEqual(
            got,
            [name_finding("docs/[redacted].md"), folder_finding("docs/[redacted]")],
        )

    @unittest.skipIf(os.geteuid() == 0, "root opens a folder whatever its mode bits")
    @unittest.skipUnless(
        hasattr(os, "O_PATH") or hasattr(os, "O_SEARCH"), "this platform has no search-only open"
    )
    def test_folders_it_may_search_but_not_read_are_scanned(self):
        # Mode 0o100, as git needs: search, no read.
        self.write("a.md", b"clean\n")
        self.write("docs/b.md", b"zqxfixture7\n")
        self.git("add", "a.md", "docs/b.md")
        for folder in (os.path.join(self.root, "docs"), self.root):
            self.addCleanup(os.chmod, folder, os.stat(folder).st_mode & 0o7777)
            os.chmod(folder, 0o100)

        got = check.check(self.root, FIXTURE_DIGESTS, ())
        code, stderr = run_main(self.root)

        self.assertEqual(got, [word_finding("docs/b.md", 1)])
        self.assertEqual(code, 1, stderr)


class SearchOnlyFlagTests(unittest.TestCase):
    def test_takes_o_path_then_o_search_then_a_plain_read(self):
        both = types.SimpleNamespace(O_PATH=0o10000000, O_SEARCH=0o4, O_RDONLY=0)
        search = types.SimpleNamespace(O_SEARCH=0o4, O_RDONLY=0)
        neither = types.SimpleNamespace(O_RDONLY=0)

        self.assertEqual(check._search_only(both), 0o10000000)
        self.assertEqual(check._search_only(search), 0o4)
        self.assertEqual(check._search_only(neither), 0)


if __name__ == "__main__":
    unittest.main()
