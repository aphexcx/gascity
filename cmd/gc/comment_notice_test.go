package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/session"
)

type testFakeBdState struct {
	NextID      int                          `json:"next_id"`
	LastTouched string                       `json:"last_touched,omitempty"`
	Beads       map[string]testFakeBdRecord  `json:"beads"`
	Comments    map[string][]testFakeComment `json:"comments"`
}

type testFakeBdRecord struct {
	ID          string            `json:"id"`
	Title       string            `json:"title"`
	Status      string            `json:"status"`
	IssueType   string            `json:"issue_type"`
	CreatedAt   string            `json:"created_at"`
	UpdatedAt   string            `json:"updated_at"`
	Assignee    string            `json:"assignee,omitempty"`
	From        string            `json:"from,omitempty"`
	Parent      string            `json:"parent,omitempty"`
	Ephemeral   bool              `json:"ephemeral,omitempty"`
	Description string            `json:"description,omitempty"`
	Pinned      bool              `json:"pinned,omitempty"`
	BlockedBy   []string          `json:"blocked_by,omitempty"`
	Labels      []string          `json:"labels,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

type testFakeComment struct {
	ID        string `json:"id"`
	IssueID   string `json:"issue_id"`
	Author    string `json:"author"`
	Text      string `json:"text"`
	CreatedAt string `json:"created_at"`
}

type testNotifyCall struct {
	sender    string
	recipient string
	msgID     string
}

type commentNoticeTestEnv struct {
	cityDir     string
	statePath   string
	binDir      string
	notifyCalls []testNotifyCall
}

func setupCommentNoticeCity(t *testing.T, confirmOn bool, initial testFakeBdState) *commentNoticeTestEnv {
	t.Helper()
	disableManagedDoltRecoveryForTest(t)

	cityDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityDir, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	setCwd(t, cityDir)

	var tomlBuf strings.Builder
	tomlBuf.WriteString("[workspace]\n\n[providers.claude]\nbase = \"builtin:claude\"\n")
	if confirmOn {
		tomlBuf.WriteString("\n[dispatch]\nconfirm = \"on\"\n")
	}
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(tomlBuf.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	writeBuiltinImportsFixture(t, cityDir, "core", "bd")

	for _, name := range []string{"worker", "reviewer", "coordinator"} {
		agentDir := filepath.Join(cityDir, "agents", name)
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "agent.toml"), []byte("provider = \"claude\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if initial.NextID <= 0 {
		initial.NextID = 100
	}
	if initial.Beads == nil {
		initial.Beads = map[string]testFakeBdRecord{}
	}
	if initial.Comments == nil {
		initial.Comments = map[string][]testFakeComment{}
	}
	statePath := filepath.Join(t.TempDir(), "bd-state.json")
	rawState, err := json.MarshalIndent(initial, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, rawState, 0o600); err != nil {
		t.Fatal(err)
	}

	binDir := useFakeBd(t)
	t.Setenv("BD_TEST_STATE", statePath)
	t.Setenv("GC_BEADS", "bd")
	t.Setenv("GC_MAIL", "")
	t.Setenv("GC_SESSION", "fake")
	t.Setenv("GC_NO_API", "1")
	t.Setenv("GC_CITY", cityDir)
	t.Setenv("GC_CITY_PATH", cityDir)
	t.Setenv("GC_WORK_RECORD_ENFORCE", "")
	t.Setenv("GC_SESSION_ID", "")
	t.Setenv("GC_ALIAS", "")
	t.Setenv("GC_AGENT", "")
	t.Setenv("GC_TEMPLATE", "")
	t.Setenv("GC_SESSION_NAME", "")
	t.Setenv("BEADS_ACTOR", "")

	origCityFlag := cityFlag
	origRigFlag := rigFlag
	cityFlag = cityDir
	rigFlag = ""
	t.Cleanup(func() {
		cityFlag = origCityFlag
		rigFlag = origRigFlag
	})

	env := &commentNoticeTestEnv{
		cityDir:   cityDir,
		statePath: statePath,
		binDir:    binDir,
	}
	stubCommentNoticeWake(t, func(sender, recipient, messageID string) {
		env.notifyCalls = append(env.notifyCalls, testNotifyCall{sender: sender, recipient: recipient, msgID: messageID})
	})
	return env
}

// useFakeBd makes the stand-in the bd of this test, whatever bd and whatever settings of
// bd the shell that started the test names. It returns the directory the stand-in is in.
func useFakeBd(t *testing.T) (binDir string) {
	t.Helper()
	binDir = t.TempDir()
	stubPath := filepath.Join(binDir, "bd")
	if err := os.WriteFile(stubPath, []byte(testFakeBdPythonScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BD_BIN", stubPath)
	t.Setenv("BD_DB", "")
	t.Setenv("BEADS_CENTRAL_CONFIG", filepath.Join(binDir, "server.json")) // else the user's own is read
	return binDir
}

func (e *commentNoticeTestEnv) loadState(t *testing.T) testFakeBdState {
	t.Helper()
	raw, err := os.ReadFile(e.statePath)
	if err != nil {
		t.Fatalf("reading fake bd state: %v", err)
	}
	var st testFakeBdState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decoding fake bd state: %v", err)
	}
	return st
}

func (e *commentNoticeTestEnv) messageBeads(t *testing.T) []testFakeBdRecord {
	t.Helper()
	st := e.loadState(t)
	var msgs []testFakeBdRecord
	for _, rec := range st.Beads {
		if rec.IssueType == "message" {
			msgs = append(msgs, rec)
		}
	}
	return msgs
}

func (e *commentNoticeTestEnv) eventsOfType(t *testing.T, typ string) []events.Event {
	t.Helper()
	var out []events.Event
	for _, ev := range readCityEventTypes(t, e.cityDir) {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func makeFakeSessionRecord(id, alias, template, state, claimID string) testFakeBdRecord {
	meta := map[string]string{
		"alias":              alias,
		"template":           template,
		"state":              state,
		"session_name":       id,
		"continuation_epoch": "1",
		"provider":           "claude",
	}
	if claimID != "" {
		meta[beadmeta.CurrentClaimBeadIDMetadataKey] = claimID
	}
	return testFakeBdRecord{
		ID:        id,
		Title:     alias,
		Status:    "open",
		IssueType: session.BeadType,
		CreatedAt: "2026-12-10T03:00:00Z",
		UpdatedAt: "2026-12-10T03:00:00Z",
		Labels:    []string{session.LabelSession},
		Metadata:  meta,
	}
}

func makeFakeWorkRecord(id, status, assignee, sessionID string) testFakeBdRecord {
	meta := map[string]string{
		beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeRan,
	}
	if sessionID != "" {
		meta[beadmeta.SessionIDMetadataKey] = sessionID
	}
	return testFakeBdRecord{
		ID:        id,
		Title:     "work " + id,
		Status:    status,
		IssueType: "task",
		CreatedAt: "2026-12-10T03:00:00Z",
		UpdatedAt: "2026-12-10T03:00:00Z",
		Assignee:  assignee,
		Metadata:  meta,
	}
}

const testFakeBdPythonScript = `#!/usr/bin/env python3
import json
import os
import sys

state_path = os.environ["BD_TEST_STATE"]

# With BD_DEBUG_ROUTING bd says which redirects and which route it follows.
def say_routing(line):
    if os.environ.get("BD_DEBUG_ROUTING"):
        sys.stderr.write(f"[routing] {line}\n")

# A .beads directory can hold the path of another in its place. bd follows it from
# BEADS_DIR, from -C and from a route, and not from --db. A relative one starts at
# the parent of the directory as bd was given it: for BEADS_DIR that is where its
# links end, for a route it is the path that the route names.
def redirected(d):
    path = os.path.join(d, "redirect")
    if not os.path.exists(path):
        return d
    to = os.path.realpath(os.path.normpath(os.path.join(os.path.dirname(d), open(path).read().strip())))
    if "redirect" not in os.environ.get("BD_TEST_FAIL", "").split(","):
        say_routing(f"Followed redirect from {d} -> {to}")
    return to

beads_dir = os.environ.get("BEADS_DIR", "")
beads_dir = redirected(os.path.realpath(beads_dir)) if beads_dir else ""
scoped_state = os.path.join(beads_dir, "bd-state.json")
if beads_dir and os.path.exists(scoped_state):
    # A scope with a ledger of its own. When that ledger is on a server of its
    # own, only a client pointed at that server's port reaches it.
    port_file = os.path.join(beads_dir, "own-server-port")
    if not os.path.exists(port_file) or open(port_file).read().strip() == os.environ.get("BEADS_DOLT_SERVER_PORT", ""):
        state_path = scoped_state
failing = os.environ.get("BD_TEST_FAIL", "").split(",")

def fail_if(name):
    if name in failing:
        sys.stderr.write(f"Error: injected failure: {name}\n")
        sys.exit(1)

def load():
    with open(state_path, "r", encoding="utf-8") as f:
        return json.load(f)

def save(st):
    tmp = state_path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(st, f, indent=2)
    os.replace(tmp, state_path)

def refuse(message):
    sys.stderr.write(f"Error: {message}\n")
    sys.exit(1)

# emit prints what where, dolt show and sql answer. Only they know bd's JSON
# envelope here: gc cannot read a store through it, so a city that runs with it
# is one that reads its own records in process.
def emit(answer):
    if os.environ.get("BD_JSON_ENVELOPE") == "1":
        answer = {"data": answer, "schema_version": 1}
    elif isinstance(answer, dict):
        answer = {**answer, "schema_version": 1}
    print(json.dumps(answer))

raw_args = sys.argv[1:]
if os.environ.get("BD_TEST_LOG"):
    with open(os.environ["BD_TEST_LOG"], "a", encoding="utf-8") as f:
        f.write(json.dumps(raw_args) + "\n")
args = []
json_out = False
actor_flag = ""
readonly = False
chosen = {}
use_global = False
i = 0
while i < len(raw_args):
    a = raw_args[i]
    if a == "--json":
        json_out = True
    elif a == "--actor" and i + 1 < len(raw_args):
        actor_flag = raw_args[i + 1]
        i += 1
    elif a.startswith("--actor="):
        actor_flag = a.split("=", 1)[1]
    elif a in ("-C", "--directory", "--db", "--database", "--dolt-auto-commit") and i + 1 < len(raw_args):
        i += 1
        chosen["--directory" if a == "-C" else a] = raw_args[i]
    elif a.startswith(("--directory=", "--db=", "--database=", "--dolt-auto-commit=")):
        chosen[a.split("=", 1)[0]] = a.split("=", 1)[1]
    elif a == "--readonly":
        readonly = True
    elif a.split("=", 1)[0] == "--global":
        use_global = a != "--global=false"
    elif a.split("=", 1)[0] in ("--sandbox", "--no-color", "--quiet", "-q", "--verbose", "-v", "--ignore-schema-skew"):
        pass
    else:
        args.append(a)
    i += 1

if not args:
    sys.exit(0)

cmd = {"done": "close"}.get(args[0], args[0])
fail_if("everything")

# The ledger the flags choose, as bd 1.4.0 chooses it on an embedded store, on a
# proxied one, and on a server several projects share. A path to a database wins
# over a directory. A --db value that is no path names a database.
store_mode = os.environ.get("BD_TEST_STORE", "embedded")
where_dir = beads_dir
if chosen.get("--directory"):
    where_dir = redirected(os.path.join(chosen["--directory"], ".beads"))
    state_path = os.path.join(where_dir, "bd-state.json")
database = chosen.get("--database", "")
db = chosen.get("--db", "")
if db and "/" not in db and not os.path.exists(db):
    database = db
elif db:
    if os.path.basename(db) in ("embeddeddolt", "dolt"):
        db = os.path.dirname(db)
    state_path = os.path.join(db, "bd-state.json") if os.path.isdir(db) else db
    where_dir = os.path.dirname(state_path)

# What a .beads directory says of its database, unless the environment says it.
def setting(d, name, variable, default):
    path = os.path.join(d, name)
    return os.environ.get(variable) or (open(path).read().strip() if os.path.exists(path) else default)

def own_database(d):
    return setting(d, "dolt-database", "", "beads")

# The dolt.* settings of a workspace: its config.yaml, and over it its config.local.yaml,
# which counts only beside the other.
def yaml_settings(workspace):
    keys = {}
    for name in ("config.yaml", "config.local.yaml"):
        path = os.path.join(workspace, name)
        if not os.path.exists(path):
            break
        keys.update(line.strip().split(": ", 1) for line in open(path) if ": " in line)
    return keys

def json_file(path):
    return json.load(open(path)) if path and os.path.exists(path) else {}

# What the .env beside a workspace adds to the environment of a bd that runs for it: what
# the environment does not have at all. bd 1.4 takes no host from there.
def dotenv(workspace, variable):
    path = os.path.join(workspace, ".env")
    if variable in os.environ or not os.path.exists(path) or (bd_version != "1.3" and variable == "BEADS_DOLT_SERVER_HOST"):
        return ""
    return dict(line.strip().split("=", 1) for line in open(path)).get(variable, "")

# Where a client of the store in d finds its server. bd 1.4 was measured, bd 1.3 read in
# its sources. The .env and the config.yaml that have a say are those of the workspace bd
# runs for: for a store at the end of a route that is not d. Such a store alone also takes
# the host of the central server.json.
def endpoint(d, workspace):
    keys = yaml_settings(workspace)
    host = keys.get("dolt.host", "127.0.0.1")
    if d != workspace:
        host = json_file(os.environ.get("BEADS_CENTRAL_CONFIG", "")).get("dolt_server_host") or host
    host = setting(d, "dolt-server.host", "BEADS_DOLT_SERVER_HOST", json_file(os.path.join(d, "metadata.json")).get("dolt_server_host") or host)
    port = setting(d, "dolt-server.port", "BEADS_DOLT_SERVER_PORT", keys.get("dolt.port", "3307"))
    if keys.get("dolt.shared-server") == "true" and not os.environ.get("BEADS_DOLT_SERVER_PORT"):
        port = "3308"  # the server of all shared workspaces, whatever d says of its own
    return {
        "host": dotenv(workspace, "BEADS_DOLT_SERVER_HOST") or host,
        "port": int(dotenv(workspace, "BEADS_DOLT_SERVER_PORT") or port),
        "socket": os.environ.get("BEADS_DOLT_SERVER_SOCKET") or dotenv(workspace, "BEADS_DOLT_SERVER_SOCKET") or bound_socket(d, workspace),
    }

# A socket in a store's own metadata.json. bd 1.3 does not go by it for a route.
def bound_socket(d, workspace):
    path = os.path.join(d, "metadata.json")
    if not os.path.exists(path) or (bd_version == "1.3" and d != workspace):
        return ""
    return json.load(open(path)).get("dolt_server_socket", "")

bd_version = os.environ.get("BD_TEST_VERSION", "1.4")

# where and dolt show open no store: they follow a path, and answer for the
# configured database when a flag gives only the name of one. A relative path
# comes back in "path" as it was given. An inherited BEADS_DB or BD_DB comes before
# BEADS_DIR and -C for these two, and for no command that opens a store.
if cmd in ("where", "dolt", "config") and (not db or database == db):
    where_dir = os.environ.get("BEADS_DB") or os.environ.get("BD_DB") or where_dir

# A workspace of an older bd has config.json in place of metadata.json. dolt show, and
# in bd 1.3 where as well, writes the new file and removes the old one.
legacy = os.path.join(where_dir, "config.json")
if (cmd == "dolt" or cmd == "where" and bd_version == "1.3") and os.path.exists(legacy) and not os.path.exists(os.path.join(where_dir, "metadata.json")):
    os.replace(legacy, os.path.join(where_dir, "metadata.json"))

# What a workspace's own yaml files say of a dolt.* key. bd 1.3 opens the store for it too.
if args[:2] == ["config", "get"]:
    fail_if("config-get")
    emit({"key": args[2], "location": "config.yaml", "value": yaml_settings(where_dir).get(args[2], "")})
    sys.exit(0)

# These leave the ticket behind as the one that update and close take without an ID.
# Of the reads that is show alone. bd 1.4 keeps from it with --readonly, bd 1.3 does not.
if cmd in ("show", "update", "close", "comment") and os.path.isdir(where_dir) and not (readonly and bd_version != "1.3"):
    with open(os.path.join(where_dir, "last-touched"), "w", encoding="utf-8") as f:
        f.write(next((a for a in args[1:] if not a.startswith("-")), "") + "\n")

if cmd == "where":
    fail_if("where")
    emit({"path": where_dir, "database_path": os.path.abspath(os.path.join(where_dir, "embeddeddolt" if store_mode == "embedded" else "dolt"))})
    sys.exit(0)

if args[:2] == ["dolt", "show"]:
    fail_if("dolt-show")
    fail_if("dolt-show in " + os.path.basename(os.path.dirname(os.path.abspath(where_dir))))
    at = {} if store_mode == "embedded" else endpoint(where_dir, where_dir)
    if at and (not at["socket"] or bd_version == "1.3"):
        del at["socket"]  # bd 1.3 names no socket
    name = os.environ.get("BEADS_DOLT_SERVER_DATABASE") or own_database(where_dir)
    emit({"backend": "dolt", "database": name, "embedded": store_mode == "embedded", **at})
    sys.exit(0)

# Every other command opens the database that was named, where its mode has one.
if use_global:
    if store_mode != "shared":
        refuse("--global requires shared-server mode")
    database = "beads_global"
elif database and store_mode != "proxied":
    refuse("--database (or a --db value naming a database) is only supported in proxied-server mode")
elif not database:
    database = os.environ.get("BEADS_DOLT_SERVER_DATABASE", "")
    if store_mode == "embedded" and database.lower() not in ("", own_database(where_dir)):
        refuse(f"failed to open database: database not found: {database}")
if database.lower() not in ("", own_database(where_dir)):
    state_path = os.path.join(os.path.dirname(state_path), f"bd-state-{database}.json")

# A migration's freeze stops every command that is not on bd's list of reads,
# and sql is not on it.
writes = cmd in ("close", "update", "create", "comment", "duplicate", "supersede") or args[:2] == ["comments", "add"]
if os.environ.get("BD_TEST_FROZEN") and (writes or cmd == "sql"):
    sys.stderr.write(f"ERROR: workspace is frozen for migration. bd {cmd} is blocked by the freeze marker\n")
    sys.exit(14)

if cmd == "sql":
    fail_if("sql")
    if store_mode == "embedded":
        refuse("'bd sql' is not yet supported in embedded mode")
    if args[1:] != ["SELECT DATABASE() AS name"]:
        refuse(f"the stand-in knows no such query: {args[1:]}")
    emit([{"name": database or own_database(where_dir)}])
    sys.exit(0)

st = load()
if readonly and writes:
    sys.stderr.write(f"Error: operation '{cmd}' is not allowed in read-only mode\n")
    sys.exit(1)

def resolve(bid):
    if bid in st["beads"]:
        return bid
    found = [k for k in st["beads"] if bid in k]
    return found[0] if len(found) == 1 else bid

# The state of the database that a client reaches for the store in d. A server that
# the client's environment names in place of the store's own can have another
# database of that name: bd-state-at-HOST.json, or -at- and the name of its socket.
def state_at(d):
    server = {} if store_mode == "embedded" else endpoint(d, where_dir)
    socket = "" if not server or os.environ.get("BD_TEST_DEAD_SOCKET") else server["socket"]  # bd then goes to the host
    at = os.path.basename(socket) or server["host"] if server else ""
    if server and not socket and server["port"] == 3308:
        at = "shared-server"
    there = os.path.join(d, f"bd-state-at-{at}.json")
    return there if at and os.path.exists(there) else os.path.join(d, "bd-state.json")

# A ticket the opened store does not have is looked for in the store its prefix
# is routed to (.beads/routes.jsonl): bd 1.4 takes the route with the longest
# prefix, bd 1.3 the one up to the ID's first dash, and both the first of two for
# one prefix. A proxied store follows no routes, and list none on any store. The
# stand-in follows one for a command's first ticket, so a command on tickets of two
# stores is not one it can play.
def follow_route(bid):
    global st, state_path
    routes_path = os.path.join(where_dir, "routes.jsonl")
    if store_mode == "proxied" or resolve(bid) in st["beads"] or not os.path.exists(routes_path):
        return
    with open(routes_path, encoding="utf-8") as f:
        routes = [route for route in map(read_route, f) if route]
    routes = [r for r in routes if r["prefix"].endswith("-") and bid.startswith(r["prefix"])]
    if bd_version == "1.3":
        routes = [r for r in routes if r["prefix"] == bid.split("-")[0] + "-"]
    route = max(routes, key=lambda r: len(r["prefix"]), default={"path": "."})
    if route["path"] == ".":
        return
    target = redirected(os.path.normpath(os.path.dirname(os.path.abspath(where_dir)) + "/" + route["path"] + "/.beads"))
    local, state_path = state_path, state_at(target)
    if os.path.exists(state_path) and bid in load()["beads"]:
        st = load()
        if os.environ.get("BD_DEBUG_ROUTING"):
            sys.stderr.write(os.environ.get("BD_TEST_ROUTING_SAYS", ""))
        if "route" not in failing:
            say_routing(f"Resolved {bid} via prefix route to {printed(route['path'])} (database: {own_database(target)})")
    else:
        state_path = local

# bd 1.4 quotes and escapes a value that a terminal would act on, bd 1.3 does not. In the
# line on a redirect neither does.
def printed(value):
    if bd_version == "1.3" or value.isprintable():
        return value
    return '"' + value.encode("unicode_escape").decode().replace('"', "\\x22") + '"'

def read_route(line):
    try:
        return json.loads(line)
    except ValueError:
        return None  # bd skips a line it cannot read

if cmd in ("show", "comments", "comment", "update", "close", "duplicate", "supersede"):
    for a in args[2:] if args[:2] == ["comments", "add"] else args[1:]:
        if not a.startswith("-"):
            follow_route(a)
            break

def open_children(bid):
    parent = st["beads"][bid].get("parent")
    return [k for k, r in st["beads"].items() if r.get("parent") == bid and r["status"] != "closed" and k != parent]

def live_blockers(bid):
    return [b for b in st["beads"][bid].get("blocked_by") or [] if st["beads"].get(b, {}).get("status", "closed") != "closed"]

# What bd's close policy says of a ticket, "" for nothing.
def close_refusal(bid):
    children, blockers = open_children(bid), live_blockers(bid)
    if children:
        return f"cannot close {bid}: {len(children)} open child issue(s); close children first or use --force to override"
    if blockers:
        return f"cannot close blocked issue: {bid} is blocked by [{' '.join(blockers)}] (use --force to override)"
    return ""

if cmd == "blocked":
    fail_if("blocked")
    out = []
    for bid, rec in st["beads"].items():
        by = live_blockers(bid)
        if not by and rec.get("parent") in st["beads"] and live_blockers(rec["parent"]):
            by = [rec["parent"]]  # blocked through its parent, which stops no close
        if by and rec["status"] != "closed":
            out.append({**rec, "blocked_by": by, "blocked_by_count": len(by)})
    print(json.dumps(out))
    sys.exit(0)

if cmd == "show":
    fail_if("show")
    ids = [a for a in args[1:] if not a.startswith("-")]
    out = []
    for bid in ids:
        if bid not in st["beads"] and len([k for k in st["beads"] if bid in k]) > 1:
            sys.stderr.write(f"Error: resolving ID {bid}: ambiguous issue ID\n")
            sys.exit(1)
        rec = st["beads"].get(resolve(bid))
        if rec is None:
            sys.stderr.write(f"issue {bid} not found\n")
            sys.exit(1)
        if rec.get("blocked_by"):
            rec = {**rec, "dependencies": [{**st["beads"].get(b, {}), "id": b, "dependency_type": "blocks"} for b in rec["blocked_by"]]}
        out.append(rec)
    if json_out:
        print(json.dumps(out))
    else:
        print(f"bd:{' '.join(raw_args)}")
    sys.exit(0)

if cmd == "query":
    print("[]")
    sys.exit(0)

if cmd == "list":
    want_label = ""
    want_assignee = ""
    want_status = ""
    want_type = ""
    want_ids = []
    include_all = False
    meta_filters = {}
    j = 1
    while j < len(args):
        a = args[j]
        if a.startswith("--label="):
            want_label = a.split("=", 1)[1]
        elif a == "--label" and j + 1 < len(args):
            want_label = args[j + 1]; j += 1
        elif a.startswith("--assignee="):
            want_assignee = a.split("=", 1)[1]
        elif a == "--assignee" and j + 1 < len(args):
            want_assignee = args[j + 1]; j += 1
        elif a.startswith("--status="):
            want_status = a.split("=", 1)[1]
        elif a == "--status" and j + 1 < len(args):
            want_status = args[j + 1]; j += 1
        elif a.startswith("--type="):
            want_type = a.split("=", 1)[1]
        elif a == "--type" and j + 1 < len(args):
            want_type = args[j + 1]; j += 1
        elif a == "--all":
            include_all = True
        elif a.startswith("--metadata-field="):
            k, _, v = a.split("=", 1)[1].partition("=")
            meta_filters[k] = v
        elif a == "--metadata-field" and j + 1 < len(args):
            k, _, v = args[j + 1].partition("=")
            meta_filters[k] = v
            j += 1
            if k == "mail.dedup_key" or k.endswith("dedup_key"):
                fail_if("mail-lookup")
        elif a == "--id" and j + 1 < len(args):
            fail_if("list-ids")
            fail_if("list-ids in " + os.path.basename(os.path.dirname(os.path.abspath(where_dir))))
            want_ids = args[j + 1].split(","); j += 1
        elif a in ("--limit", "--parent", "--created-before") and j + 1 < len(args):
            if a == "--parent":
                fail_if("list-steps")
            j += 1
        j += 1
    if "gc:session" in raw_args or "--type=session" in raw_args or want_type == "session" or want_label == "gc:session":
        fail_if("session-list")
    # directory.labels of bd's config: a list below a directory that is named there
    # shows only what has its label, unless the command asks for one. It hides a
    # ticket from a list by ID too.
    dir_labels = [] if want_label else [label for below, label in json.loads(os.environ.get("BD_DIRECTORY_LABELS") or "{}").items() if "/" + below in os.getcwd()]
    res = []
    for bid in sorted(st["beads"].keys()):
        rec = st["beads"][bid]
        if not include_all and want_status == "" and rec.get("status") == "closed":
            continue
        if want_ids and bid not in want_ids:
            continue
        if want_status and rec.get("status") != want_status:
            continue
        if want_type and rec.get("issue_type") != want_type:
            continue
        if want_assignee and rec.get("assignee", "") != want_assignee:
            continue
        if want_label and want_label not in (rec.get("labels") or []):
            continue
        if dir_labels and not set(dir_labels) & set(rec.get("labels") or []):
            continue
        rmeta = rec.get("metadata") or {}
        if any(rmeta.get(k) != v for k, v in meta_filters.items()):
            continue
        res.append(rec)
    print(json.dumps(res))
    sys.exit(0)

if cmd == "create":
    title = ""
    typ = "task"
    desc = ""
    assignee = ""
    labels = []
    meta = {}
    explicit_id = ""
    j = 1
    while j < len(args):
        a = args[j]
        if a in ("-t", "--type") and j + 1 < len(args):
            typ = args[j + 1]; j += 1
        elif a in ("-d", "--description") and j + 1 < len(args):
            desc = args[j + 1]; j += 1
        elif a in ("-a", "--assignee") and j + 1 < len(args):
            assignee = args[j + 1]; j += 1
        elif a in ("-l", "--labels", "--label") and j + 1 < len(args):
            labels.extend([x for x in args[j + 1].split(",") if x]); j += 1
        elif a == "--metadata" and j + 1 < len(args):
            meta.update(json.loads(args[j + 1])); j += 1
        elif a == "--id" and j + 1 < len(args):
            explicit_id = args[j + 1]; j += 1
        elif a in ("--priority", "--deps", "--parent", "--defer") and j + 1 < len(args):
            j += 1
        elif a.startswith("-"):
            pass
        elif title == "":
            title = a
        j += 1
    if typ == "message":
        fail_if("mail-create")
    bid = explicit_id
    if not bid:
        st["next_id"] += 1
        bid = f"gc-{st['next_id']}"
    rec = {
        "id": bid,
        "title": title,
        "status": "open",
        "issue_type": typ,
        "created_at": "2026-12-10T04:00:00Z",
        "updated_at": "2026-12-10T04:00:00Z",
        "assignee": assignee,
        "from": meta.get("from", ""),
        "description": desc,
        "labels": labels,
        "metadata": meta,
    }
    st["beads"][bid] = rec
    save(st)
    if json_out:
        print(json.dumps(rec))
    else:
        print(f"Created {bid}")
    sys.exit(0)

if cmd == "update":
    ids = []
    status = None
    assignee = None
    set_meta = {}
    unset_meta = []
    add_labels = []
    claim = False
    force = False
    guards = {}
    j = 1
    while j < len(args):
        a = args[j]
        if a == "--claim":
            claim = True
        elif a in ("--force", "-f"):
            force = True
        elif a in ("--if-status", "--if-assignee") and j + 1 < len(args):
            guards[a[5:]] = args[j + 1]; j += 1
        elif a.startswith(("--if-status=", "--if-assignee=", "--if-revision=")):
            guards[a[5:].split("=", 1)[0]] = a.split("=", 1)[1]
        elif a in ("--status", "-s") and j + 1 < len(args):
            status = args[j + 1]; j += 1
        elif a.startswith("--status="):
            status = a.split("=", 1)[1]
        elif a.startswith("-s="):
            status = a.split("=", 1)[1]
        elif a in ("--assignee", "-a") and j + 1 < len(args):
            assignee = args[j + 1]; j += 1
        elif a == "--set-metadata" and j + 1 < len(args):
            k, _, v = args[j + 1].partition("=")
            set_meta[k] = v; j += 1
        elif a.startswith("--set-metadata="):
            k, _, v = a.split("=", 1)[1].partition("=")
            set_meta[k] = v
        elif a == "--unset-metadata" and j + 1 < len(args):
            unset_meta.append(args[j + 1]); j += 1
        elif a == "--metadata" and j + 1 < len(args):
            set_meta.update(json.loads(args[j + 1])); j += 1
        elif a == "--add-label" and j + 1 < len(args):
            add_labels.append(args[j + 1]); j += 1
        elif a in ("--title", "--description", "--type", "--priority", "--parent", "--remove-label") and j + 1 < len(args):
            j += 1
        elif a.startswith("-"):
            pass
        else:
            ids.append(a)
        j += 1
    updated = []
    for bid in ids:
        rec = st["beads"].get(bid)
        if rec is None:
            sys.stderr.write(f"issue {bid} not found\n")
            sys.exit(1)
        if any(k.startswith("gc.comments_shown") for k in set_meta):
            fail_if("record-shown")
        stale = [k for k, v in guards.items() if str(rec.get(k, "")) != v]
        if stale:
            sys.stderr.write(json.dumps({"error": "1 of 1 issues failed to update", "failed": [{"id": bid, "guard_mismatch": True}]}) + "\n")
            sys.exit(13)
        if status == "closed" and rec["status"] != "closed" and not force and close_refusal(bid):
            sys.stderr.write(f"Error updating {bid}: {close_refusal(bid)}\n")
            sys.exit(1)
        if claim:
            rec["assignee"] = os.environ.get("BEADS_ACTOR", "")
            rec["status"] = "in_progress"
        if status is not None:
            rec["status"] = status
        if assignee is not None:
            rec["assignee"] = assignee
        meta = rec.setdefault("metadata", {})
        meta.update(set_meta)
        for k in unset_meta:
            meta.pop(k, None)
        lbls = rec.setdefault("labels", [])
        for l in add_labels:
            if l not in lbls:
                lbls.append(l)
        updated.append(rec)
    save(st)
    if json_out:
        print(json.dumps(updated[0] if len(updated) == 1 else updated))
    else:
        print(f"bd:{' '.join(raw_args)}")
    sys.exit(0)

if cmd in ("duplicate", "supersede"):
    args = [cmd, args[1], "--force"]  # they close without the close policy
    cmd = "close"

if cmd == "close":
    ids = []
    reason = False
    reasons = []
    given = set()
    j = 1
    while j < len(args):
        a = args[j]
        if a in ("--reason", "-r", "--session", "-m", "--message", "--comment", "--resolution", "--reason-file", "--if-revision") and j + 1 < len(args):
            if a in ("--reason", "-r"):
                reasons.append(args[j + 1])
            reason = reason or a not in ("--session", "--if-revision")
            given.add(a)
            j += 1
        elif a.startswith("-"):
            given.add(a.split("=", 1)[0] if a.split("=", 1)[-1] != "false" else "")
        else:
            ids.append(a)
        j += 1
    if not ids:
        if os.environ.get("BD_LAST_TOUCHED_FALLBACK", "") != "1" or not st.get("last_touched"):
            sys.stderr.write("Error: no issue ID provided\n")
            sys.exit(1)
        ids = [st["last_touched"]]
    if args[0] == "done" and not reason and len(ids) > 1:
        ids = ids[:-1]
    if len(reasons) > 1 and len(reasons) != len(ids):
        refuse(f"got {len(reasons)} close reasons for {len(ids)} issue IDs; provide exactly one shared reason or one reason per issue")
    if "--reason-file" in given and given & {"--reason", "-r", "-m", "--message", "--comment", "--resolution"}:
        refuse("cannot specify both --reason-file and --reason/--resolution/--message/--comment")
    if "--if-revision" in given and len(ids) > 1:
        refuse(f"--if-revision guards one issue only; {len(ids)} ids were given")
    if "--if-revision" in given and given & {"--continue", "--suggest-next", "--claim-next"}:
        refuse("--if-revision does not support --continue, --suggest-next, or --claim-next")
    for flag in ("--continue", "--suggest-next"):
        if flag in given and len(ids) > 1:
            refuse(f"{flag} only works when closing a single issue")
    ids = [resolve(bid) for bid in ids]
    forced, failed = bool(given & {"--force", "-f"}), 0
    actor = actor_flag or os.environ.get("BEADS_ACTOR", "")
    for bid in ids:
        rec = st["beads"].get(bid)
        if rec is None:
            continue
        refusal = "" if forced or rec["status"] == "closed" else close_refusal(bid)
        if not forced and rec.get("pinned"):
            refusal = f"cannot close {bid}: issue is pinned"
        # Many tests close under a name that is nobody's, so bd's rule on the
        # assignee is one a test asks for.
        if os.environ.get("BD_TEST_ASSIGNEE_RULE") and not forced and rec.get("assignee", "") not in ("", actor):
            refusal = f'cannot close {bid}: assignee is "{rec["assignee"]}", actor is "{actor}"; reclaim or use --force to override'
        if refusal:
            sys.stderr.write(refusal + "\n")
            failed += 1
            continue
        rec["status"] = "closed"
    if args[0] in ("close", "done"):
        # Both bd routes close the root of a molecule in the same transaction as
        # its last step (issueops.CloseRequest.AutoCloseMolecule).
        def steps_closed(pid):
            return all(r["status"] == "closed" and steps_closed(k) for k, r in st["beads"].items() if r.get("parent") == pid)
        for bid in ids:
            top, seen = st["beads"].get(bid), []
            while top and top.get("parent") in st["beads"] and top["id"] not in seen:
                seen.append(top["id"])
                top = st["beads"][top["parent"]]
            if top is None or top["id"] in seen or top["status"] == "closed":
                continue
            epic, template = top["issue_type"] == "epic", "template" in (top.get("labels") or [])
            by_itself = top["issue_type"] == "molecule" or (epic and template) or (top.get("ephemeral") and (epic or template))
            if by_itself and steps_closed(top["id"]) and not live_blockers(top["id"]) and not top.get("pinned"):
                top["status"] = "closed"
    save(st)
    if failed:
        sys.exit(1)
    if json_out:
        print(json.dumps([st["beads"][bid] for bid in ids if bid in st["beads"]]))
    else:
        print(f"bd:{' '.join(raw_args)}")
    sys.exit(0)

if cmd == "comment":
    args = ["comments", "add"] + args[1:]
    cmd = "comments"

if cmd == "comments":
    if len(args) >= 2 and args[1] == "add":
        author = actor_flag or os.environ.get("BEADS_ACTOR", "") or "human"
        file_path = ""
        pos = []
        j = 2
        while j < len(args):
            a = args[j]
            if a in ("-a", "--author") and j + 1 < len(args):
                author = args[j + 1]; j += 1
            elif a.startswith("--author="):
                author = a.split("=", 1)[1]
            elif a in ("-f", "--file") and j + 1 < len(args):
                file_path = args[j + 1]; j += 1
            elif a.startswith("--file="):
                file_path = a.split("=", 1)[1]
            elif a.startswith("-"):
                pass
            else:
                pos.append(a)
            j += 1
        if not pos:
            sys.stderr.write("missing issue id\n")
            sys.exit(1)
        bid = resolve(pos[0])
        if file_path:
            with open(file_path, "r", encoding="utf-8") as cf:
                text = cf.read()
        else:
            text = " ".join(pos[1:])
        clist = st["comments"].setdefault(bid, [])
        cid = f"c-{bid}-{len(clist) + 1}"
        clist.append({
            "id": cid,
            "issue_id": bid,
            "author": author,
            "text": text,
            "created_at": f"2026-12-10T03:{40 + len(clist):02d}:00Z",
        })
        saved = clist[-1]
        beside = os.environ.get("BD_TEST_COMMENT_BESIDE", "")
        if beside and not any(c["id"] == json.loads(beside)["id"] for c in clist):
            clist.append(json.loads(beside))  # another add that lands before anybody reads
        save(st)
        if json_out:
            print(json.dumps({"schema_version": 1, **saved}))
        else:
            print(f"bd:{' '.join(raw_args)}")
        sys.exit(0)
    fail_if("read-comments")
    ids = [a for a in args[1:] if not a.startswith("-")]
    bid = resolve(ids[0]) if ids else ""
    if bid not in st["beads"]:
        sys.stderr.write(f"issue {bid} not found\n")
        sys.exit(1)
    clist = st["comments"].get(bid, [])
    if json_out:
        print(json.dumps(clist))
    else:
        for c in clist:
            print(f"[{c['author']}] {c['text']}")
    sys.exit(0)

print(f"bd:{' '.join(raw_args)}")
`

func TestCommentNoticeOnClaimedTicket(t *testing.T) {
	t.Run("one_notice_per_comment_by_non_holder_with_notify_and_event", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
				"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
				"t-1":           makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
			},
		})
		t.Setenv("GC_SESSION_ID", "sess-reviewer")
		t.Setenv("BEADS_ACTOR", "reviewer")

		var stdout, stderr bytes.Buffer
		code := doBd([]string{"comments", "add", "t-1", "please check retry path\nsecond detail line"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("first comment exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		msgs := env.messageBeads(t)
		if len(msgs) != 1 {
			t.Fatalf("notice mail count after 1st comment = %d, want 1; msgs=%+v", len(msgs), msgs)
		}
		m1 := msgs[0]
		if m1.Assignee != "sess-worker" || m1.Metadata["mail.to_display"] != "worker" {
			t.Errorf("notice To = %q shown as %q, want sess-worker shown as worker", m1.Assignee, m1.Metadata["mail.to_display"])
		}
		if m1.From != "reviewer" {
			t.Errorf("notice From = %q, want reviewer", m1.From)
		}
		wantSub1 := "COMMENT on t-1 (1 of 1): please check retry path"
		if m1.Title != wantSub1 {
			t.Errorf("notice Subject = %q, want %q", m1.Title, wantSub1)
		}
		if m1.Description != "please check retry path\nsecond detail line" {
			t.Errorf("notice Body = %q, want full comment text", m1.Description)
		}
		if m1.Metadata["mail.notify"] != "true" {
			t.Errorf("notice mail.notify = %q, want true", m1.Metadata["mail.notify"])
		}
		if m1.Metadata["mail.reader_ticket"] != "t-1" {
			t.Errorf("notice mail.reader_ticket = %q, want t-1", m1.Metadata["mail.reader_ticket"])
		}
		if m1.Metadata["mail.reader_session"] != "sess-worker" {
			t.Errorf("notice mail.reader_session = %q, want sess-worker", m1.Metadata["mail.reader_session"])
		}
		evts := env.eventsOfType(t, events.BeadCommented)
		if len(evts) != 1 || evts[0].Subject != "t-1" {
			t.Errorf("bead.commented events = %+v, want 1 for t-1", evts)
		}
		if sentEvts := env.eventsOfType(t, events.MailSent); len(sentEvts) != 1 || sentEvts[0].Message != "worker" || !strings.Contains(string(sentEvts[0].Payload), `"to":"worker"`) {
			t.Errorf("mail.sent events = %+v, want 1, to worker by name", sentEvts)
		}

		// Second comment produces a second notice (2 of 2).
		stdout.Reset()
		stderr.Reset()
		code = doBd([]string{"comments", "add", "t-1", "also update docs"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("second comment exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		msgs = env.messageBeads(t)
		if len(msgs) != 2 {
			t.Fatalf("notice mail count after 2nd comment = %d, want 2", len(msgs))
		}
		foundSecond := false
		for _, m := range msgs {
			if m.Title == "COMMENT on t-1 (2 of 2): also update docs" {
				foundSecond = true
			}
		}
		if !foundSecond {
			t.Errorf("missing second notice with subject 'COMMENT on t-1 (2 of 2): also update docs'; msgs=%+v", msgs)
		}
		if evts := env.eventsOfType(t, "bead.commented"); len(evts) != 2 {
			t.Errorf("bead.commented event count = %d, want 2", len(evts))
		}
	})

	t.Run("no_notice_for_holder_own_comment_judged_by_GC_SESSION_ID_over_BEADS_ACTOR", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-self"),
				"t-self":      makeFakeWorkRecord("t-self", "in_progress", "worker", "sess-worker"),
			},
		})
		// Holder runs with BEADS_ACTOR set to someone else: GC_SESSION_ID still identifies the holder.
		t.Setenv("GC_SESSION_ID", "sess-worker")
		t.Setenv("BEADS_ACTOR", "someone-else")

		var stdout, stderr bytes.Buffer
		code := doBd([]string{"comments", "add", "t-self", "progress note from holder"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("holder comment exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if msgs := env.messageBeads(t); len(msgs) != 0 {
			t.Fatalf("holder's own comment sent %d notice(s), want 0; msgs=%+v", len(msgs), msgs)
		}
		if evts := env.eventsOfType(t, "bead.commented"); len(evts) != 0 {
			t.Fatalf("holder's own comment emitted %d bead.commented event(s), want 0", len(evts))
		}
		// Holder's own comment must not trip its own close guard.
		stdout.Reset()
		stderr.Reset()
		if closeCode := doBd([]string{"close", "t-self"}, &stdout, &stderr); closeCode != 0 {
			t.Fatalf("holder close after own comment exit = %d, want 0; stderr=%q", closeCode, stderr.String())
		}
	})

	t.Run("notice_sent_when_non_holder_spoofs_holder_BEADS_ACTOR", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-spoof"),
				"sess-other":  makeFakeSessionRecord("sess-other", "reviewer", "reviewer", "active", ""),
				"t-spoof":     makeFakeWorkRecord("t-spoof", "in_progress", "worker", "sess-worker"),
			},
		})
		// Different session, even though BEADS_ACTOR matches the holder's name.
		t.Setenv("GC_SESSION_ID", "sess-other")
		t.Setenv("BEADS_ACTOR", "worker")

		var stdout, stderr bytes.Buffer
		code := doBd([]string{"comments", "add", "t-spoof", "ruling from another session"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("non-holder comment exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if msgs := env.messageBeads(t); len(msgs) != 1 {
			t.Fatalf("non-holder comment with holder BEADS_ACTOR sent %d notice(s), want 1", len(msgs))
		}
	})

	t.Run("no_notice_for_unheld_ticket", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-dead":     makeFakeSessionRecord("sess-dead", "worker", "worker", "closed", "t-dead-holder"),
				"t-open":        makeFakeWorkRecord("t-open", "open", "", ""),
				"t-dead-holder": makeFakeWorkRecord("t-dead-holder", "in_progress", "worker", "sess-dead"),
			},
		})
		t.Setenv("GC_SESSION_ID", "sess-reviewer")
		t.Setenv("BEADS_ACTOR", "reviewer")

		for _, id := range []string{"t-open", "t-dead-holder"} {
			var stdout, stderr bytes.Buffer
			code := doBd([]string{"comments", "add", id, "pre-claim note"}, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("comment on %s exit = %d, want 0; stderr=%q", id, code, stderr.String())
			}
		}
		if msgs := env.messageBeads(t); len(msgs) != 0 {
			t.Fatalf("unheld tickets sent %d notice(s), want 0; msgs=%+v", len(msgs), msgs)
		}
		if evts := env.eventsOfType(t, "bead.commented"); len(evts) != 0 {
			t.Fatalf("unheld tickets emitted %d bead.commented event(s), want 0", len(evts))
		}
	})

	t.Run("notify_invoked_and_safe_to_run_twice", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-idem"),
				"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
				"t-idem":        makeFakeWorkRecord("t-idem", "in_progress", "worker", "sess-worker"),
			},
		})

		t.Setenv("GC_SESSION_ID", "sess-reviewer")
		t.Setenv("BEADS_ACTOR", "reviewer")

		var stdout, stderr bytes.Buffer
		if code := doBd([]string{"comments", "add", "t-idem", "safe to replay"}, &stdout, &stderr); code != 0 {
			t.Fatalf("comment add exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if len(env.notifyCalls) != 1 || env.notifyCalls[0].sender != "reviewer" || env.notifyCalls[0].recipient != "worker" {
			t.Fatalf("notify calls after first run = %+v, want 1 call (reviewer -> worker)", env.notifyCalls)
		}
		msgs := env.messageBeads(t)
		if len(msgs) != 1 {
			t.Fatalf("message count after first run = %d, want 1", len(msgs))
		}
		attempts := parseMailAttempts(msgs[0].Metadata[mailAttemptsMetadataKey])
		if len(attempts) != 1 || attempts[0].How != "notify" || attempts[0].Session != "sess-worker" {
			t.Fatalf("mail.attempts = %+v, want 1 notify attempt for sess-worker", attempts)
		}

		replayCommentNotice(t, env, "t-idem", "sess-reviewer")
		replayCommentNotice(t, env, "t-idem", "sess-reviewer")

		if got := len(env.messageBeads(t)); got != 1 {
			t.Fatalf("message count after double replay = %d, want 1", got)
		}
		if len(env.notifyCalls) != 1 {
			t.Fatalf("notify call count after double replay = %d, want 1", len(env.notifyCalls))
		}
		if got := len(env.eventsOfType(t, events.BeadCommented)); got != 1 {
			t.Fatalf("bead.commented event count after double replay = %d, want 1", got)
		}
	})

	t.Run("file_backed_comment_via_dash_f", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-file"),
				"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
				"t-file":        makeFakeWorkRecord("t-file", "in_progress", "worker", "sess-worker"),
			},
		})
		notePath := filepath.Join(t.TempDir(), "comment.txt")
		if err := os.WriteFile(notePath, []byte("from file first line\nfrom file second line\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GC_SESSION_ID", "sess-reviewer")
		t.Setenv("BEADS_ACTOR", "reviewer")

		var stdout, stderr bytes.Buffer
		if code := doBd([]string{"comments", "add", "t-file", "-f", notePath}, &stdout, &stderr); code != 0 {
			t.Fatalf("file comment add exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		msgs := env.messageBeads(t)
		if len(msgs) != 1 {
			t.Fatalf("file comment message count = %d, want 1", len(msgs))
		}
		if want := "COMMENT on t-file (1 of 1): from file first line"; msgs[0].Title != want {
			t.Errorf("file comment subject = %q, want %q", msgs[0].Title, want)
		}
		if !strings.Contains(msgs[0].Description, "from file second line") {
			t.Errorf("file comment body = %q, want second line", msgs[0].Description)
		}
	})

	t.Run("numeric_and_string_comment_ids_decode", func(t *testing.T) {
		raw := []byte(`[{"id":42,"issue_id":"t-1","author":"reviewer","text":"num id","created_at":"2026-12-10T04:00:00Z"},{"id":"uuid-99","issue_id":"t-1","author":"reviewer","text":"str id","created_at":"2026-12-10T04:01:00Z"}]`)
		var recs []bdComment
		if err := json.Unmarshal(raw, &recs); err != nil {
			t.Fatalf("json.Unmarshal mixed id types: %v", err)
		}
		if len(recs) != 2 || string(recs[0].ID) != "42" || string(recs[1].ID) != "uuid-99" {
			t.Fatalf("decoded recs = %+v, want ids 42 and uuid-99", recs)
		}
	})
}

func TestCommentCloseGuard(t *testing.T) {
	t.Run("first_close_refused_with_comments_printed_and_second_allowed", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-g1"),
				"t-g1":        makeFakeWorkRecord("t-g1", "in_progress", "worker", "sess-worker"),
			},
			Comments: map[string][]testFakeComment{
				"t-g1": {
					{ID: "c-1", IssueID: "t-g1", Author: "coordinator", Text: "hold the merge until check passes", CreatedAt: "2026-12-10T03:41:00Z"},
					{ID: "c-2", IssueID: "t-g1", Author: "reviewer", Text: "retarget base branch first", CreatedAt: "2026-12-10T03:50:00Z"},
				},
			},
		})
		t.Setenv("GC_SESSION_ID", "sess-worker")
		t.Setenv("BEADS_ACTOR", "worker")

		// First close: refused, comments printed, gc.comments_shown set to 2.
		var stdout, stderr bytes.Buffer
		code := doBd([]string{"close", "t-g1"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("first close exit = 0, want non-zero refusal; stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		errOut := stderr.String()
		for _, want := range []string{
			"not closed: 2 comments on t-g1 you have not been shown",
			"03:41Z",
			"03:50Z",
			"hold the merge until check passes",
			"retarget base branch first",
		} {
			if !strings.Contains(errOut, want) {
				t.Errorf("first close stderr missing %q:\n%s", want, errOut)
			}
		}
		st := env.loadState(t)
		if st.Beads["t-g1"].Status != "in_progress" {
			t.Fatalf("ticket status after refused close = %q, want in_progress", st.Beads["t-g1"].Status)
		}
		if got := st.Beads["t-g1"].Metadata["gc.comments_shown"]; !strings.Contains(got, "sess-worker") || !strings.Contains(got, "c-1") || !strings.Contains(got, "c-2") {
			t.Fatalf("gc.comments_shown after refusal = %q, want both comments, shown to sess-worker", got)
		}

		// Second close: passes because comments were shown.
		stdout.Reset()
		stderr.Reset()
		code = doBd([]string{"close", "t-g1"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("second close exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got := env.loadState(t).Beads["t-g1"].Status; got != "closed" {
			t.Fatalf("ticket status after second close = %q, want closed", got)
		}
	})

	t.Run("update_status_closed_caught_the_same", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-upd"),
				"t-upd":       makeFakeWorkRecord("t-upd", "in_progress", "worker", "sess-worker"),
			},
			Comments: map[string][]testFakeComment{
				"t-upd": {
					{ID: "c-u1", IssueID: "t-upd", Author: "coordinator", Text: "check the atomic close ruling", CreatedAt: "2026-12-10T04:12:00Z"},
				},
			},
		})
		t.Setenv("GC_SESSION_ID", "sess-worker")
		t.Setenv("BEADS_ACTOR", "worker")

		var stdout, stderr bytes.Buffer
		code := doBd([]string{"update", "t-upd", "--status=closed"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("first update --status=closed exit = 0, want refusal; stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "check the atomic close ruling") {
			t.Errorf("refusal stderr missing comment text:\n%s", stderr.String())
		}
		if got := env.loadState(t).Beads["t-upd"].Status; got != "in_progress" {
			t.Fatalf("ticket status after refused update = %q, want in_progress", got)
		}

		stdout.Reset()
		stderr.Reset()
		code = doBd([]string{"update", "t-upd", "--status=closed"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("second update --status=closed exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got := env.loadState(t).Beads["t-upd"].Status; got != "closed" {
			t.Fatalf("ticket status after second update = %q, want closed", got)
		}
	})

	t.Run("coordinator_close_forced_close_and_unheld_close_pass", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":      makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-other-close"),
				"sess-coordinator": makeFakeSessionRecord("sess-coordinator", "coordinator", "coordinator", "active", ""),
				"t-other-close":    makeFakeWorkRecord("t-other-close", "in_progress", "worker", "sess-worker"),
				"t-forced":         makeFakeWorkRecord("t-forced", "in_progress", "worker", "sess-worker"),
				"t-forced-upd":     makeFakeWorkRecord("t-forced-upd", "in_progress", "worker", "sess-worker"),
				"t-unheld":         makeFakeWorkRecord("t-unheld", "open", "", ""),
			},
			Comments: map[string][]testFakeComment{
				"t-other-close": {{ID: "c1", IssueID: "t-other-close", Author: "reviewer", Text: "unseen", CreatedAt: "2026-12-10T04:01:00Z"}},
				"t-forced":      {{ID: "c2", IssueID: "t-forced", Author: "reviewer", Text: "unseen", CreatedAt: "2026-12-10T04:02:00Z"}},
				"t-forced-upd":  {{ID: "c3", IssueID: "t-forced-upd", Author: "reviewer", Text: "unseen", CreatedAt: "2026-12-10T04:03:00Z"}},
				"t-unheld":      {{ID: "c4", IssueID: "t-unheld", Author: "reviewer", Text: "unseen", CreatedAt: "2026-12-10T04:04:00Z"}},
			},
		})

		// Non-holder (coordinator/mayor) close passes immediately.
		t.Setenv("GC_SESSION_ID", "sess-coordinator")
		var stdout, stderr bytes.Buffer
		if code := doBd([]string{"close", "t-other-close"}, &stdout, &stderr); code != 0 {
			t.Fatalf("non-holder close exit = %d, want 0; stderr=%q", code, stderr.String())
		}

		// Forced close by holder passes immediately (--force on close and update).
		t.Setenv("GC_SESSION_ID", "sess-worker")
		stdout.Reset()
		stderr.Reset()
		if code := doBd([]string{"close", "--force", "t-forced"}, &stdout, &stderr); code != 0 {
			t.Fatalf("forced close exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := doBd([]string{"update", "t-forced-upd", "--status=closed", "--force"}, &stdout, &stderr); code != 0 {
			t.Fatalf("forced update --status=closed exit = %d, want 0; stderr=%q", code, stderr.String())
		}

		// Unheld ticket close passes immediately.
		stdout.Reset()
		stderr.Reset()
		if code := doBd([]string{"close", "t-unheld"}, &stdout, &stderr); code != 0 {
			t.Fatalf("unheld close exit = %d, want 0; stderr=%q", code, stderr.String())
		}

		st := env.loadState(t)
		for _, id := range []string{"t-other-close", "t-forced", "t-forced-upd", "t-unheld"} {
			if st.Beads[id].Status != "closed" {
				t.Errorf("%s status = %q, want closed", id, st.Beads[id].Status)
			}
		}
	})

	t.Run("non_holder_spoofed_actor_comment_still_refuses_holder_first_close", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-spoof-close"),
				"sess-other":    makeFakeSessionRecord("sess-other", "reviewer", "reviewer", "active", ""),
				"t-spoof-close": makeFakeWorkRecord("t-spoof-close", "in_progress", "worker", "sess-worker"),
			},
		})
		// Non-holder posts comment while spoofing the holder's actor string.
		t.Setenv("GC_SESSION_ID", "sess-other")
		t.Setenv("BEADS_ACTOR", "worker")
		var stdout, stderr bytes.Buffer
		if code := doBd([]string{"comments", "add", "t-spoof-close", "stop and check base"}, &stdout, &stderr); code != 0 {
			t.Fatalf("spoofed comment add exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got := len(env.messageBeads(t)); got != 1 {
			t.Fatalf("notices after the spoofed comment = %d, want 1; state=%+v", got, env.loadState(t))
		}

		// Holder's first close must still be refused and print the comment.
		t.Setenv("GC_SESSION_ID", "sess-worker")
		t.Setenv("BEADS_ACTOR", "worker")
		stdout.Reset()
		stderr.Reset()
		if code := doBd([]string{"close", "t-spoof-close"}, &stdout, &stderr); code == 0 {
			t.Fatalf("holder first close after spoofed non-holder comment exit = 0, want refusal; stdout=%q stderr=%q state=%+v", stdout.String(), stderr.String(), env.loadState(t))
		}
		if !strings.Contains(stderr.String(), "stop and check base") {
			t.Errorf("refusal stderr missing spoofed-actor comment:\n%s", stderr.String())
		}

		// Second close passes.
		stdout.Reset()
		stderr.Reset()
		if code := doBd([]string{"close", "t-spoof-close"}, &stdout, &stderr); code != 0 {
			t.Fatalf("holder second close exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got := env.loadState(t).Beads["t-spoof-close"].Status; got != "closed" {
			t.Fatalf("t-spoof-close status after second close = %q, want closed", got)
		}
	})
}

func TestHookClaimAnswerCarriesCommentCount(t *testing.T) {
	env := setupCommentNoticeCity(t, true, testFakeBdState{
		Beads: map[string]testFakeBdRecord{
			"t-claim-2": makeFakeWorkRecord("t-claim-2", "in_progress", "worker", "sess-worker"),
			"t-claim-0": makeFakeWorkRecord("t-claim-0", "in_progress", "worker", "sess-worker"),
		},
		Comments: map[string][]testFakeComment{
			"t-claim-2": {
				{ID: "c-a", IssueID: "t-claim-2", Author: "coordinator", Text: "first pre-claim note", CreatedAt: "2026-12-10T03:01:00Z"},
				{ID: "c-b", IssueID: "t-claim-2", Author: "reviewer", Text: "second pre-claim note", CreatedAt: "2026-12-10T03:02:00Z"},
			},
		},
	})

	cfgOn := &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}}
	cfgOff := &config.City{}

	runClaim := func(t *testing.T, cfg *config.City, beadID string) map[string]any {
		t.Helper()
		var stdout, stderr bytes.Buffer
		opts := hookClaimOptions{
			Assignee:        "worker",
			SessionID:       "sess-worker",
			JSON:            true,
			Env:             os.Environ(),
			WorkspaceConfig: cfg,
		}
		ops := hookClaimOps{
			StampWorkMeta: func(_ context.Context, _ string, _ []string, _, _ string, _ map[string]string) error {
				return nil
			},
			ReadWorkMeta: func(_ context.Context, _ string, _ []string, id, _ string) (beads.Bead, error) {
				return beads.Bead{ID: id, Status: "in_progress", Assignee: "worker"}, nil
			},
			StampSessionClaim: func(_, _ string) error { return nil },
			PublishRunMap:     func(_, _ string, _ ...string) error { return nil },
		}
		res := hookClaimJSONResult{
			SchemaVersion: "1",
			OK:            true,
			Command:       "hook",
			Action:        "work",
			Reason:        "claimed",
			BeadID:        beadID,
			Assignee:      "worker",
		}
		code := writeHookClaimWorkResultForBead(res, beads.Bead{ID: beadID, Status: "in_progress", Assignee: "worker"}, opts, ops, env.cityDir, true, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("writeHookClaimWorkResultForBead(%s) exit = %d; stderr=%q", beadID, code, stderr.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("decoding claim JSON %q: %v", stdout.String(), err)
		}
		return payload
	}

	gotTwo := runClaim(t, cfgOn, "t-claim-2")
	v2, ok := gotTwo["comment_count"]
	if !ok || v2 != float64(2) {
		t.Fatalf("claim JSON for t-claim-2 comment_count = (%v, %v), want (2, true); payload=%v", v2, ok, gotTwo)
	}

	gotZero := runClaim(t, cfgOn, "t-claim-0")
	v0, ok := gotZero["comment_count"]
	if !ok || v0 != float64(0) {
		t.Fatalf("claim JSON for t-claim-0 comment_count = (%v, %v), want (0, true); payload=%v", v0, ok, gotZero)
	}

	// Switch off omits comment_count completely so bytes match base.
	gotOff := runClaim(t, cfgOff, "t-claim-2")
	if _, exists := gotOff["comment_count"]; exists {
		t.Fatalf("switch-off claim JSON unexpectedly carried comment_count: %v", gotOff)
	}
}

func TestDispatchOverdueTransitionEvents(t *testing.T) {
	cityDir := t.TempDir()
	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "overdue-ev-city"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Agents:    []config.Agent{{Name: "worker"}},
	}
	baseNow := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	created, err := store.Create(beads.Bead{
		Title:    "routed ticket",
		Type:     "task",
		Status:   "open",
		Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker", beadmeta.DispatchAtMetadataKey: baseNow.Format(time.RFC3339)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := events.NewFake()
	var stdout, stderr bytes.Buffer

	// Tick 1 at +1m: not overdue yet -> 0 dispatch.overdue events.
	opts := dispatchScanOptions{
		CityPath:     cityDir,
		Cfg:          cfg,
		Now:          baseNow.Add(1 * time.Minute),
		CityStore:    store,
		SessionStore: store,
		MailStore:    store,
		Events:       rec,
	}
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("tick 1 exit = %d; stderr=%q", code, stderr.String())
	}
	overdueEvents := func() []events.Event {
		var out []events.Event
		for _, ev := range rec.Events {
			if ev.Type == events.DispatchOverdue {
				out = append(out, ev)
			}
		}
		return out
	}
	if got := len(overdueEvents()); got != 0 {
		t.Fatalf("tick 1 dispatch.overdue count = %d, want 0", got)
	}

	// Tick 2 at +4m: transitions to overdue -> 1 event.
	opts.Now = baseNow.Add(4 * time.Minute)
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("tick 2 exit = %d; stderr=%q", code, stderr.String())
	}
	if evs := overdueEvents(); len(evs) != 1 || evs[0].Subject != created.ID || !strings.HasPrefix(evs[0].Message, "overdue:") {
		t.Fatalf("tick 2 dispatch.overdue events = %+v, want 1 overdue event for %s", evs, created.ID)
	}

	// Tick 3 at +5m: stays overdue -> still 1 event (no duplicate spam).
	opts.Now = baseNow.Add(5 * time.Minute)
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("tick 3 exit = %d; stderr=%q", code, stderr.String())
	}
	if got := len(overdueEvents()); got != 1 {
		t.Fatalf("tick 3 dispatch.overdue count = %d, want 1", got)
	}

	// Close ticket and tick 4 at +6m: transitions back to ok -> 2nd event (cleared).
	if err := store.Close(created.ID); err != nil {
		t.Fatal(err)
	}
	opts.Now = baseNow.Add(6 * time.Minute)
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("tick 4 exit = %d; stderr=%q", code, stderr.String())
	}
	if evs := overdueEvents(); len(evs) != 2 || evs[1].Subject != created.ID || !strings.HasPrefix(evs[1].Message, "cleared:") {
		t.Fatalf("tick 4 dispatch.overdue events = %+v, want 2nd cleared event for %s", evs, created.ID)
	}
}
