"""Proofs for push-past-hook.py. Every push here goes to a bare repository in a temporary folder."""

import importlib.util
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).with_name("push-past-hook.py")
FIXTURES = Path(__file__).parent / "testdata" / "push-past-hook"
spec = importlib.util.spec_from_file_location("push_past_hook", SCRIPT)
gate = importlib.util.module_from_spec(spec)
spec.loader.exec_module(gate)

ENV = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")} | {
    "GIT_CONFIG_GLOBAL": os.devnull,
    "GIT_CONFIG_NOSYSTEM": "1",
    "GIT_TEMPLATE_DIR": "",
    "GIT_AUTHOR_NAME": "t",
    "GIT_AUTHOR_EMAIL": "t@example.com",
    "GIT_COMMITTER_NAME": "t",
    "GIT_COMMITTER_EMAIL": "t@example.com",
}


def git(repo, *args):
    done = subprocess.run(["git", "-C", str(repo), *args], env=ENV, capture_output=True, text=True, check=True)
    return done.stdout.strip()


def hits_in(name):
    """Judge a kept diff file by file, as the command judges a branch."""
    hits = []
    for part in ("\n" + (FIXTURES / name).read_text()).split("\ndiff --git ")[1:]:
        path = part.split("\n", 1)[0].split(" b/", 1)[1]
        hits += gate.path_hits(path) + gate.content_hits(path, part)
    return hits


def added(path, *lines):
    return gate.content_hits(path, "@@ -0,0 +1,%d @@\n" % len(lines) + "\n".join("+" + line for line in lines))


class RealChanges(unittest.TestCase):
    """The kept diffs are `git diff-tree -p` of real pull requests of this repository."""

    def test_the_two_that_went_past_the_hook_are_refused(self):
        # 333's heads 977eee0078 and b976918cb1 hold the same script; 317's two heads differ.
        for name, line in {
            "333-backup-renewal.diff": 'rm -f -- "$1/manifest" && rm -rf -- "$1"',
            "317-reassign-5ecaf1ca0b.diff": 'update.Metadata[key] = ""',
            "317-reassign-bdad1e7088.diff": 'update.Metadata[key] = ""',
        }.items():
            with self.subTest(name):
                self.assertIn(line, [hit.text for hit in hits_in(name)])

    def test_ordinary_changes_pass(self):
        kept = sorted(FIXTURES.glob("ordinary-*.diff"))
        self.assertEqual(len(kept), 3)
        for diff in kept:
            with self.subTest(diff.name):
                self.assertEqual(hits_in(diff.name), [])


class Rules(unittest.TestCase):
    def test_lines_that_delete(self):
        for path, line, rule in (
            ("a.go", "if err := os.RemoveAll(dir); err != nil {", gate.REMOVES),
            ("a.go", "ops.remove = os.Remove", gate.REMOVES),
            ("a.go", "return store.Delete(id)", gate.REMOVES),
            ("a.go", "n, err := cmdWispPurge(ctx, store)", gate.REMOVES),
            ("a.go", 'runGit(dir, "worktree", "remove", path)', gate.REMOVES),
            ("a.go", 'tx.Exec("DELETE FROM receipt WHERE expires < ?", now)', gate.REMOVES),
            ("a.go", "f, err := os.OpenFile(p, os.O_WRONLY|os.O_TRUNC, 0o600)", gate.CLEARS),
            ("a.go", 'runGit(dir, "reset", "--hard", "--quiet", commit)', gate.REMOVES),
            ("a.go", 'runGit(dir, "checkout", "--force", ".")', gate.REMOVES),
            ("a.go", 'runGit(dir, "checkout", ref, "--", path)', gate.REMOVES),
            ("a.sh", "git checkout -q .", gate.REMOVES),
            ("a.go", 'g.run("push", remote, "-f", ref)', gate.REMOVES),
            ("a.go", 'runGit(dir, "clean", "-fd")', gate.REMOVES),
            ("a.go", 'runGit(dir, "clean", "--force", "-d")', gate.REMOVES),
            ("a.sh", 'git -C "$repo" clean -q -fd -- "$db"', gate.REMOVES),
            ("a.sh", 'git -C "$repo" checkout -q HEAD -- "$db"', gate.REMOVES),
            ("a.sh", 'git restore --staged --worktree "$db"', gate.REMOVES),
            ("a.sh", '"$GIT" restore --worktree "$db"', gate.REMOVES),
            ("a.sh", 'git worktree prune', gate.REMOVES),
            ("a.sh", "git stash clear", gate.REMOVES),
            ("a.go", 'g.run("branch", "-d", branch)', gate.REMOVES),
            ("a.go", 'g.run("push", "origin", "--force", ref)', gate.REMOVES),
            ("a.go", 'g.run("update-ref", "-d", ref)', gate.REMOVES),
            ("a.go", 'args := []string{"delete", id}', gate.REMOVES),
            ("a.sh", 'git -C "$repo" reflog expire --all', gate.REMOVES),
            ("a.go", "err := h.burnSpeculativeWisp(ctx, id)", gate.REMOVES),
            ("a.go", "err := registry.Unregister(ctx, city)", gate.REMOVES),
            ("a.go", "store.Update(id, beads.UpdateOpts{RemoveLabels: labels})", gate.REMOVES),
            ("a.sh", 'rm -rf -- "$old"', gate.REMOVES),
            ("a.sh", "rm -f *.jsonl", gate.REMOVES),
            ("a.sh", 'find "$dir" -mtime +7 -delete', gate.REMOVES),
            ("a.sh", 'rsync -a --delete "$a/" "$b/"', gate.REMOVES),
            ("a.toml", 'command = "bd purge --force"', gate.REMOVES),
            ("a.sh", 'git -C "$repo" branch -D "$name"', gate.REMOVES),
            ("a.sh", "CALL DOLT_GC('--full')", gate.REMOVES),
            ("a.py", "shutil.rmtree(old)", gate.REMOVES),
            ("a.py", "path.unlink()", gate.REMOVES),
            ("a.py", "removers = [os.unlink]", gate.REMOVES),
            ("a.go", "db.Exec(`TRUNCATE receipts`)", gate.REMOVES),
            ("a.ts", "localStorage.removeItem(key)", gate.REMOVES),
            ("a.go", 'update.Metadata[key] = ""', gate.CLEARS),
            ("a.go", 'store.SetMetadataBatch(id, map[string]string{holdKey: ""})', gate.CLEARS),
            ("a.go", 'store.SetLocalString(id, key, "")', gate.CLEARS),
            ("a.go", 'ok, err := writer.CompareAndSetMetadataKey(id, key, earlier, "")', gate.CLEARS),
            ("a.go", 'setMarker(escalatedKey, "")', gate.CLEARS),
            ("a.go", 'setMeta(front, handle, "last_woke_at", "", stderr)', gate.CLEARS),
            ("a.go", "update.Assignee = &empty", gate.CLEARS),
            ("a.go", "\t\t\tAssignee: &unassigned,", gate.CLEARS),
            ("a.go", "store.Update(id, beads.UpdateOpts{ParentID: &empty})", gate.CLEARS),
            ("a.go", 'args = append(args, "--assignee", unassigned)', gate.CLEARS),
            ("a.go", 'b.Assignee = ""', gate.CLEARS),
            ("a.go", '\t\t"--assignee", "",', gate.CLEARS),
            ("a.go", 'exec.Command("bd", "update", id, "--assignee", "")', gate.CLEARS),
            ("a.go", 'beadmeta.ParkReasonMetadataKey: "",', gate.CLEARS),
            ("a.go", 'Assignee: stringPtr(""),', gate.CLEARS),
            ("a.go", "info = clearLastWokeAt(info, front)", gate.CLEARS),
            ("a.go", "err := fence.clear(store)", gate.CLEARS),
            ("a.sh", 'bd update "$id" --unset-metadata owner', gate.CLEARS),
            ("a.sql", "UPDATE beads SET title = ''", gate.CLEARS),
            ("a.sql", "ON CONFLICT(id) DO UPDATE SET title = excluded.title", gate.CLEARS),
            ("a.sql", "INSERT INTO beads VALUES (1) ON DUPLICATE KEY UPDATE title = 'x'", gate.CLEARS),
            ("a.sql", "REPLACE INTO beads VALUES (1)", gate.CLEARS),
            ("a.py", 'state.write_text("{}")', gate.CLEARS),
            ("a.sh", 'mv -f -- "$new" "$current"', gate.CLEARS),
            ("a.sh", 'printf "%s" "$row" > "$state"', gate.CLEARS),
            ("a.sh", 'printf "%s" "$row" | tee "$state"', gate.CLEARS),
            ("a.sh", 'bd update "$id" --assignee ""', gate.CLEARS),
            ("a.go", "return fsys.WriteFileAtomic(fs, path, data, 0o600)", gate.CLEARS),
            ("a.go", "err := fsys.WriteFileIfContentOrModeChangedAtomic(fs, path, data, 0o600)", gate.CLEARS),
            ("a.go", "return atomicWriteFile(path, data)", gate.CLEARS),
            ("a.go", "err := fs.Rename(tmp, path)", gate.CLEARS),
            ("a.go", "f, err := os.Create(path)", gate.CLEARS),
            ("a.py", 'with open(path, "w") as out:', gate.CLEARS),
            ("a.py", "os.replace(new, path)", gate.CLEARS),
            ("a.py", "shutil.move(new, path)", gate.CLEARS),
            ("a.sh", "sed -i.bak 's/a/b/' \"$state\"", gate.CLEARS),
            ("a.sh", "date > /var/lib/state", gate.CLEARS),
            ("a.go", "err := f.Truncate(truncateAt)", gate.CLEARS),
            ("a.go", 'huma.Register(api, op(http.MethodDelete, "/v0/bead/{id}"), h)', gate.WIDENS),
            ("a.ts", "await fetch(url, { method: 'DELETE' })", gate.WIDENS),
            ("a.go", 'mux.HandleFunc("DELETE /v0/beads/{id}", h)', gate.WIDENS),
            ("a.toml", 'retention = "24h"', gate.WIDENS),
            ("a.go", "cutoff := now.Add(-window)", gate.WIDENS),
            ("a.go", "return closeChildren(ctx, cascade)", gate.WIDENS),
            ("a.sh", "gc trace --older-than 1h", gate.WIDENS),
            ("a.go", "Every: sweepEvery,", gate.WIDENS),
            ("a.go", "case pruneAll:", gate.WIDENS),
            ("a.go", "case purgeAll:", gate.WIDENS),
            ("a.go", "go reaper.run(ctx)", gate.WIDENS),
            ("a.go", "ttl := time.Hour", gate.WIDENS),
            ("a.go", "cfg.WispTTL = time.Hour", gate.WIDENS),
            ("a.go", "const recordMaxAge = time.Hour", gate.WIDENS),
            ("a.go", 'const DefaultOrderTrackingDeleteAfterClose = "1h"', gate.WIDENS),
            ("a.go", "DefaultAutoReapClosedBeadWorktreesMinAgeMinutes = 0", gate.WIDENS),
            ("a.toml", "auto_reap_closed_bead_worktrees = true", gate.WIDENS),
            ("a.toml", 'wisp_ttl = "1h"', gate.WIDENS),
            ("a.toml", 'wisp_gc_interval = "1m"', gate.WIDENS),
            ("a.toml", 'max_session_age = "1h"', gate.WIDENS),
            ("a.toml", 'archive_retain_age = "1h"', gate.WIDENS),
            ("a.sql", "DROP TABLE beads;", gate.MIGRATES),
            ("a.sql", "ALTER TABLE beads DROP COLUMN notes;", gate.MIGRATES),
            ("a.sql", "alter table beads modify title varchar(10);", gate.MIGRATES),
            ("a.sql", "FOREIGN KEY (bead) REFERENCES beads(id) ON DELETE CASCADE", gate.LATER),
            ("a.sql", "CREATE TRIGGER t AFTER INSERT ON beads", gate.LATER),
        ):
            with self.subTest(line):
                self.assertIn(rule, [hit.rule for hit in added(path, line)])

    def test_every_word_for_deleting(self):
        verbs = "Delete Remove Purge Prune Wipe Drop Erase Destroy Reap Sweep Unlink Burn Discard Unregister"
        for line in (
            *(f"store.{verb}Rows(ctx)" for verb in verbs.split()),
            *(f"err := {verb.lower()}Rows(ctx)" for verb in verbs.split()),
            *(f'run("{verb}", id)' for verb in "delete remove rm prune purge wipe drop".split()),
            *(f"{tool} volume rm x" for tool in "kubectl docker helm bd gc".split()),
            *(f"bd {verb} x" for verb in "delete purge prune rm uninstall".split()),
            *(f"dolt {verb}" for verb in "gc reset clean".split()),
            *(f"CALL DOLT_{verb}()" for verb in "GC RESET CLEAN PURGE_DROPPED_DATABASES".split()),
            *(f"{verb} x" for verb in "rm rmdir unlink shred".split()),
            *(f"{verb}(path)" for verb in "rmtree rmdir rmSync os.remove os.unlink os.rmdir".split()),
            "git tag -d v1", "git branch -d x", "git worktree remove x", "git stash drop", "git push --force origin x",
            "git checkout -f", "git checkout --force x",
        ):
            with self.subTest(line):
                self.assertIn(gate.REMOVES, [hit.rule for hit in added("a.sh", line)])
        for line in (
            *(f"DROP {what} x" for what in "TABLE COLUMN DATABASE SCHEMA VIEW".split()),
            *(f"ALTER TABLE x {verb} y" for verb in "DROP MODIFY CHANGE ALTER".split()),
        ):
            with self.subTest(line):
                self.assertIn(gate.MIGRATES, [hit.rule for hit in added("a.sql", line)])
        for line in ("ON DELETE SET NULL", "ON DELETE SET DEFAULT", "CREATE RULE r AS", "CREATE OR REPLACE TRIGGER t"):
            with self.subTest(line):
                self.assertIn(gate.LATER, [hit.rule for hit in added("a.sql", line)])
        for line in ("minAge := day", "RetainAge: day,", "min_age = 1", "gc_enabled = true", "defaultTtl = 1"):
            with self.subTest(line):
                self.assertIn(gate.WIDENS, [hit.rule for hit in added("a.go", line)])

    def assert_lines(self, rule, *cases):
        for path, line in cases:
            with self.subTest(line):
                self.assertIn(rule, [hit.rule for hit in added(path, line)])

    def test_a_command_named_by_its_path(self):
        self.assert_lines(
            gate.REMOVES,
            ("a.sh", '/bin/rm -rf -- "$old"'),
            ("a.go", 'exec.Command("/bin/rm", "-rf", dir)'),
        )
        self.assert_lines(
            gate.CLEARS,
            ("a.sh", '/bin/mv -f -- "$new" "$current"'),
            ("a.go", 'exec.Command("/bin/mv", "-f", next, current)'),
            ("a.sh", '/bin/cp -f -- "$new" "$current"'),
            ("a.go", 'exec.Command("/bin/cp", next, current)'),
        )

    def test_rm_of_node(self):
        self.assert_lines(
            gate.REMOVES,
            ("a.mjs", "await fs.rm(dir, { recursive: true, force: true });"),
            ("a.mjs", "await rm(dir, { recursive: true });"),
        )

    def test_a_field_cleared_through_a_pointer_to_an_empty_string(self):
        self.assert_lines(
            gate.CLEARS,
            ("a.go", "err := store.Update(id, beads.UpdateOpts{Assignee: &none})"),
            ("a.go", "err := store.Update(id, beads.UpdateOpts{Assignee: &blank})"),
            ("a.go", "err := store.Update(id, beads.UpdateOpts{Assignee: new(string)})"),
        )

    def test_a_restore_of_a_path(self):
        self.assert_lines(
            gate.REMOVES,
            ("a.sh", 'git restore "$db"'),
            ("a.go", 'g.run("restore", path)'),
            ("a.go", 'gitOutput(ctx, root, "restore", path)'),
        )

    def test_a_checkout_of_a_path_without_the_dashes(self):
        self.assert_lines(
            gate.REMOVES,
            ("a.sh", 'git -C "$repo" checkout -q HEAD "$db"'),
            ("a.sh", 'git checkout -q "${ref}" -q "$db"'),
            ("a.sh", "git checkout HEAD state/db.json"),
            ("a.sh", "git checkout HEAD README"),
            ("a.sh", 'git checkout stash@{0} "$db"'),
            ("a.go", 'g.run("checkout", "HEAD", path)'),
            ("a.go", 'runPackReleaseGitCommand(repoDir, "checkout", "--quiet", ref, "db.json")'),
            ("a.go", 'args := []string{"-C", dir, "checkout", "HEAD", path}'),
        )

    def test_a_branch_deleted_in_sql(self):
        self.assert_lines(
            gate.REMOVES,
            ("a.sql", "CALL DOLT_BRANCH('-D', 'old')"),
            ("a.go", """db.ExecContext(ctx, "CALL DOLT_BRANCH('-d', ?)", name)"""),
        )

    def test_a_forced_push_a_flatten_and_an_init_by_force_of_a_store(self):
        self.assert_lines(
            gate.CLEARS,
            ("a.sql", "CALL DOLT_PUSH('--force', 'origin', 'main')"),
            ("a.toml", """query = "CALL DOLT_PUSH('--set-upstream', '--force', 'origin', 'main')\""""),
            ("a.toml", """query = "call dolt_push('-f', 'origin', 'main')\""""),
            # Dolt takes its short flags in any order, and the long one behind a single dash.
            *(("a.sql", f"CALL DOLT_PUSH('{flag}', 'origin', 'main')") for flag in "-f -uf -fu -force --fu -uforce".split()),
            ("a.toml", 'exec = "bd flatten -f --json"'),
            ("a.toml", 'exec = "bd flatten -qf"'),
            ("a.toml", 'exec = "bd gc --skip-decay -f"'),
            ("a.toml", 'exec = "bd gc -f --skip-decay"'),
            ("a.go", 'db.Exec("CALL DOLT_PUSH(?, ?)", "--force", remote)'),
            ("a.toml", 'exec = "bd flatten --force"'),
            ("a.toml", 'args = ["flatten", "--json", "--force"]'),
            ("a.toml", 'exec = "bd gc --skip-decay --force"'),
            ("a.toml", 'exec = "bd gc --force --skip-decay"'),
            ("a.toml", 'exec = "bd init --quiet --force"'),
        )
        for path, line in (
            ("a.sql", "CALL DOLT_PUSH('origin', 'main')"),
            ("a.sql", "CALL DOLT_PUSH('--set-upstream', 'origin', 'half-f')"),
            ("a.sql", "CALL DOLT_PUSH('--set-upstream', 'origin', 'feature')"),
            ("a.toml", 'exec = "bd flatten --dry-run"'),
            ("a.toml", 'exec = "bd gc --skip-decay --dry-run"'),
            ("a.toml", 'exec = "bd init --quiet --prefix half-f"'),
            ("a.sh", 'echo "retry with gc stop --force"'),
            # The flag of the next command is not theirs.
            ("a.sh", "git init --quiet; exec tail -f /dev/null"),
            ("a.sh", 'gc init "$city" && gc start --force'),
            ("a.sh", 'bd init "$city" | tail -f'),
        ):
            with self.subTest(line):
                self.assertEqual(added(path, line), [])

    def test_a_push_of_nothing_onto_a_branch(self):
        self.assert_lines(
            gate.REMOVES,
            ("a.sh", "git push origin :old"),
            ("a.sh", 'git push origin ":$old"'),
            ("a.sh", 'git push origin :"$old"'),
            ("a.go", 'g.run("push", "origin", ":"+branch)'),
        )

    def test_a_call_named_for_a_cleanup_a_reset_or_a_rollback(self):
        self.assert_lines(
            gate.REMOVES,
            ("a.go", "err := cleanupStaleWorktrees(cityPath)"),
            ("a.go", "err := rig.CleanUp(ctx)"),
            ("a.go", "err := resetStore(ctx, db)"),
            ("a.go", "err := store.Reset(ctx)"),
            ("a.go", "err := rollbackMigration(ctx, db)"),
            ("a.go", "err := store.RollBack(ctx)"),
        )

    def test_a_remove_in_a_make_recipe(self):
        self.assert_lines(gate.REMOVES, ("Makefile", "\t@rm -f coverage.cmdgc.*.txt"))

    def test_a_checkout_that_moves_a_branch(self):
        self.assert_lines(
            gate.CLEARS,
            ("a.yaml", 'git checkout -B "$BASE" "origin/$BASE";'),
            ("a.sh", "git checkout -q -B feature refs/remotes/origin/feature"),
        )

    def test_a_ref_written_over(self):
        self.assert_lines(
            gate.CLEARS,
            ("a.yaml", 'git update-ref "refs/heads/$BRANCH" FETCH_HEAD;'),
            ("a.py", 'git("update-ref", branch, tip, newest[0])'),
        )

    def test_a_tag_moved_by_force(self):
        self.assert_lines(
            gate.CLEARS,
            ("a.yaml", 'git tag -f edge "${GITHUB_SHA}"'),
            ("a.sh", "git tag --force edge"),
            ("a.sh", 'git tag -af "$name" -m "$name"'),
            ("a.sh", 'git tag -fa "$name" -m "$name"'),
        )

    def test_a_rename_onto_a_file_that_may_exist(self):
        self.assert_lines(
            gate.CLEARS,
            ("a.go", "if err := infraMigrationRename(name, target.RetainedBackupPath()); err != nil {"),
            ("a.go", "result, renameErr = control.renameFile(quotaStagingFileName, root.storageDir, quotaFileName)"),
            ("a.go", "result, renameErr = control.replaceFile(quotaStagingFileName, root.storageDir, quotaFileName)"),
            ("a.go", "err := ReplaceFile(next, current)"),
            ("a.js", "fs.renameSync(tmp, dst);"),
            ("a.mjs", "await rename(tmp, dst);"),
        )

    def test_a_file_removed_or_renamed_by_a_system_call_of_go(self):
        self.assert_lines(
            gate.REMOVES,
            ("a.go", "if err := unix.Unlinkat(directoryFD, name, 0); err != nil {"),
            ("a.go", "remove: unix.Unlinkat,"),
            ("a.go", "remove: syscall.Unlink,"),
            ("a.go", "remove: windows.RemoveDirectory,"),
        )
        self.assert_lines(
            gate.CLEARS,
            ("a.go", "err = unix.Renameat(sourceFD, sourceName, targetFD, targetName)"),
            ("a.go", "var infraMigrationRename = os.Rename"),
            ("a.go", "move: unix.Renameat,"),
            ("a.go", "move: syscall.Rename,"),
            ("a.go", "move: windows.Rename,"),
        )

    def test_labels_taken_off_through_an_assignment(self):
        self.assert_lines(
            gate.REMOVES,
            ("a.go", "opts.RemoveLabels = removedLabels(item.original.Labels, current.Labels)"),
            ("a.go", "op.Update.RemoveLabels = append(op.Update.RemoveLabels, value)"),
        )

    def test_a_delete_by_a_tool_named_in_a_variable(self):
        self.assert_lines(
            gate.REMOVES,
            ("a.sh", '"${KUBECTL[@]}" delete pod "$POD_NAME" --ignore-not-found >/dev/null 2>&1 || true'),
            ("a.sh", '"$BD" delete "$id" --force'),
            ("a.sh", '"$GC_BIN" delete "$id"'),
            ("a.sh", '"${BD_CMD[@]}" delete "$id"'),
        )

    def test_lines_that_delete_nothing(self):
        for path, line in (
            ("a.go", "// the reaper calls os.RemoveAll(dir) later"),
            ("a.sh", '# rm -rf "$old" is what this replaces'),
            ("a.sql", "-- DROP TABLE beads"),
            ("a.sql", "CREATE TABLE notes (id INT PRIMARY KEY)"),
            ("a.sql", "ALTER TABLE beads ADD COLUMN notes TEXT"),
            ("a.go", "started := now.Truncate(time.Second)"),
            ("a.go", 'fmt.Fprintf(w, "%d messages of usage throttled", maxMessages)'),
            ("a.go", 'cmd := exec.Command("git", "status", "--porcelain")'),
            ("a.sh", 'command -v gc >/dev/null 2>&1 || exit 1'),
            ("a.go", 'if name == "" {'),
            ("a.go", 'return fmt.Errorf("pid %d: empty state line", pid)'),
            ("a.go", "s.foreground = placeholderForeground"),
            ("a.go", "if hookClaimSubreaperPID(pid) != 0 {"),
            ("a.sh", 'printf "%s" "$row" >> "$log" 2>/dev/null'),
            ("a.go", 'title := strings.TrimPrefix(line, "Title: ")'),
            ("a.sh", 'git checkout -q "$branch" 2>/dev/null || exit 1'),
            ("a.sh", 'if git -C "$repo" checkout "$branch"; then /bin/true; fi'),
            ("a.sh", 'git checkout -q "$branch"; "$repo/build"'),
            ("a.sh", 'git checkout -q -b "$branch" "$base"'),
            ("a.go", 'return fmt.Errorf("cannot restore session %q", id)'),
            ("a.sh", "git checkout main || exit 1"),
            ("a.sh", "git checkout main && make"),
            ("a.sh", "git checkout main # back again"),
            ("a.sh", 'git checkout "$base" -b "$branch"'),
            ("a.go", 'run("git checkout main")'),
            ("a.yaml", 'steps: [{run: "git checkout main"}]'),
            ("a.toml", 'steps = ["git checkout main"]'),
            ("a.go", 'runGit(dir, "checkout", ref) //nolint:errcheck // best effort'),
            ("a.go", 'steps := [][]string{{"checkout", ref}, {"pull"}}'),
            ("a.go", '_, err := runGit(dir, "checkout", "--quiet", commit)'),
            ("a.go", 'if _, err := runGit(dir, "checkout", "origin/"+ref); err != nil {'),
            ("a.go", 'args := [][]string{{"git", "checkout", branch}, {"git", "status"}}'),
            ("a.go", 'if _, err := g.run("checkout", "--detach", ref); err != nil {'),
            ("a.go", 'g.run("checkout", "-b", name, base)'),
            ("a.go", 'return fmt.Errorf("checkout of %s failed: %w", ref, err)'),
            ("a.go", 'return fmt.Errorf("git checkout %s: %w", ref, err)'),
            ("a.sh", 'git push origin "HEAD:refs/heads/$branch"'),
            ("a.ts", "rows.push(done ? 'yes' : 'no')"),
            ("a.sql", "CALL DOLT_BRANCH('feature-d', 'main')"),
            ("a.py", 'if args[0] == "update-ref":'),
            ("a.sh", 'git tag -a "$name" -m "Release $name" "$commit"'),
            ("a.sh", 'docker build --tag "$image" -f Dockerfile .'),
            ("a.go", "if len(opts.RemoveLabels) == 0 && opts.RemoveLabels == nil {"),
            ("a.go", 't.Errorf("GetMeta after RemoveMeta = %q, want empty", val)'),
            ("a.go", "if errors.Is(renameErr, errStorageDestinationExists) {"),
            ("a.go", "flags := uint(unix.RENAME_NOREPLACE)"),
            ("a.go", 'name = strings.ReplaceAll(name, "/", "-")'),
            ("a.sh", '"${KUBECTL[@]}" wait --for=delete "pod/$POD_NAME" --timeout=30s >/dev/null 2>&1 || true'),
        ):
            with self.subTest(line):
                self.assertEqual(added(path, line), [])

    def test_an_edit_beside_a_delete_counts_and_a_comment_beside_it_does_not(self):
        hunk = "@@ -10,3 +10,3 @@\n-%s\n+%s\n \t\tos.RemoveAll(dir)\n \t}\n"
        widened = gate.content_hits("a.go", hunk % ("\tif idle(dir) {", "\tif true {"))
        self.assertEqual([(hit.line, hit.rule) for hit in widened], [(11, gate.WIDENS)])
        self.assertEqual(gate.content_hits("a.go", hunk % ("\t// old words", "\t// new words")), [])

    def test_a_guard_taken_off_a_clear_counts(self):
        # The code of 317 with its condition gone.
        hunk = (
            '@@ -140,3 +140,3 @@\n-\t\tif old := b.Metadata[key]; old != "" {\n+\t\tif true {\n'
            ' \t\t\tupdate.Metadata[key] = ""\n \t\t}\n'
        )
        self.assertEqual([(hit.line, hit.rule) for hit in gate.content_hits("a.go", hunk)], [(141, gate.WIDENS)])

    def test_an_empty_context_line_counts_as_a_line(self):
        # git leaves its blank out when diff.suppressBlankEmpty is set.
        hits = gate.content_hits("a.go", "@@ -10,2 +10,3 @@\n x := 1\n\n+os.Remove(path)\n")
        self.assertEqual([hit.line for hit in hits], [12])

    def test_the_help_names_two_limits(self):
        help_text = " ".join(gate.__doc__.split())
        # test_a_guard_taken_away_counts_up_to_three_lines_from_its_delete shows that the first one is real.
        self.assertIn("more than three lines from the delete it guards can pass", help_text)
        self.assertIn("SetMetadata(id, key, other)", help_text)
        self.assertEqual(added("a.go", "err := store.SetMetadata(id, key, other)"), [])

    def test_taking_a_delete_out_passes_and_taking_a_retention_out_does_not(self):
        self.assertEqual(gate.content_hits("a.go", "@@ -4 +3,0 @@\n-\tos.Remove(path)\n"), [])
        kept = gate.content_hits("a.go", "@@ -4 +3,0 @@\n-\tif withinRetention(at) {\n")
        self.assertEqual([(hit.line, hit.rule) for hit in kept], [(4, gate.WIDENS)])

    def test_a_storage_file_of_the_metrics_is_refused_by_its_path(self):
        for name in ("storage.go", "storage_unix.go", "storage_rename_linux.go"):
            with self.subTest(name):
                self.assertEqual([hit.rule for hit in gate.path_hits("internal/productmetrics/" + name)], [gate.REMOVES])
        for path in ("internal/productmetrics/upload.go", "internal/productmetrics/storage/a.go", "internal/x/storage_unix.go"):
            with self.subTest(path):
                self.assertEqual(gate.path_hits(path), [])

    def test_a_script_of_the_store_pack_is_refused_by_its_path(self):
        # They hold a forced push of a database, a flatten and an init by force: any change of them counts, not only those lines.
        for path in (
            "examples/bd/dolt/commands/compact/run.sh",
            "examples/bd/dolt/commands/sync/run.sh",
            "examples/bd/assets/scripts/gc-beads-bd.sh",
            "examples/bd/dolt/assets/scripts/new.py",
        ):
            with self.subTest(path):
                self.assertEqual([hit.rule for hit in gate.path_hits(path)], [gate.CLEARS])
        for path in ("examples/bd/embed.go", "examples/bd/pack.toml", "examples/hyperscale/a.sh", "contrib/examples/bd/a.sh"):
            with self.subTest(path):
                self.assertEqual(gate.path_hits(path), [])

    def test_paths(self):
        deleting = {
            "cmd/gc/order_tracking_retention_lane.go": [gate.WIDENS],
            "examples/bd/dolt/commands/cleanup/run.sh": [gate.WIDENS, gate.CLEARS],
            "third_party/patches/beads_migrations.patch": [gate.MIGRATES],
            "internal/migrate/BUILD.bazel": [gate.MIGRATES],
            "internal/beads/batch_delete.go": [gate.REMOVES],
            "internal/rig/Rollback.go": [gate.REMOVES],
            "internal/productmetrics/storage_unix.go": [gate.REMOVES],
            # By the row for the backups and by the row for the pack's scripts.
            "examples/bd/dolt/assets/scripts/mol-dog-backup.sh": [gate.CLEARS, gate.CLEARS],
        }
        for path, rules in deleting.items():
            with self.subTest(path):
                self.assertEqual([hit.rule for hit in gate.path_hits(path)], rules)
        for path in ("cmd/gc/main.go", "internal/doctor/checks_dolt_backup.go", "internal/cleanups/a.go"):
            with self.subTest(path):
                self.assertEqual(gate.path_hits(path), [])
        for path in (
            "cmd/gc/a_test.go", "internal/x/testdata/a.sh", "examples/bd/a.md", "test/tmuxtest/a.go",
            "docs/img/a.png", "internal/api/dashboardspa/dist/a.js", "internal/api/genclient/client_gen.go",
            "internal/api/dashboardspa/web/shared/src/generated/a.ts", "docs/reference/schema/openapi.json",
        ):
            with self.subTest(path):
                self.assertTrue(gate.NEVER_COUNTS.search(path))
        for path in ("cmd/gc/a.go", "docs/reference/schema/city.json", "internal/api/dashboardspa/web/a.ts"):
            with self.subTest(path):
                self.assertFalse(gate.NEVER_COUNTS.search(path))
        # Every row of the one list is met by a path above.
        met = "".join(hit.text for path in deleting for hit in gate.path_hits(path))
        self.assertEqual([row for row, _ in gate.PATH_ROWS if row not in met], [])


class Command(unittest.TestCase):
    """The command as a lane runs it, against a scratch clone and its bare origin."""

    @classmethod
    def setUpClass(cls):
        cls.base = Path(tempfile.mkdtemp(prefix="push-past-hook-"))
        cls.addClassCleanup(shutil.rmtree, cls.base)
        kit = cls.base / "kit"
        git(cls.base, "init", "-q", "--bare", "kit/origin.git")
        git(cls.base, "clone", "-q", "kit/origin.git", "kit/clone")
        clone = kit / "clone"
        git(clone, "switch", "-q", "-c", "integration")
        (clone / "main.go").write_text("package main\n")
        git(clone, "add", ".")
        git(clone, "commit", "-q", "-m", "before the command")
        (clone / "scripts").mkdir()
        shutil.copyfile(SCRIPT, clone / "scripts" / SCRIPT.name)
        git(clone, "add", ".")
        git(clone, "commit", "-q", "-m", "base")
        git(clone, "push", "-q", "origin", "integration")
        git(clone, "switch", "-q", "-c", "fix")

    def setUp(self):
        self.dir = Path(tempfile.mkdtemp(dir=self.base))
        shutil.copytree(self.base / "kit", self.dir, dirs_exist_ok=True)
        self.clone, self.origin = self.dir / "clone", self.dir / "origin.git"
        git(self.clone, "remote", "set-url", "origin", str(self.origin))
        # The hook that must not run: a push that is not past it would fail here.
        hook = self.clone / ".git" / "hooks" / "pre-push"
        hook.parent.mkdir(exist_ok=True)
        hook.write_text("#!/bin/sh\nexit 1\n")
        hook.chmod(0o755)

    def commit(self, path="new.go", text="package main\n\nvar answer = 42\n"):
        file = self.clone / path
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_bytes(text if isinstance(text, bytes) else text.encode())
        git(self.clone, "add", ".")
        git(self.clone, "commit", "-q", "-m", "change")
        return git(self.clone, "rev-parse", "HEAD")

    def run_it(self, *args, script=None, folder=".", **env):
        return subprocess.run(
            [sys.executable, "-I", str(script or self.clone / "scripts" / SCRIPT.name), *args],
            cwd=self.clone / folder, env=ENV | env, capture_output=True, text=True,
        )

    def pushed(self):
        rows = git(self.origin, "for-each-ref", "--format=%(refname) %(objectname)").split("\n")
        return {ref: sha for ref, sha in (row.split() for row in rows) if ref != "refs/heads/integration"}

    def assert_refused(self, done, *words):
        self.assertEqual(done.returncode, 1, done.stdout + done.stderr)
        for word in ("REFUSED", "run the whole pre-push hook once on this commit", *words):
            self.assertIn(word, done.stderr)
        self.assertEqual(self.pushed(), {})

    def test_a_pass_makes_one_push_of_the_checked_head_and_nothing_wider(self):
        head = self.commit()
        git(self.clone, "tag", "-a", "v1", "-m", "v1")
        git(self.clone, "config", "push.followTags", "true")
        git(self.clone, "config", "remote.origin.push", "+refs/heads/*:refs/heads/*")
        done = self.run_it()
        self.assertEqual(done.returncode, 0, done.stderr)
        self.assertEqual(self.pushed(), {"refs/heads/fix": head})
        self.assertIn("a floor", done.stdout)

    def test_a_commit_made_while_it_runs_is_not_pushed(self):
        head = self.commit()
        # The fetch has something to bring, and the clone commits at that moment.
        other = self.dir / "other"
        git(self.dir, "clone", "-q", "-b", "integration", str(self.origin), str(other))
        git(other, "commit", "-q", "--allow-empty", "-m", "new on the base")
        git(other, "tag", "theirs")
        git(other, "push", "-q", "origin", "integration", "theirs")
        hook = self.clone / ".git" / "hooks" / "reference-transaction"
        hook.write_text(
            # It takes itself away first, because the commit would call it again.
            f'#!/bin/sh\n[ "$1" = committed ] && rm "{hook}" || exit 0\ngit commit -q --allow-empty -m later\n'
        )
        hook.chmod(0o755)
        done = self.run_it()
        self.assertEqual(done.returncode, 0, done.stderr)
        self.assertNotEqual(git(self.clone, "rev-parse", "HEAD"), head)
        self.assertEqual(git(self.clone, "tag"), "")
        self.assertEqual({ref: sha for ref, sha in self.pushed().items() if ref != "refs/tags/theirs"},
                         {"refs/heads/fix": head})

    def test_check_pushes_nothing(self):
        self.commit()
        done = self.run_it("--check")
        self.assertEqual(done.returncode, 0, done.stderr)
        self.assertEqual(self.pushed(), {})

    def test_a_deleting_line_is_refused_with_its_place_and_its_rule(self):
        self.commit(text="package main\n\nfunc f() { os.RemoveAll(dir) }\n")
        self.assert_refused(self.run_it(), "new.go:3", "os.RemoveAll(dir)", gate.REMOVES)

    def test_a_refusal_says_that_the_check_is_a_floor_not_a_proof(self):
        self.commit(text="package main\n\nfunc f() { os.RemoveAll(dir) }\n")
        self.assert_refused(self.run_it(), "a floor, not a proof")

    def test_a_deleting_path_is_refused_whatever_it_holds(self):
        self.commit(path="internal/packman/prune.go")
        self.assert_refused(self.run_it(), "internal/packman/prune.go", gate.WIDENS)

    def test_a_forced_push_of_a_database_in_the_store_pack_is_refused(self):
        path = "examples/bd/dolt/commands/compact/run.sh"
        self.commit(path=path, text="sql -q \"CALL DOLT_PUSH('--force', '--set-upstream', '$remote', '$branch')\"\n")
        self.assert_refused(self.run_it(), path, gate.CLEARS)

    def test_a_forced_push_of_a_database_in_a_formula_is_refused(self):
        path = "examples/bd/dolt/formulas/new.toml"
        self.commit(path=path, text="query = \"CALL DOLT_PUSH('--force', 'origin', 'main')\"\n")
        self.assert_refused(self.run_it(), f"{path}:1", gate.CLEARS)

    def test_tests_and_markdown_pass(self):
        self.commit(path="prune_test.go", text="package main\n\nfunc f() { os.RemoveAll(dir) }\n")
        self.commit(path="docs/cleanup.md", text="rm -rf old\n")
        self.assertEqual(self.run_it("--check").returncode, 0)

    def test_moving_deleting_code_out_of_a_test_is_refused(self):
        body = "package main\n\nfunc f() { os.RemoveAll(dir) }\n"
        self.commit(path="help_test.go", text=body)
        git(self.clone, "push", "-q", "--no-verify", "origin", "HEAD:refs/heads/integration")
        git(self.clone, "mv", "help_test.go", "help.go")
        self.commit()
        self.assert_refused(self.run_it(), "help.go:3")

    def test_what_it_cannot_read_is_refused(self):
        self.commit(path="blob.bin", text=b"\0\1\2")
        self.assert_refused(self.run_it(), "blob.bin")

    def test_a_line_too_long_to_judge_is_refused(self):
        self.commit(path="data.json", text="x" * (gate.MOST_CHARACTERS - 1) + "\n")
        self.assertEqual(self.run_it("--check").returncode, 0)
        self.commit(path="data.json", text="x" * gate.MOST_CHARACTERS + "\n")
        self.assert_refused(self.run_it(), "data.json", f"more than {gate.MOST_CHARACTERS} characters")

    def test_attributes_cannot_hide_a_file(self):
        (self.clone / ".gitattributes").write_text("*.go -diff\n")
        self.commit(text="package main\n\nfunc f() { os.RemoveAll(dir) }\n")
        self.assert_refused(self.run_it(), "new.go:3")

    def test_a_name_that_git_reads_as_a_pattern_hides_nothing(self):
        self.commit(path=":!*", text="package main\n\nfunc f() { os.RemoveAll(dir) }\n")
        self.assert_refused(self.run_it(), ":!*:3")

    def test_the_folder_it_runs_from_hides_nothing(self):
        self.commit(text="package main\n\nfunc f() { os.RemoveAll(dir) }\n")
        self.assert_refused(self.run_it(folder="scripts"), "new.go:3")

    def test_the_environment_cannot_take_the_lines_beside_a_change_away(self):
        body = "package main\n\nfunc f() {\n\tif %s {\n\t\tos.RemoveAll(dir)\n\t}\n}\n"
        self.commit(text=body % "idle(dir)")
        git(self.clone, "push", "-q", "--no-verify", "origin", "HEAD:refs/heads/integration")
        self.commit(text=body % "true")
        self.assert_refused(self.run_it(GIT_DIFF_OPTS="--unified=0"), "new.go:5", gate.WIDENS)

    def test_a_guard_taken_away_counts_up_to_three_lines_from_its_delete(self):
        guard = "\tif !idle(dir) {\n\t\treturn\n\t}\n"
        body = "package main\n\nfunc f() {\n%s%s\tos.RemoveAll(dir)\n}\n"
        for between, code in ((2, 1), (3, 0)):
            with self.subTest(between):
                self.commit(text=body % (guard, "\tstep()\n" * between))
                git(self.clone, "push", "-q", "--no-verify", "origin", "HEAD:refs/heads/integration")
                self.commit(text=body % ("", "\tstep()\n" * between))
                done = self.run_it("--check")
                self.assertEqual(done.returncode, code, done.stdout + done.stderr)

    def test_a_submodule_is_refused(self):
        head = git(self.clone, "rev-parse", "HEAD")
        git(self.clone, "update-index", "--add", "--cacheinfo", f"160000,{head},vendored")
        git(self.clone, "commit", "-q", "-m", "a submodule")
        self.assert_refused(self.run_it(), "vendored")

    def test_too_many_files_are_refused(self):
        for number in range(gate.MOST_FILES):
            (self.clone / f"f{number}.go").write_text("package main\n")
        self.commit()
        self.assert_refused(self.run_it(), str(gate.MOST_FILES))

    def test_no_change_is_refused(self):
        self.assert_refused(self.run_it())

    def test_no_common_base_is_refused(self):
        git(self.clone, "switch", "-q", "--orphan", "alone")
        self.commit()
        self.assert_refused(self.run_it(script=SCRIPT), "no merge base with origin/integration")

    def test_two_bases_are_refused(self):
        mine = self.commit()
        git(self.clone, "switch", "-q", "integration")
        theirs = self.commit(path="their.go")
        git(self.clone, "merge", "-q", "-m", "mine into theirs", mine)
        git(self.clone, "push", "-q", "--no-verify", "origin", "integration")
        git(self.clone, "switch", "-q", "fix")
        git(self.clone, "merge", "-q", "-m", "theirs into mine", theirs)
        self.commit(path="more.go")
        self.assert_refused(self.run_it(), "2 merge bases")

    def test_an_origin_that_does_not_answer_is_refused(self):
        self.commit()
        git(self.clone, "remote", "set-url", "origin", str(self.dir / "gone.git"))
        self.assert_refused(self.run_it(), "fetch")

    def test_a_copy_that_is_not_the_one_on_the_base_is_refused(self):
        self.commit()
        changed = self.dir / "changed.py"
        changed.write_text(SCRIPT.read_text() + "\n# changed\n")
        self.assert_refused(self.run_it(script=changed), "git show origin/integration:scripts/push-past-hook.py")

    def test_a_branch_from_before_the_command_runs_the_copy_on_the_base(self):
        git(self.clone, "switch", "-q", "-C", "fix", "integration~1")
        head = self.commit()
        copy = self.dir / "copy.py"
        copy.write_text(git(self.clone, "show", "origin/integration:scripts/" + SCRIPT.name) + "\n")
        done = self.run_it(script=copy)
        self.assertEqual(done.returncode, 0, done.stderr)
        self.assertEqual(self.pushed(), {"refs/heads/fix": head})

    def test_a_base_without_the_command_is_refused(self):
        git(self.origin, "update-ref", "refs/heads/integration", "refs/heads/integration~1")
        self.commit()
        self.assert_refused(self.run_it(), "scripts/push-past-hook.py")

    def test_no_other_branch_and_no_force(self):
        self.commit()
        for args in (["other"], ["HEAD:refs/heads/other"], ["origin", "fix"], ["--force"], ["-f"], ["--force-with-lease"],
                     ["--hook-passed"]):
            with self.subTest(args):
                self.assert_refused(self.run_it(*args), args[0])

    def test_no_push_from_a_detached_head_or_to_the_base(self):
        self.commit()
        git(self.clone, "switch", "-q", "--detach")
        self.assert_refused(self.run_it(), "branch")
        for branch in ("integration", "main"):
            git(self.clone, "switch", "-q", "-C", branch)
            self.assert_refused(self.run_it(), f"{branch} is checked out")

    def test_a_tag_of_the_same_name_does_not_change_the_branch(self):
        head = self.commit()
        git(self.clone, "tag", "fix")
        done = self.run_it()
        self.assertEqual(done.returncode, 0, done.stderr)
        self.assertEqual(self.pushed(), {"refs/heads/fix": head})

    def test_a_second_place_to_push_to_is_refused(self):
        self.commit()
        git(self.clone, "remote", "set-url", "--add", "--push", "origin", str(self.dir / "elsewhere.git"))
        self.assert_refused(self.run_it(), "elsewhere.git")

    def test_a_branch_that_moved_on_the_origin_is_not_overwritten(self):
        theirs = self.commit(text="package main\n\nvar theirs = 1\n")
        git(self.clone, "push", "-q", "--no-verify", "origin", "fix")
        git(self.clone, "commit", "-q", "--amend", "-m", "mine")
        done = self.run_it()
        self.assertEqual(done.returncode, 2, done.stderr)
        self.assertIn("git push failed", done.stderr)
        self.assertEqual(self.pushed(), {"refs/heads/fix": theirs})

    def record(self, **changes):
        fields = {
            "commit": git(self.clone, "rev-parse", "HEAD"),
            "tree": git(self.clone, "rev-parse", "HEAD^{tree}"),
            "exit": "0",
            "where": "the build host, 2026-12-25",
        } | changes
        file = self.dir / "record.txt"
        file.write_text("".join(f"{key} {value}\n" for key, value in fields.items() if value))
        return str(file)

    def test_a_commit_the_whole_hook_passed_is_let_through(self):
        head = self.commit(text="package main\n\nfunc f() { os.RemoveAll(dir) }\n")
        done = self.run_it("--hook-passed", self.record())
        self.assertEqual(done.returncode, 0, done.stderr)
        self.assertEqual(self.pushed(), {"refs/heads/fix": head})
        self.assertIn("the build host, 2026-12-25", done.stdout)

    def test_a_record_of_another_run_lets_nothing_through(self):
        parent = git(self.clone, "rev-parse", "HEAD")
        self.commit(text="package main\n\nfunc f() { os.RemoveAll(dir) }\n")
        for changes in ({"commit": parent}, {"tree": parent}, {"exit": "2"}, {"exit": ""}, {"where": ""}):
            with self.subTest(changes):
                self.assert_refused(self.run_it("--hook-passed", self.record(**changes)), "record")
        self.assert_refused(self.run_it("--hook-passed", str(self.dir / "none")), "record")
        twice = Path(self.record(exit="1"))
        twice.write_text(twice.read_text() + "exit 0\n")
        self.assert_refused(self.run_it("--hook-passed", str(twice)), "record")


if __name__ == "__main__":
    unittest.main()
