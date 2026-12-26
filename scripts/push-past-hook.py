#!/usr/bin/env python3
"""Push the checked-out branch once past the pre-push hook, unless its change may delete stored data.

usage: push-past-hook.py [--check] [--hook-passed RECORD]

It compares HEAD with its merge base on origin's integration branch. A changed
path or a changed line that meets a rule below refuses the push, and so does
anything it cannot read. Otherwise it pushes the commit it checked to the
branch's own name on origin, without force. The rules are a floor: a pass does
not prove that a change deletes nothing. Two limits of the floor:
- a guard taken away more than three lines from the delete it guards can pass,
  because only the lines the diff shows beside a change are read with it;
- a new value written over an old one through the store's own calls passes, as
  in SetMetadata(id, key, other); only an empty value is refused there.

--check        judge only, push nothing
--hook-passed  a file that says the whole hook passed on this very commit; the
               rules are then skipped. It holds four lines:
                   commit <the full commit id>
                   tree <the full tree id>
                   exit 0
                   where <the machine, the time, the log>

Only the copy on origin's integration branch counts, so a branch cannot loosen
its own rules. A branch that lacks this file, or has an older one, runs a copy:
    git fetch origin integration
    git show origin/integration:scripts/push-past-hook.py > FILE
    python3 -I FILE

Exit status: 0 pushed (or passed, with --check), 1 refused, 2 the push failed.
"""

import argparse
import collections
import os
import re
import subprocess
import sys

BASE = "integration"
THIS_FILE = os.path.abspath(__file__)
SELF = "scripts/push-past-hook.py"
MOST_FILES = 100
MOST_CHARACTERS = 3000  # in one line; the time a rule takes grows with the square of it
PUSH_SECONDS = 600

# What a refusal rests on: the review rule for a change that deletes data, in general terms.
REMOVES = "the change removes stored data"
CLEARS = "the change overwrites or clears stored data, so that the old value is kept nowhere"
WIDENS = "the change adds or widens a way to do so: a button, a route, a job, a sweep, a cascade, a retention"
MIGRATES = "a migration drops a table or column, deletes or rewrites rows, or narrows a type"
LATER = "a migration gives the database a way to remove, clear or replace stored values later"

# Tests, documents, and output that CI proves to be generated from files that are read here.
NEVER_COUNTS = re.compile(
    r"_test\.go$|(?:^|/)testdata/|\.md$|^test/"
    r"|^(?:docs|engdocs)/.*\.(?:mdx|txt|pdf|png|jpe?g|gif|svg|webp)$"
    r"|^internal/api/(?:dashboardspa/(?:dist|web/shared/src/generated)/|genclient/client_gen\.go$)"
    r"|^(?:internal/api|docs/reference/schema)/openapi\."
)

# A changed file with such a path is refused, whatever its change does. Case does not matter.
PATH_ROWS = (
    (r"(?:reaper|sweep|prune|purge|retention|cleanup)[^/]*$|(?:^|/)cleanup/", WIDENS),
    (r"migrat[^/]*$|^internal/migrate/", MIGRATES),
    (r"(?:delete|remove_all|_drop|rollback|_reset)[^/]*$", REMOVES),
    (r"^examples/bd/dolt/.*backup[^/]*$", CLEARS),
    # The scripts of the store's own pack: a forced push of a database, a flatten, an init over a store that is there.
    (r"^examples/bd/.*\.(?:sh|py)$", CLEARS),
    # The files whose whole job is the store of the metrics.
    (r"^internal/productmetrics/storage[^/]*\.go$", REMOVES),
)

_VERB = (
    r"(?:[Dd]elete|[Rr]emove|[Pp]urge|[Pp]rune|[Ww]ipe|[Dd]rop|[Ee]rase|[Dd]estroy|[Rr]eap|[Ss]weep|[Uu]nlink|[Bb]urn|[Dd]iscard"
    r"|[Uu]nregister|[Cc]lean[Uu]p|[Rr]eset|[Rr]oll[Bb]ack)"
)
# An added line that meets one of these is refused, and so is a change beside such a line.
LINE_ROWS = (
    # Calls: os.RemoveAll(x), store.Delete(id), wispPurge(ctx). The slices and maps helpers work in memory.
    (rf"(?<!slices\.)(?<!maps\.)\b\w*{_VERB}(?:[A-Z_]\w*)?\(|\bos\.(?:remove|unlink|rmdir)\b", REMOVES),
    # Go's own calls by package and verb, also when given as a value: os.RemoveAll, unix.Unlinkat, os.Rename.
    (r"\b(?:os|unix|syscall|windows)\.(?:Remove|Unlink)", REMOVES),
    (r"\b(?:os|unix|syscall|windows)\.Rename", CLEARS),
    (r"\b(?:rmtree|rmdir|rm(?:Sync)?)\(|\bRemove[A-Z]\w*:|\.Remove[A-Z]\w*\s*=(?!=)", REMOVES),
    # Commands, typed in a shell or given word by word: git worktree remove, "reset", "--hard", /bin/rm, and Make's @rm.
    (r"(?:^|[\s;&|(`'\"/@])(?:rm|rmdir|unlink|shred)\s+[-\"'$/~*{\w.]|\s--?delete\b", REMOVES),
    (r"[\"'](?:delete|remove|rm|prune|purge|wipe|drop)[\"']", REMOVES),
    (r"\breset\b.*\s--hard\b|\bclean\s+-|\b(?:branch|tag)\s+(?:.*\s)?-[dD]\b|\bworktree\s+(?:remove|prune)\b", REMOVES),
    # A checkout by force or of a path writes files over; a checkout of a branch does not.
    (r"\bcheckout\s+(?:.*\s)?(?:--force|-f|--|\.)(?![\w./-])|\brestore\s+-|\bpush\b.*\s(?:--force|-f)\b|\bupdate-ref\s+-d\b", REMOVES),
    # Without a dash: git restore "$db", git push origin :old, ":"+old, and a checkout with a second word, which is a path,
    # as in git checkout -q HEAD "$db" (after -b it is a start). The last row reads the same in Go: g.run("checkout", ref, path).
    (r"[Gg]it\b.*\srestore\s+\S|\bpush\b.*\s[\"']?:(?:[\"']?[\w$]|[\"']\s*\+)", REMOVES),
    (r"[Gg]it\b.*\scheckout\s+(?:-(?!\w*[bB]\b)\S+\s+)*(?![-%])(?:[$@]\{[^}]*\}|(?![$@]\{)[^\s;)}])+\s+(?:-(?!\w*[bB]\b)\S+\s+)*(?!\d?[<>])[^-+\s;&|#)}\]]",
     REMOVES),
    (r"[\"'](?:restore[\"'],\s*\S|checkout[\"'],(?:\s*[\"']-(?!\w*[bB]\b)[^,]*,)*(?!\s*[\"']-)[^,)}]+,\s*[^)}\s])", REMOVES),
    # A branch or a tag moved by force: git checkout -B main origin/main, git update-ref refs/heads/x FETCH_HEAD, git tag -f edge.
    (r"\bcheckout\s+(?:.*\s)?-\w*B\b|\bupdate-ref\s+[\"'$\w]|(?:^|\s)tag\s+(?:.*\s)?(?:-[a-z]?f[a-z]?|--force)\b", CLEARS),
    (r"\breflog\s+expire\b|\bstash\s+(?:drop|clear)\b", REMOVES),
    # The tool may stand in a variable: "${KUBECTL[@]}" delete pod, "$GC_BIN" delete.
    (r"\b(?i:bd|gc|kubectl|docker|helm)(?:_\w+)?\b.*\s(?:delete|purge|prune|rm|uninstall)\b", REMOVES),
    (r"(?i:\bDELETE\b.*\bFROM\b|\bDOLT_(?:GC|RESET|CLEAN|PURGE\w*)\b|\bdolt\s+(?:gc|reset|clean)\b)|\bTRUNCATE\s+\w", REMOVES),
    (r"(?i)\bDOLT_BRANCH\(.*\W-d\b", REMOVES),
    # A store written over by force: a push onto its remote, a flatten or a gc of its history, an init where one stands.
    # The flag has short forms: -f, -uf and -force for the push, -f for the flatten and the gc.
    (r"(?i:DOLT_PUSH.*\W--?u?f)|(?:flatten|init|gc(?=.*--skip-decay))\s(?:[^;&|]*\s)?(?:--force|-\w*f)", CLEARS),
    # Stored fields set to nothing: Metadata[key] = "", b.Assignee = "", {holdKey: ""}, stringPtr(""), --assignee "",
    # and by the names of an empty value: Assignee: &unassigned, ParentID = &empty, &none, &blank, new(string).
    (r"(?:\]|\.[A-Z]\w*)\s*=\s*\"\"|:\s*\"\"\s*[,}]|[Ss]et\w*\(.*,\s*\"\"\s*[,)]|[Pp]tr\w*\(\"\"\)|(?:\b[Cc]lear[A-Z]\w*|\.[Cc]lear)\(", CLEARS),
    (r"--unset-metadata|--[\w-]+[\"']?[=,\s]\s*(?:\"\"|'')|[=:,]\s*&?(?:empty|unassigned)\s*(?:[,)}]|$)", CLEARS),
    (r"[=:,]\s*(?:&(?:none|blank)|new\(string\))\s*(?:[,)}]|$)", CLEARS),
    # Files written over: Go, Python and JavaScript calls, then the shell. Truncate with a time rounds a clock.
    # A rename may land on a file that is there, whatever the call is named: infraMigrationRename(, fs.renameSync(.
    (r"\b\w*(?:(?:[Ww]rite|[Rr]eplace)File|[Rr]ename)\w*\(|\bO_TRUNC\b|\bos\.Create\(|\.[Tt]runcate\((?!.*\btime\.)", CLEARS),
    (r"\bopen\([^)]*[\"']w|\.write_(?:text|bytes)\(|\bos\.replace\(|\bshutil\.move\(", CLEARS),
    (r"(?:^|[\s;&|(/])(?:mv|cp|tee|truncate)\s+[-\"'$/~{\w.]|\bsed\s+-i", CLEARS),
    (r"(?:^|[^0-9&>=-])>\s*[\"']?\$|(?:^|\s)>\s*[\"']?(?:~|/(?!dev/))", CLEARS),
    (r"(?i)\bUPDATE\s+\S+\s+SET\b|\bDO\s+UPDATE\s+SET\b|\bON\s+DUPLICATE\s+KEY\s+UPDATE\b|\bREPLACE\s+INTO\b", CLEARS),
    (r"\bMethodDelete\b|[\"'`]DELETE(?:[\"'`]|\s+/)", WIDENS),
    (r"(?i)\bDROP\s+(?:TABLE|COLUMN|DATABASE|SCHEMA|VIEW)\b|\bALTER\s+TABLE\b.*\b(?:DROP|MODIFY|CHANGE|ALTER)\b", MIGRATES),
    (r"(?i)\bON\s+DELETE\s+(?:CASCADE|SET\s+(?:NULL|DEFAULT))\b|\bCREATE\s+(?:OR\s+REPLACE\s+)?(?:TRIGGER|RULE)\b", LATER),
)
# An added or a removed line that meets one of these is refused: taking a limit out widens too.
LIMIT_ROWS = (
    (r"(?i)retention|sweep|cascade|prune|purge|(?<!sub)reaper|auto_?reap|cutoff|delete_?after|older[-_]than", WIDENS),
    # The names of limits: max_session_age, MinAge, RetainAge, wisp_ttl, WispTTL, wisp_gc_interval, AutoGCEnabled.
    (r"(?i:(?:min|max|retain)_(?:[a-z]+_)*age(?![a-z]))|(?:[Mm]in|[Mm]ax|[Rr]etain)(?:[A-Z][a-z]+)*Age(?![a-z])", WIDENS),
    (r"[Tt]tl(?![a-z])|TTL|(?i:gc_?(?:interval|enabled))", WIDENS),
)

Hit = collections.namedtuple("Hit", "path line text rule")


class Refused(Exception):
    """The push is refused; the text says what could not be told or what was asked."""


def meets(rows, text):
    # Go gives a command word by word: "checkout", ref, "--" is read as checkout ref -- too.
    forms = {text, re.sub(r"[\"',]+", " ", text)}
    return next((rule for pattern, rule in rows if any(re.search(pattern, form) for form in forms)), None)


def path_hits(path):
    return [Hit(path, 0, f"its path matches {row}", rule) for row, rule in PATH_ROWS if re.search(row, path, re.I)]


def is_comment(path, text):
    mark = "//" if re.search(r"\.(?:go|[cm]?[jt]sx?|css)$", path) else "--" if path.endswith(".sql") else "#"
    return not text.strip() or text.lstrip().startswith(mark)


def content_hits(path, patch):
    """Return a Hit for each line of one file's unified diff that meets a rule."""
    hits, beside = [], []
    old = new = 0
    code_changed = False
    for row in patch.split("\n") + ["@@ -0 +0 @@"]:
        if start := re.match(r"@@ -(\d+)(?:,\d+)? \+(\d+)", row):
            hits += beside if code_changed else []
            beside, code_changed = [], False
            old, new = int(start[1]), int(start[2])
            continue
        sign, text = row[:1] or " ", row[1:]
        if not (old or new) or sign not in ("+", "-", " "):
            continue
        line = old if sign == "-" else new
        old += sign != "+"
        new += sign != "-"
        if is_comment(path, text):
            continue
        code_changed |= sign != " "
        if sign == " ":
            if meets(LINE_ROWS, text):
                beside.append(Hit(path, line, f"changed beside: {text.strip()}", WIDENS))
            continue
        rows = LIMIT_ROWS if sign == "-" else LINE_ROWS + LIMIT_ROWS
        if rule := meets(rows, text):
            hits.append(Hit(path, line, text.strip(), rule))
    return hits


def git(*args):
    """Run a git command that reads; anything but success is a refusal."""
    try:
        done = subprocess.run(["git", *args], capture_output=True, timeout=120)
    except (OSError, subprocess.TimeoutExpired) as err:
        raise Refused(f"git could not be asked: {err}") from err
    if done.returncode:
        raise Refused(f"git {args[0]} failed: {done.stderr.decode(errors='replace').strip() or done.returncode}")
    return done.stdout


def ask(*args):
    return git(*args).decode(errors="replace").strip()


def branch_to_push():
    try:
        branch = ask("symbolic-ref", "HEAD").removeprefix("refs/heads/")
    except Refused as err:
        raise Refused("no branch is checked out, so there is no name to push to") from err
    if branch in (BASE, "main"):
        raise Refused(f"{branch} is checked out; this command never pushes to it")
    places = ask("remote", "get-url", "--all", "--push", "origin").split("\n")
    if places != ask("remote", "get-url", "--all", "origin").split("\n") or len(places) != 1:
        raise Refused(f"origin is read from one place and pushed to another: {', '.join(places)}")
    return branch


def load_base():
    """Fetch the base branch and see that this file is the copy it holds."""
    refspec = f"+refs/heads/{BASE}:refs/remotes/origin/{BASE}"
    git("fetch", "--quiet", "--no-tags", "origin", refspec)
    with open(THIS_FILE, "rb") as own:
        mine = own.read()
    if git("cat-file", "blob", f"refs/remotes/origin/{BASE}:{SELF}") != mine:
        raise Refused(f"this copy is not the one on the base; run that one: git show origin/{BASE}:{SELF} > FILE")


def judge(head):
    """Return the hits of the whole change from the merge base to head."""
    try:
        bases = ask("merge-base", "--all", f"refs/remotes/origin/{BASE}", head).split()
    except Refused as err:
        raise Refused(f"no merge base with origin/{BASE}") from err
    if len(bases) != 1:
        raise Refused(f"{len(bases)} merge bases with origin/{BASE}; it takes one")
    # diff-tree looks for no renames, so code moved out of a test counts as new.
    diff = ("diff-tree", "-r", "--ignore-submodules=none")
    files = [name for name in git(*diff, "-z", "--name-only", bases[0], head).split(b"\0") if name]
    if not files:
        raise Refused(f"no change against origin/{BASE}")
    if len(files) > MOST_FILES:
        raise Refused(f"{len(files)} changed files; more than {MOST_FILES} are not judged")
    hits = []
    for name in files:
        path = name.decode(errors="replace")
        if NEVER_COUNTS.search(path):
            continue
        hits += path_hits(path)
        try:
            patch = git("--literal-pathspecs", *diff, "-p", "-U3", "--text", "--no-ext-diff", "--no-textconv",
                        bases[0], head, "--", name).decode()
        except UnicodeDecodeError as err:
            raise Refused(f"{path} is not text, so its change cannot be read") from err
        if "\0" in patch or "\n+Subproject commit " in patch:
            raise Refused(f"{path} is not text, so its change cannot be read")
        if max(map(len, patch.split("\n"))) > MOST_CHARACTERS:
            raise Refused(f"{path} has a line of more than {MOST_CHARACTERS} characters, which is not judged")
        hits += content_hits(path, patch)
    return hits


def read_record(file, head):
    """Return where the whole hook passed on head, or refuse the record."""
    try:
        with open(file, encoding="utf-8") as record:
            rows = [line.strip().split(None, 1) for line in record if line.strip()]
        fields = dict(rows)
    except (OSError, ValueError) as err:
        raise Refused(f"the record of the hook's run cannot be read: {err}") from err
    if len(fields) != len(rows):
        raise Refused("the record of the hook's run says one thing twice")
    want = {"commit": head, "tree": ask("rev-parse", f"{head}^{{tree}}"), "exit": "0"}
    for key, value in want.items():
        if fields.get(key) != value:
            raise Refused(f"the record of the hook's run says {key} {fields.get(key)}, not {value}")
    if not fields.get("where"):
        raise Refused("the record of the hook's run does not say where it ran")
    return fields["where"]


def refuse(reason, hits=()):
    print(f"REFUSED, nothing was pushed: {reason}", file=sys.stderr)
    for hit in hits[:10]:
        place = f"{hit.path}:{hit.line}" if hit.line else hit.path
        text = "".join(char if char.isprintable() else " " for char in hit.text[:160])
        print(f"  {place}: {text}\n    rule: {hit.rule}", file=sys.stderr)
    if len(hits) > 10:
        print(f"  and {len(hits) - 10} more", file=sys.stderr)
    print("The way through: run the whole pre-push hook once on this commit, then push. A plain git push runs it here; "
          "if it passed on another machine, name the record of that run with --hook-passed.\n"
          "This check is a floor, not a proof: the same delete in other words may pass it and still deletes.",
          file=sys.stderr)
    return 1


class Parser(argparse.ArgumentParser):
    def error(self, message):
        raise Refused(message)


def main(argv):
    parser = Parser(add_help=False, allow_abbrev=False)
    parser.add_argument("--help", action="store_true")
    parser.add_argument("--check", action="store_true")
    parser.add_argument("--hook-passed", metavar="RECORD", type=os.path.abspath)
    # This one variable outranks the number of context lines that judge() asks for.
    os.environ.pop("GIT_DIFF_OPTS", None)
    try:
        options, rest = parser.parse_known_args(argv)
        if options.help:
            print(__doc__)
            return 0
        if rest:
            raise Refused(f"{' '.join(rest)}: it pushes the checked-out branch to its own name, never another "
                          "and never with force")
        os.chdir(ask("rev-parse", "--show-toplevel"))
        branch, head = branch_to_push(), ask("rev-parse", "HEAD^{commit}")
        load_base()
        if options.hook_passed:
            print(f"The whole hook passed on {head}: {read_record(options.hook_passed, head)}")
        elif hits := judge(head):
            return refuse(f"{head[:12]} may delete stored data ({len(hits)} places)", hits)
        else:
            print(f"Passed: no path and no line of {head[:12]} meets a rule. The check is a floor: "
                  "a pass does not prove that the change deletes nothing.", flush=True)
    except Refused as err:
        return refuse(err)
    if options.check:
        return 0
    push = ["git", "push", "--no-verify", "--no-follow-tags", "--recurse-submodules=no", "origin",
            f"{head}:refs/heads/{branch}"]
    try:
        failed = "git push failed" if subprocess.run(push, timeout=PUSH_SECONDS).returncode else ""
    except subprocess.TimeoutExpired:
        failed = f"The push was cut off after {PUSH_SECONDS} s"
    if failed:
        print(f"{failed}. Before another try, see what origin holds: git ls-remote origin refs/heads/{branch}",
              file=sys.stderr)
        return 2
    print(f"Pushed {head} to {branch} on origin, past the hook.")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
