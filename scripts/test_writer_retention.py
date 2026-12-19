"""Stand-in archives only. No pruning command runs in this suite."""
import hashlib
import os
from pathlib import Path
import runpy
import shutil
import subprocess
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parents[1]
DOLT = ROOT / "examples/bd/dolt/assets/scripts/backup-retention.py"
JSONL = ROOT / "internal/bootstrap/packs/core/assets/scripts/jsonl-retention.py"


class WriterRetention(unittest.TestCase):
    def setUp(self):
        self.base = Path(tempfile.mkdtemp()).resolve()
        self.env = dict(PATH=os.environ["PATH"], HOME=str(self.base),
                        GIT_CONFIG_NOSYSTEM="1", GIT_AUTHOR_NAME="test",
                        GIT_COMMITTER_NAME="test", GIT_AUTHOR_EMAIL="test@example.invalid",
                        GIT_COMMITTER_EMAIL="test@example.invalid", DOLT_ROOT_PATH=str(self.base),
                        DOLT_CLI_NO_UPDATE_CHECK="1", DOLT_DISABLE_EVENT_FLUSH="1")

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

    def test_no_history_cut_across_a_spike(self):
        self.snapshots("[HALT] ")
        self.assertEqual(subprocess.check_output(["python3", "-I", str(JSONL)],
                                                 cwd=self.base, env=self.env), b"")

    def test_unknown_or_chained_backups_are_ineligible(self):
        (self.base / "manifest").write_text("chained")
        (self.base / ("v" * 32)).write_bytes(b"unknown")
        self.assertIsNone(runpy.run_path(str(DOLT))["plan"](self.base))

    @unittest.skipUnless(shutil.which("dolt"), "requires Dolt")
    def test_restore_from_dolt_keep_set(self):
        plan = runpy.run_path(str(DOLT))["plan"]
        backup = self.base / "backup"
        source = self.base / "source"
        kept = self.base / "kept"
        for folder in (source, backup, kept):
            folder.mkdir()

        def dolt(cwd, *args):
            return subprocess.check_output(["dolt", *args], cwd=cwd, env=self.env,
                                           text=True, timeout=45).strip()

        dolt(source, "config", "--global", "--add", "user.name", "fixture")
        dolt(source, "config", "--global", "--add", "user.email", "test@example.invalid")
        dolt(source, "init", "-b", "main")
        dolt(source, "sql", "-q", "create table saved (id int primary key); insert into saved values (1),(2)")
        dolt(source, "commit", "-Am", "baseline")
        dolt(source, "backup", "sync-url", backup.as_uri())
        dolt(source, "sql", "-q", "insert into saved values (3)")
        dolt(source, "commit", "-am", "update")
        dolt(source, "backup", "sync-url", backup.as_uri())
        orphan = backup / ("b" * 32)
        orphan.write_bytes(b"x" * 4096)
        self.assertIsNone(plan(backup), "recent files veto pruning")
        then = time.time() - 7200
        for path in backup.rglob("*"):
            os.utime(path, (then, then))
        candidates = plan(backup)
        self.assertEqual(candidates, {orphan: 4096})
        for path in backup.rglob("*"):
            if path.is_file() and path not in candidates:
                target = kept / path.relative_to(backup)
                target.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(path, target)
                self.assertEqual(hashlib.sha256(path.read_bytes()).digest(),
                                 hashlib.sha256(target.read_bytes()).digest())
        dolt(self.base, "backup", "restore", kept.as_uri(), "restored")
        restored = self.base / "restored"
        self.assertEqual(dolt(restored, "log", "-n", "1", "--oneline"),
                         dolt(source, "log", "-n", "1", "--oneline"))
        self.assertEqual(dolt(restored, "sql", "-r", "csv", "-q", "select id from saved order by id"),
                         "id\n1\n2\n3")
        self.assertTrue(orphan.exists())
