"""Stand-in archives only. No pruning command runs in this suite."""
import os
from pathlib import Path
import runpy
import subprocess
import tempfile
import unittest
from contextlib import chdir
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
JSONL = ROOT / "internal/bootstrap/packs/core/assets/scripts/jsonl-retention.py"


class WriterRetention(unittest.TestCase):
    def setUp(self):
        self.base = Path(tempfile.mkdtemp()).resolve()
        self.env = dict(PATH=os.environ["PATH"], HOME=str(self.base),
                        GIT_CONFIG_NOSYSTEM="1", GIT_AUTHOR_NAME="test",
                        GIT_COMMITTER_NAME="test", GIT_AUTHOR_EMAIL="test@example.invalid",
                        GIT_COMMITTER_EMAIL="test@example.invalid")

    def git(self, *args):
        return subprocess.check_output(["git", *args], env=self.env, cwd=self.base, text=True).strip()

    def snapshots(self, prefix=""):
        self.git("init", "-q", "-b", "main")
        folder = self.base / "private-scope"
        folder.mkdir()
        for i in range(4):
            for file in (folder / "issues.jsonl", self.base / "private-scope.jsonl"):
                file.write_text('{"id":%d}\n' % i)
            self.git("add", ".")
            self.git("commit", "-q", "-m", (prefix if i == 0 else "") +
                     f"backup 2026-12-1{i}T00:00:00Z: exported=1/1 records=1")

    def test_local_history_keeps_two_complete_snapshots(self):
        self.snapshots()
        before = self.git("rev-parse", "HEAD")
        output = subprocess.check_output(["python3", "-I", str(JSONL)], cwd=self.base,
                                         env=self.env, text=True, stderr=subprocess.STDOUT)
        self.assertRegex(output, r"would-remove jsonl .*bytes=[1-9][0-9]*")
        self.assertNotIn("private-scope", output)
        self.assertEqual(self.git("rev-parse", "HEAD"), before)
        self.assertEqual(self.git("rev-list", "--count", "HEAD"), "4")
        self.git("remote", "add", "origin", str(self.base.parent / "unsent"))
        self.assertEqual(subprocess.check_output(["python3", "-I", str(JSONL)],
                                                 cwd=self.base, env=self.env), b"")

    def test_receipt_refusal_precedes_archive_mutation(self):
        root = self.base
        self.base = root / "jsonl-archive"
        self.base.mkdir()
        self.snapshots()
        before = self.git("rev-parse", "HEAD")
        file, link, readonly = root / "file", root / "link", root / "readonly"
        file.touch()
        link.symlink_to(root)
        readonly.mkdir(mode=0o555)
        helper = runpy.run_path(str(JSONL))
        retain = helper["retain"]

        def guarded_git(*args, **kwargs):
            self.assertNotIn(args[0], ("update-ref", "reflog", "gc"), "mutation attempted")
            return helper["git"](*args, **kwargs)

        with chdir(self.base), patch.dict(retain.__globals__, git=guarded_git):
            for folder in (None, "", ".", root / "missing", file, link, readonly):
                with self.subTest(folder=folder), patch.dict(os.environ, self.env, clear=True):
                    os.environ["GC_RETENTION_APPLY"] = "1"
                    if folder is not None:
                        os.environ["GC_RETENTION_RECEIPTS"] = str(folder)
                    with self.assertRaisesRegex(ValueError, "receipt"):
                        retain(True)
                    self.assertEqual(self.git("rev-parse", "HEAD"), before)

    def test_archive_receipt_published_only_after_ref_change(self):
        root = self.base
        self.base = root / "jsonl-archive"
        self.base.mkdir()
        self.snapshots()
        helper = runpy.run_path(str(JSONL))
        retain = helper["retain"]
        refs = []

        def simulate(*args, **kwargs):
            if args[0] == "update-ref":
                self.assertEqual(list(root.glob("receipt-*")), [])
                self.assertEqual(len(list(root.glob(".receipt-*"))), 1)
                refs.append(args)
                return ""
            if args[0] in ("reflog", "gc"):
                return ""
            return helper["git"](*args, **kwargs)

        with chdir(self.base), patch.dict(retain.__globals__, git=simulate), \
                patch.dict(os.environ, self.env, clear=True):
            os.environ["GC_RETENTION_RECEIPTS"] = str(root)
            os.environ["GC_RETENTION_APPLY"] = "1"
            retain(True)
        self.assertEqual(len(refs), 1)
        receipt, = root.glob("receipt-*")
        self.assertRegex(receipt.read_text(), r"^removed jsonl .* bytes=[1-9][0-9]*\n$")
        self.assertEqual(self.git("rev-list", "--count", "HEAD"), "4")

    def test_no_history_cut_across_a_spike(self):
        self.snapshots("[HALT] ")
        self.assertEqual(subprocess.check_output(["python3", "-I", str(JSONL)],
                                                 cwd=self.base, env=self.env), b"")
