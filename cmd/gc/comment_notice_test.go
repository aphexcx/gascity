package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/storebinding"
)

type testFakeBdState struct {
	NextID   int                          `json:"next_id"`
	Beads    map[string]testFakeBdRecord  `json:"beads"`
	Comments map[string][]testFakeComment `json:"comments"`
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
	Description string            `json:"description,omitempty"`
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

	binDir := t.TempDir()
	stubPath := filepath.Join(binDir, "bd")
	if err := os.WriteFile(stubPath, []byte(testFakeBdPythonScript), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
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
	origNudgeFactory := commentNoticeNudgeFactory
	commentNoticeNudgeFactory = func(sender string) nudgeFunc {
		return func(recipient, messageID string) error {
			env.notifyCalls = append(env.notifyCalls, testNotifyCall{
				sender:    sender,
				recipient: recipient,
				msgID:     messageID,
			})
			return nil
		}
	}
	t.Cleanup(func() {
		commentNoticeNudgeFactory = origNudgeFactory
	})
	return env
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

def load():
    with open(state_path, "r", encoding="utf-8") as f:
        return json.load(f)

def save(st):
    tmp = state_path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(st, f, indent=2)
    os.replace(tmp, state_path)

raw_args = sys.argv[1:]
args = []
json_out = False
actor_flag = ""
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
    elif a.startswith(("--directory=", "--db=", "--database=", "--dolt-auto-commit=")):
        pass
    elif a in ("--sandbox", "--readonly", "--no-color", "--quiet", "-q", "--verbose", "-v", "--global", "--ignore-schema-skew"):
        pass
    else:
        args.append(a)
    i += 1

if not args:
    sys.exit(0)

cmd = args[0]
st = load()

if cmd == "show":
    ids = [a for a in args[1:] if not a.startswith("-")]
    out = []
    for bid in ids:
        rec = st["beads"].get(bid)
        if rec is None:
            sys.stderr.write(f"issue {bid} not found\n")
            sys.exit(1)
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
        elif a in ("--limit", "--parent", "--created-before") and j + 1 < len(args):
            j += 1
        j += 1
    res = []
    for bid in sorted(st["beads"].keys()):
        rec = st["beads"][bid]
        if not include_all and want_status == "" and rec.get("status") == "closed":
            continue
        if want_status and rec.get("status") != want_status:
            continue
        if want_type and rec.get("issue_type") != want_type:
            continue
        if want_assignee and rec.get("assignee", "") != want_assignee:
            continue
        if want_label and want_label not in (rec.get("labels") or []):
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
    j = 1
    while j < len(args):
        a = args[j]
        if a in ("--status", "-s") and j + 1 < len(args):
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

if cmd == "close":
    ids = []
    j = 1
    while j < len(args):
        a = args[j]
        if a in ("--reason", "-r", "--session") and j + 1 < len(args):
            j += 1
        elif a.startswith("-"):
            pass
        else:
            ids.append(a)
        j += 1
    for bid in ids:
        if bid in st["beads"]:
            st["beads"][bid]["status"] = "closed"
    save(st)
    if json_out:
        print(json.dumps([st["beads"][bid] for bid in ids if bid in st["beads"]]))
    else:
        print(f"bd:{' '.join(raw_args)}")
    sys.exit(0)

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
        bid = pos[0]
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
        save(st)
        print(f"bd:{' '.join(raw_args)}")
        sys.exit(0)
    ids = [a for a in args[1:] if not a.startswith("-")]
    bid = ids[0] if ids else ""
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
		if m1.Assignee != "worker" {
			t.Errorf("notice To = %q, want worker", m1.Assignee)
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
		st := env.loadState(t)
		if st.Beads["t-1"].Metadata["gc.comments_notified"] != "1" {
			t.Errorf("gc.comments_notified = %q, want 1", st.Beads["t-1"].Metadata["gc.comments_notified"])
		}
		evts := env.eventsOfType(t, events.BeadCommented)
		if len(evts) != 1 || evts[0].Subject != "t-1" {
			t.Errorf("bead.commented events = %+v, want 1 for t-1", evts)
		}
		if sentEvts := env.eventsOfType(t, events.MailSent); len(sentEvts) != 1 {
			t.Errorf("mail.sent events = %+v, want 1", sentEvts)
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
		if got := env.loadState(t).Beads["t-1"].Metadata["gc.comments_notified"]; got != "2" {
			t.Errorf("gc.comments_notified after 2nd comment = %q, want 2", got)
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

		// Replay 1: calling maybeNotifyBdCommentAdded a second time for the same saved comment is a no-op.
		cfg, err := loadCityConfig(env.cityDir)
		if err != nil {
			t.Fatalf("loadCityConfig: %v", err)
		}
		bdPath := filepath.Join(env.binDir, "bd")
		target := execStoreTarget{ScopeRoot: env.cityDir}
		maybeNotifyBdCommentAdded(0, bdPath, []string{"comments", "add", "t-idem", "safe to replay"}, cfg, env.cityDir, target, os.Environ(), nil, &stderr)

		// Replay 2: even with a stale ticket missing gc.comments_notified, SendDeduped suppresses a duplicate.
		store, err := openStoreAtForCityWithConfig(env.cityDir, env.cityDir, cfg)
		if err != nil {
			t.Fatalf("openStore: %v", err)
		}
		defer func() { _ = closeBeadStoreHandle(store) }()
		staleTicket, err := store.Get("t-idem")
		if err != nil {
			t.Fatalf("store.Get: %v", err)
		}
		staleTicket.Metadata = map[string]string{beadmeta.SessionIDMetadataKey: "sess-worker"}
		sessStore := cliSessionStore(store, cfg, env.cityDir)
		holder, ok := findLiveCommentHolder(sessStore, staleTicket)
		if !ok {
			t.Fatal("expected live holder for t-idem")
		}
		comments, err := readBeadCommentsLive(context.Background(), bdPath, env.cityDir, os.Environ(), "t-idem")
		if err != nil {
			t.Fatalf("readBeadCommentsLive: %v", err)
		}
		deliverCommentNotice(env.cityDir, cfg, store, store, sessStore, staleTicket, holder, comments, "sess-reviewer", "", "safe to replay", os.Environ(), &stderr)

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
		var recs []bdCommentRecord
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
		if st.Beads["t-g1"].Metadata["gc.comments_shown"] != "2" {
			t.Fatalf("gc.comments_shown after refusal = %q, want 2", st.Beads["t-g1"].Metadata["gc.comments_shown"])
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
		if got := env.loadState(t).Beads["t-spoof-close"].Metadata["gc.comments_notified"]; got != "1" {
			t.Fatalf("after spoofed comment add: gc.comments_notified = %q, want 1; state=%+v", got, env.loadState(t))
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

func TestT4Codex1CrossCityCommentNoticeNudgeStaysBoundToTargetCity(t *testing.T) {
	configureIsolatedRuntimeEnv(t)
	disableManagedDoltRecoveryForTest(t)

	setupExecCity := func(name string, confirmOn bool) (cityDir string, store beads.Store, nudgeLog string) {
		cityDir = t.TempDir()
		if err := ensureScopedFileStoreLayout(cityDir); err != nil {
			t.Fatal(err)
		}
		if err := ensurePersistedScopeLocalFileStore(cityDir); err != nil {
			t.Fatal(err)
		}
		nudgeLog = filepath.Join(cityDir, "nudges.log")
		sessScript := filepath.Join(cityDir, "session-provider.sh")
		scriptBody := "#!/bin/sh\n" +
			"op=\"$1\"\n" +
			"sess=\"$2\"\n" +
			"case \"$op\" in\n" +
			"  is-running) echo true; exit 0 ;;\n" +
			"  nudge) body=$(cat); printf '%s|%s|%s\\n' \"" + name + "\" \"$sess\" \"$body\" >> \"" + nudgeLog + "\"; exit 0 ;;\n" +
			"  *) exit 2 ;;\n" +
			"esac\n"
		if err := os.WriteFile(sessScript, []byte(scriptBody), 0o755); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		b.WriteString(builtinImportsTOML("core"))
		b.WriteString("\n[workspace]\nprefix = \"ct\"\n\n")
		b.WriteString("[beads]\nprovider = \"file\"\n\n")
		b.WriteString("[session]\nprovider = \"exec:" + sessScript + "\"\n\n")
		b.WriteString("[providers.claude]\nbase = \"builtin:claude\"\n\n")
		if confirmOn {
			b.WriteString("[dispatch]\nconfirm = \"on\"\n\n")
		}
		b.WriteString("[[agent]]\nname = \"shared-worker\"\nprovider = \"claude\"\nmax_active_sessions = 1\n")
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		siteToml := "workspace_name = \"" + name + "\"\nworkspace_prefix = \"ct\"\n"
		if err := os.WriteFile(filepath.Join(cityDir, ".gc", "site.toml"), []byte(siteToml), 0o644); err != nil {
			t.Fatal(err)
		}
		writeBuiltinImportsLock(t, cityDir, "core")

		st, err := openStoreAtForCity(cityDir, cityDir)
		if err != nil {
			t.Fatalf("openStoreAtForCity(%s): %v", name, err)
		}
		t.Cleanup(func() { _ = closeBeadStoreHandle(st) })
		return cityDir, st, nudgeLog
	}

	cityA, storeA, logA := setupExecCity("city-a", false)
	cityB, storeB, logB := setupExecCity("city-b", true)

	// Both cities have a live session with the exact same alias "shared-worker".
	sessA, err := storeA.Create(beads.Bead{
		Title:  "shared-worker",
		Type:   "session",
		Labels: []string{"gc:session"},
		Metadata: map[string]string{
			"template":     "shared-worker",
			"alias":        "shared-worker",
			"agent_name":   "shared-worker",
			"session_name": "city-a-worker-sess",
			"state":        "active",
			"provider":     "claude",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = sessA

	sessB, err := storeB.Create(beads.Bead{
		Title:  "shared-worker",
		Type:   "session",
		Labels: []string{"gc:session"},
		Metadata: map[string]string{
			"template":     "shared-worker",
			"alias":        "shared-worker",
			"agent_name":   "shared-worker",
			"session_name": "city-b-worker-sess",
			"state":        "active",
			"provider":     "claude",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	inProg := "in_progress"
	ticketB, err := storeB.Create(beads.Bead{
		Title:    "city B ticket",
		Type:     "task",
		Assignee: "shared-worker",
		Metadata: map[string]string{
			beadmeta.SessionIDMetadataKey: sessB.ID,
			beadmeta.RoutedToMetadataKey:  "shared-worker",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := storeB.Update(ticketB.ID, beads.UpdateOpts{Status: &inProg}); err != nil {
		t.Fatal(err)
	}
	if err := storeB.SetMetadata(sessB.ID, beadmeta.CurrentClaimBeadIDMetadataKey, ticketB.ID); err != nil {
		t.Fatal(err)
	}

	// Ambient city is cityA (simulating `gc bd --city /path/to/cityB comments add ...` run from cityA).
	t.Chdir(cityA)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "")
	t.Setenv("GC_CITY", cityA)
	t.Setenv("GC_CITY_PATH", cityA)
	t.Setenv("GC_SESSION_ID", "sess-reviewer")
	origCityFlag := cityFlag
	cityFlag = cityA
	t.Cleanup(func() { cityFlag = origCityFlag })

	cfgB, err := loadCityConfig(cityB)
	if err != nil {
		t.Fatalf("loadCityConfig(cityB): %v", err)
	}
	holderB, err := sessionFrontDoor(storeB).Get(sessB.ID)
	if err != nil {
		t.Fatalf("get holderB: %v", err)
	}
	ticketBLive, err := storeB.Get(ticketB.ID)
	if err != nil {
		t.Fatal(err)
	}

	comments := []bdCommentRecord{{
		ID:        "c-1",
		IssueID:   ticketB.ID,
		Author:    "reviewer",
		Text:      "review note from city A",
		CreatedAt: "2026-12-10T10:00:00Z",
	}}
	var stderr bytes.Buffer
	deliverCommentNotice(cityB, cfgB, storeB, storeB, storeB, ticketBLive, holderB, comments, "sess-reviewer", "reviewer", "", nil, &stderr)

	rawA, _ := os.ReadFile(logA)
	rawB, _ := os.ReadFile(logB)
	var pendingA, pendingB []queuedNudge
	_ = withNudgeQueueState(cityA, func(st *nudgeQueueState) error {
		pendingA = append(pendingA, st.Pending...)
		return nil
	})
	_ = withNudgeQueueState(cityB, func(st *nudgeQueueState) error {
		pendingB = append(pendingB, st.Pending...)
		return nil
	})
	if len(bytes.TrimSpace(rawA)) != 0 || len(pendingA) != 0 {
		t.Fatalf("cross-city leak: ambient city A received nudge for city B comment: logA=%q pendingA=%+v", string(rawA), pendingA)
	}
	deliveredB := strings.Contains(string(rawB), "city-b|city-b-worker-sess|")
	queuedB := false
	for _, item := range pendingB {
		if item.SessionID == sessB.ID || item.SessionName == "city-b-worker-sess" {
			queuedB = true
		}
	}
	if !deliveredB && !queuedB {
		t.Fatalf("target city B session did not receive comment nudge; logB=%q pendingB=%+v stderr=%q", string(rawB), pendingB, stderr.String())
	}
}

func TestT4Opus1FailedStampPassesCloseWithoutNotClosedLine(t *testing.T) {
	env := setupCommentNoticeCity(t, true, testFakeBdState{
		Beads: map[string]testFakeBdRecord{
			"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
			"t-1":         makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
		},
		Comments: map[string][]testFakeComment{
			"t-1": {{ID: "c-1", IssueID: "t-1", Author: "reviewer", Text: "please check edge case", CreatedAt: "2026-12-10T03:41:00Z"}},
		},
	})
	// Wrap bd so setting gc.comments_shown fails while everything else works.
	realBd := filepath.Join(env.binDir, "bd-real")
	origBd := filepath.Join(env.binDir, "bd")
	if err := os.Rename(origBd, realBd); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nfor a in \"$@\"; do\n  case \"$a\" in\n    *gc.comments_shown*) echo 'injected stamp write error' >&2; exit 1 ;;\n  esac\ndone\nexec \"" + realBd + "\" \"$@\"\n"
	if err := os.WriteFile(origBd, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GC_SESSION_ID", "sess-worker")
	var stdout, stderr bytes.Buffer
	code := doBd([]string{"close", "t-1"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("close with failed stamp exit = %d, want 0 (lane never stuck); stderr=%q", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "not closed:") {
		t.Fatalf("close succeeded on failed stamp but stderr still printed contradictory 'not closed:' line:\n%s", stderr.String())
	}
	if st := env.loadState(t); st.Beads["t-1"].Status != "closed" {
		t.Fatalf("t-1 status = %q, want closed", st.Beads["t-1"].Status)
	}
}

func TestT4Opus2FailedCommentReadPassesCloseWithDiagnosticLine(t *testing.T) {
	env := setupCommentNoticeCity(t, true, testFakeBdState{
		Beads: map[string]testFakeBdRecord{
			"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
			"t-1":         makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
		},
		Comments: map[string][]testFakeComment{
			"t-1": {{ID: "c-1", IssueID: "t-1", Author: "reviewer", Text: "unseen note", CreatedAt: "2026-12-10T03:41:00Z"}},
		},
	})
	realBd := filepath.Join(env.binDir, "bd-real")
	origBd := filepath.Join(env.binDir, "bd")
	if err := os.Rename(origBd, realBd); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = \"comments\" ]; then\n    echo 'simulated comments read failure' >&2\n    exit 1\n  fi\ndone\nexec \"" + realBd + "\" \"$@\"\n"
	if err := os.WriteFile(origBd, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GC_SESSION_ID", "sess-worker")
	var stdout, stderr bytes.Buffer
	code := doBd([]string{"close", "t-1"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("close on failed comment read exit = %d, want 0 (rule 3: lane never stuck); stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "t-1") || !strings.Contains(strings.ToLower(stderr.String()), "comment") {
		t.Fatalf("close passed silently on failed comment read; want diagnostic stderr line naming t-1 and read failure, got %q", stderr.String())
	}
}

func TestT4Opus3Codex6DeliversEveryUnnotifiedCommentAndCanonicalID(t *testing.T) {
	t.Run("two_comments_before_one_notice_run_deliver_two_notices", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
				"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
				"t-1":           makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
			},
			Comments: map[string][]testFakeComment{
				"t-1": {
					{ID: "c-1", IssueID: "t-1", Author: "reviewer", Text: "FIRST comment lost in window", CreatedAt: "2026-12-10T03:41:00Z"},
					{ID: "c-2", IssueID: "t-1", Author: "reviewer", Text: "SECOND comment in window", CreatedAt: "2026-12-10T03:42:00Z"},
				},
			},
		})
		cfg, err := loadCityConfig(env.cityDir)
		if err != nil {
			t.Fatal(err)
		}
		store, err := openStoreAtForCityWithConfig(env.cityDir, env.cityDir, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(store) }()
		ticket, err := store.Get("t-1")
		if err != nil {
			t.Fatal(err)
		}
		holder, err := sessionFrontDoor(store).Get("sess-worker")
		if err != nil {
			t.Fatal(err)
		}
		comments := []bdCommentRecord{
			{ID: "c-1", IssueID: "t-1", Author: "reviewer", Text: "FIRST comment lost in window", CreatedAt: "2026-12-10T03:41:00Z"},
			{ID: "c-2", IssueID: "t-1", Author: "reviewer", Text: "SECOND comment in window", CreatedAt: "2026-12-10T03:42:00Z"},
		}
		var stderr bytes.Buffer
		deliverCommentNotice(env.cityDir, cfg, store, store, store, ticket, holder, comments, "sess-reviewer", "reviewer", "", nil, &stderr)

		msgs := env.messageBeads(t)
		if len(msgs) != 2 {
			t.Fatalf("expected 2 notice mails for 2 unnotified comments, got %d: %+v", len(msgs), msgs)
		}
		evs := env.eventsOfType(t, events.BeadCommented)
		if len(evs) != 2 {
			t.Fatalf("expected 2 bead.commented events, got %d: %+v", len(evs), evs)
		}
	})

	t.Run("abbreviated_ticket_id_resolves_canonical_issue_id", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "gc-full99"),
				"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
				"gc-full99":     makeFakeWorkRecord("gc-full99", "in_progress", "worker", "sess-worker"),
			},
		})
		// Wrap bd so `comments add full99 ...` and `comments full99 --json` resolve to canonical `gc-full99`,
		// while `show full99` fails as an unexpanded abbreviation.
		realBd := filepath.Join(env.binDir, "bd-real")
		origBd := filepath.Join(env.binDir, "bd")
		if err := os.Rename(origBd, realBd); err != nil {
			t.Fatal(err)
		}
		wrapper := `#!/bin/sh
is_comments=0
for a in "$@"; do
  if [ "$a" = "comments" ]; then is_comments=1; fi
done
if [ "$is_comments" = "1" ]; then
  exec python3 -c 'import os,sys; argv=[("gc-full99" if x=="full99" else x) for x in sys.argv[2:]]; os.execv(sys.argv[1], [sys.argv[1]]+argv)' "` + realBd + `" "$@"
fi
exec "` + realBd + `" "$@"
`
		if err := os.WriteFile(origBd, []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}

		t.Setenv("GC_SESSION_ID", "sess-reviewer")
		t.Setenv("BEADS_ACTOR", "reviewer")
		var stdout, stderr bytes.Buffer
		if code := doBd([]string{"comments", "add", "full99", "check abbreviated id"}, &stdout, &stderr); code != 0 {
			t.Fatalf("comments add full99 exit=%d stderr=%q", code, stderr.String())
		}
		msgs := env.messageBeads(t)
		if len(msgs) != 1 {
			t.Fatalf("abbreviated ticket id lost comment notice: got %d messages, want 1", len(msgs))
		}
		if !strings.Contains(msgs[0].Title, "gc-full99") {
			t.Fatalf("notice title = %q, want canonical issue id gc-full99", msgs[0].Title)
		}
	})
}

func TestT4Opus5Codex11SenderAddressMatchesSessionOrHuman(t *testing.T) {
	t.Run("person_without_session_id_uses_from_human_with_author_in_body", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
				"t-1":         makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
			},
		})
		t.Setenv("GC_SESSION_ID", "")
		t.Setenv("BEADS_ACTOR", "Terminal Operator")
		var stdout, stderr bytes.Buffer
		if code := doBd([]string{"comments", "add", "t-1", "please split the patch"}, &stdout, &stderr); code != 0 {
			t.Fatalf("comments add exit=%d stderr=%q", code, stderr.String())
		}
		msgs := env.messageBeads(t)
		if len(msgs) != 1 {
			t.Fatalf("expected 1 notice mail, got %d", len(msgs))
		}
		if msgs[0].From != "human" {
			t.Fatalf("person notice From = %q, want \"human\"", msgs[0].From)
		}
		if !strings.Contains(msgs[0].Description, "Terminal Operator") || !strings.Contains(msgs[0].Description, "please split the patch") {
			t.Fatalf("person notice body = %q, want author name and comment text", msgs[0].Description)
		}
		if msgs[0].Metadata["mail.sender_session"] != "" {
			t.Fatalf("person notice unexpectedly set mail.sender_session=%q", msgs[0].Metadata["mail.sender_session"])
		}
	})

	t.Run("session_with_spoofed_actor_uses_session_mailbox_for_from", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
				"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
				"t-1":           makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
			},
		})
		t.Setenv("GC_SESSION_ID", "sess-reviewer")
		t.Setenv("BEADS_ACTOR", "worker")
		var stdout, stderr bytes.Buffer
		if code := doBd([]string{"comments", "add", "t-1", "review note"}, &stdout, &stderr); code != 0 {
			t.Fatalf("comments add exit=%d stderr=%q", code, stderr.String())
		}
		msgs := env.messageBeads(t)
		if len(msgs) != 1 {
			t.Fatalf("expected 1 notice mail, got %d", len(msgs))
		}
		if msgs[0].From != "reviewer" {
			t.Fatalf("notice From = %q, want reviewer (must match mail.sender_session sess-reviewer, not spoofed BEADS_ACTOR worker)", msgs[0].From)
		}
		if msgs[0].Metadata["mail.sender_session"] != "sess-reviewer" {
			t.Fatalf("mail.sender_session = %q, want sess-reviewer", msgs[0].Metadata["mail.sender_session"])
		}
	})
}

func TestT4Opus8RefusalCapsDisplayedUnseenComments(t *testing.T) {
	comments := make([]testFakeComment, 0, 30)
	for i := 1; i <= 30; i++ {
		comments = append(comments, testFakeComment{
			ID:        fmt.Sprintf("c-%02d", i),
			IssueID:   "t-many",
			Author:    "reviewer",
			Text:      fmt.Sprintf("note number %02d", i),
			CreatedAt: fmt.Sprintf("2026-12-10T03:%02d:00Z", i),
		})
	}
	env := setupCommentNoticeCity(t, true, testFakeBdState{
		Beads: map[string]testFakeBdRecord{
			"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-many"),
			"t-many":      makeFakeWorkRecord("t-many", "in_progress", "worker", "sess-worker"),
		},
		Comments: map[string][]testFakeComment{"t-many": comments},
	})
	t.Setenv("GC_SESSION_ID", "sess-worker")
	var stdout, stderr bytes.Buffer
	if code := doBd([]string{"close", "t-many"}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected refusal on 30 unseen comments, got exit 0")
	}
	out := stderr.String()
	if !strings.Contains(out, "and 10 more") {
		t.Fatalf("refusal with 30 unseen comments did not cap display at 20 with 'and 10 more':\n%s", out)
	}
	if strings.Contains(out, "note number 25") {
		t.Fatalf("refusal printed comment #25 beyond display cap of 20:\n%s", out)
	}
	if got := env.loadState(t).Beads["t-many"].Metadata[beadmeta.CommentsShownMetadataKey]; got != "30" {
		t.Fatalf("gc.comments_shown = %q, want 30 (full count stamped)", got)
	}
}

func TestT4Opus14Codex15FirstLineTruncatesAtRuneBoundary(t *testing.T) {
	// 119 ASCII bytes followed by a 3-byte UTF-8 em-dash '—'.
	input := strings.Repeat("a", 119) + "—trailing"
	got := commentFirstLine(input)
	if !utf8.ValidString(got) {
		t.Fatalf("commentFirstLine produced invalid UTF-8 bytes: %x", []byte(got))
	}
	if utf8.RuneCountInString(got) > 120 {
		t.Fatalf("commentFirstLine rune count = %d, want <= 120", utf8.RuneCountInString(got))
	}
}

func TestT4Opus16Codex7CloseAliasesForcePrecedenceAndClassDoor(t *testing.T) {
	t.Run("live_holder_force_close_and_update_pass", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-w1": makeFakeSessionRecord("sess-w1", "worker", "worker", "active", "t-f1"),
				"sess-w2": makeFakeSessionRecord("sess-w2", "worker", "worker", "active", "t-f2"),
				"t-f1":    makeFakeWorkRecord("t-f1", "in_progress", "worker", "sess-w1"),
				"t-f2":    makeFakeWorkRecord("t-f2", "in_progress", "worker", "sess-w2"),
			},
			Comments: map[string][]testFakeComment{
				"t-f1": {{ID: "c-1", IssueID: "t-f1", Author: "reviewer", Text: "unseen 1", CreatedAt: "2026-12-10T03:41:00Z"}},
				"t-f2": {{ID: "c-2", IssueID: "t-f2", Author: "reviewer", Text: "unseen 2", CreatedAt: "2026-12-10T03:42:00Z"}},
			},
		})
		t.Setenv("GC_SESSION_ID", "sess-w1")
		var stdout, stderr bytes.Buffer
		if code := doBd([]string{"close", "--force", "t-f1"}, &stdout, &stderr); code != 0 {
			t.Fatalf("live holder close --force exit=%d stderr=%q", code, stderr.String())
		}
		t.Setenv("GC_SESSION_ID", "sess-w2")
		stdout.Reset()
		stderr.Reset()
		if code := doBd([]string{"update", "t-f2", "--status=closed", "--force"}, &stdout, &stderr); code != 0 {
			t.Fatalf("live holder update --status=closed --force exit=%d stderr=%q", code, stderr.String())
		}
		st := env.loadState(t)
		if st.Beads["t-f1"].Status != "closed" || st.Beads["t-f2"].Status != "closed" {
			t.Fatalf("forced holder closes did not close beads: %+v", st.Beads)
		}
	})

	t.Run("last_force_flag_wins_force_false_still_guards", func(t *testing.T) {
		_ = setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-ff"),
				"t-ff":        makeFakeWorkRecord("t-ff", "in_progress", "worker", "sess-worker"),
			},
			Comments: map[string][]testFakeComment{
				"t-ff": {{ID: "c-1", IssueID: "t-ff", Author: "reviewer", Text: "still unseen", CreatedAt: "2026-12-10T03:41:00Z"}},
			},
		})
		t.Setenv("GC_SESSION_ID", "sess-worker")
		var stdout, stderr bytes.Buffer
		code := doBd([]string{"close", "t-ff", "--force", "--force=false"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("--force --force=false bypassed unseen-comment close guard (last value must win)")
		}
	})

	t.Run("bd_done_alias_is_guarded", func(t *testing.T) {
		_ = setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-done"),
				"t-done":      makeFakeWorkRecord("t-done", "in_progress", "worker", "sess-worker"),
			},
			Comments: map[string][]testFakeComment{
				"t-done": {{ID: "c-1", IssueID: "t-done", Author: "reviewer", Text: "must see before done", CreatedAt: "2026-12-10T03:41:00Z"}},
			},
		})
		t.Setenv("GC_SESSION_ID", "sess-worker")
		var stdout, stderr bytes.Buffer
		code := doBd([]string{"done", "t-done"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("gc bd done bypassed unseen-comment close guard")
		}
	})

	t.Run("class_door_close_runs_unseen_comment_guard", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-cls"),
				"t-cls":       makeFakeWorkRecord("t-cls", "in_progress", "worker", "sess-worker"),
			},
			Comments: map[string][]testFakeComment{
				"t-cls": {{ID: "c-1", IssueID: "t-cls", Author: "reviewer", Text: "class bead comment", CreatedAt: "2026-12-10T03:41:00Z"}},
			},
		})
		cfg, err := loadCityConfig(env.cityDir)
		if err != nil {
			t.Fatal(err)
		}
		store, err := openStoreAtForCityWithConfig(env.cityDir, env.cityDir, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(store) }()
		bead, err := store.Get("t-cls")
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("GC_SESSION_ID", "sess-worker")
		graph, err := storebinding.NewBeadsGraphStore(store)
		if err != nil {
			t.Fatal(err)
		}
		door := bdByIDClassDoor{
			Graph:    graph,
			Store:    store,
			Binding:  "city",
			CityPath: env.cityDir,
		}
		op := bdByIDOp{Verb: bdByIDClose, ID: "t-cls"}
		res := bdByIDResolution{Found: true, Bead: bead, Graph: door.Graph}
		var stderr bytes.Buffer
		blocked := gateBdByIDClassClose(door, op, []string{"close", "t-cls"}, res, workRecordRepoDirs{cityPath: env.cityDir}, &stderr)
		if !blocked {
			t.Fatalf("gateBdByIDClassClose did not run unseen-comment close guard for class-owned close; stderr=%q", stderr.String())
		}
	})
}

func TestT4Codex2PreservesIfStatusAndReadOnlyWithoutStampingCommentsShown(t *testing.T) {
	t.Run("if_status_mismatch_does_not_stamp_or_mask_exit_13", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
				"t-1":         makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
			},
			Comments: map[string][]testFakeComment{
				"t-1": {{ID: "c-1", IssueID: "t-1", Author: "reviewer", Text: "note", CreatedAt: "2026-12-10T03:41:00Z"}},
			},
		})
		realBd := filepath.Join(env.binDir, "bd-real")
		origBd := filepath.Join(env.binDir, "bd")
		if err := os.Rename(origBd, realBd); err != nil {
			t.Fatal(err)
		}
		wrapper := "#!/bin/sh\nfor a in \"$@\"; do\n  case \"$a\" in\n    --if-status=open) echo '{\"error\":\"status mismatch\"}' ; exit 13 ;;\n  esac\ndone\nexec \"" + realBd + "\" \"$@\"\n"
		if err := os.WriteFile(origBd, []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}

		t.Setenv("GC_SESSION_ID", "sess-worker")
		var stdout, stderr bytes.Buffer
		code := doBd([]string{"update", "t-1", "--status=closed", "--if-status=open", "--json"}, &stdout, &stderr)
		if code != 13 {
			t.Fatalf("update --if-status=open mismatch exit = %d, want 13 (native bd refusal); stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if got := env.loadState(t).Beads["t-1"].Metadata[beadmeta.CommentsShownMetadataKey]; got != "" {
			t.Fatalf("if-status mismatch wrongly stamped gc.comments_shown=%q", got)
		}
	})

	t.Run("readonly_close_does_not_stamp_comments_shown", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
				"t-1":         makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
			},
			Comments: map[string][]testFakeComment{
				"t-1": {{ID: "c-1", IssueID: "t-1", Author: "reviewer", Text: "note", CreatedAt: "2026-12-10T03:41:00Z"}},
			},
		})
		t.Setenv("GC_SESSION_ID", "sess-worker")
		var stdout, stderr bytes.Buffer
		_ = doBd([]string{"--readonly", "close", "t-1"}, &stdout, &stderr)
		if got := env.loadState(t).Beads["t-1"].Metadata[beadmeta.CommentsShownMetadataKey]; got != "" {
			t.Fatalf("--readonly close mutated store by stamping gc.comments_shown=%q", got)
		}
	})
}

func TestT4Codex3CloseGuardAndCommentNoticeCarryRigScopeAndDbSelectors(t *testing.T) {
	t.Run("rig_scoped_close_passes_rig_scope_env_to_comment_read", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "al-1"),
				"al-1":        makeFakeWorkRecord("al-1", "in_progress", "worker", "sess-worker"),
			},
			Comments: map[string][]testFakeComment{
				"al-1": {{ID: "c-1", IssueID: "al-1", Author: "reviewer", Text: "rig comment", CreatedAt: "2026-12-10T03:41:00Z"}},
			},
		})
		rigDir := filepath.Join(env.cityDir, "rigs", "alpha")
		if err := os.MkdirAll(filepath.Join(rigDir, ".beads"), 0o700); err != nil {
			t.Fatal(err)
		}
		toml := "[workspace]\n\n[providers.claude]\nbase = \"builtin:claude\"\n\n[dispatch]\nconfirm = \"on\"\n\n[[rigs]]\nname = \"alpha\"\nprefix = \"al\"\n"
		if err := os.WriteFile(filepath.Join(env.cityDir, "city.toml"), []byte(toml), 0o644); err != nil {
			t.Fatal(err)
		}
		siteToml := "[[rig]]\nname = \"alpha\"\npath = \"" + rigDir + "\"\n"
		if err := os.WriteFile(filepath.Join(env.cityDir, ".gc", "site.toml"), []byte(siteToml), 0o644); err != nil {
			t.Fatal(err)
		}

		scopeLog := filepath.Join(t.TempDir(), "scope.log")
		realBd := filepath.Join(env.binDir, "bd-real")
		origBd := filepath.Join(env.binDir, "bd")
		if err := os.Rename(origBd, realBd); err != nil {
			t.Fatal(err)
		}
		wrapper := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = \"comments\" ]; then\n    printf 'scope=%s root=%s args=%s\\n' \"$GC_STORE_SCOPE\" \"$GC_STORE_ROOT\" \"$*\" >> \"" + scopeLog + "\"\n    break\n  fi\ndone\nexec \"" + realBd + "\" \"$@\"\n"
		if err := os.WriteFile(origBd, []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}

		t.Setenv("GC_SESSION_ID", "sess-worker")
		var stdout, stderr bytes.Buffer
		_ = doBd([]string{"--rig", "alpha", "close", "al-1"}, &stdout, &stderr)
		raw, err := os.ReadFile(scopeLog)
		if err != nil {
			t.Fatalf("comments read never logged: %v; stderr=%q", err, stderr.String())
		}
		if !strings.Contains(string(raw), "scope=rig ") {
			t.Fatalf("rig-scoped close read comments with wrong scope env: %q (want scope=rig)", string(raw))
		}
	})

	t.Run("explicit_db_flag_propagates_to_comment_read", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
				"t-1":         makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
			},
			Comments: map[string][]testFakeComment{
				"t-1": {{ID: "c-1", IssueID: "t-1", Author: "reviewer", Text: "db comment", CreatedAt: "2026-12-10T03:41:00Z"}},
			},
		})
		argsLog := filepath.Join(t.TempDir(), "args.log")
		realBd := filepath.Join(env.binDir, "bd-real")
		origBd := filepath.Join(env.binDir, "bd")
		if err := os.Rename(origBd, realBd); err != nil {
			t.Fatal(err)
		}
		wrapper := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = \"comments\" ]; then\n    printf '%s\\n' \"$*\" >> \"" + argsLog + "\"\n    break\n  fi\ndone\nexec \"" + realBd + "\" \"$@\"\n"
		if err := os.WriteFile(origBd, []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}

		t.Setenv("GC_SESSION_ID", "sess-worker")
		inCityDB := filepath.Join(env.cityDir, ".beads", "ledger.db")
		var stdout, stderr bytes.Buffer
		_ = doBd([]string{"--db", inCityDB, "close", "t-1"}, &stdout, &stderr)
		raw, err := os.ReadFile(argsLog)
		if err != nil {
			t.Fatalf("comments read never logged: %v", err)
		}
		if !strings.Contains(string(raw), "--db") || !strings.Contains(string(raw), inCityDB) {
			t.Fatalf("explicit --db flag dropped from follow-up comment read: %q", string(raw))
		}
	})
}

func TestT4Codex4UnifiedHolderResolverCatchesUpdateClaimAndRejectsStaleClaim(t *testing.T) {
	t.Run("update_claim_assignee_without_session_id_is_recognized_as_holder", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-1", "worker", "active", map[string]string{
				"alias": "worker",
			}),
		}, nil)
		ticket := beads.Bead{
			ID:       "t-1",
			Type:     "task",
			Status:   "in_progress",
			Assignee: "worker", // set by `gc bd update t-1 --claim` with BEADS_ACTOR=worker, no gc.session_id
		}
		holder, found := findLiveCommentHolder(store, ticket)
		if !found || holder.ID != "sess-1" {
			t.Fatalf("findLiveCommentHolder missed update --claim holder: found=%v holder=%q, want sess-1", found, holder.ID)
		}
	})

	t.Run("stale_reverse_claim_after_release_does_not_steal_notice", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-old", "worker-old", "active", map[string]string{
				"alias":                                "worker-old",
				beadmeta.CurrentClaimBeadIDMetadataKey: "t-1", // stale reverse claim after release-if-current
			}),
			makeDispatchSessionBead("sess-new", "worker-new", "active", map[string]string{
				"alias":                                "worker-new",
				beadmeta.CurrentClaimBeadIDMetadataKey: "t-1",
			}),
		}, nil)
		ticket := beads.Bead{
			ID:       "t-1",
			Type:     "task",
			Status:   "in_progress",
			Assignee: "worker-new",
			Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-new"},
		}
		holder, found := findLiveCommentHolder(store, ticket)
		if !found || holder.ID != "sess-new" {
			t.Fatalf("findLiveCommentHolder returned stale former holder %q (found=%v), want sess-new", holder.ID, found)
		}
	})
}

func TestT4Codex5ShownAckScopedToHolderSessionAcrossHandoff(t *testing.T) {
	env := setupCommentNoticeCity(t, true, testFakeBdState{
		Beads: map[string]testFakeBdRecord{
			"sess-a": makeFakeSessionRecord("sess-a", "worker-a", "worker", "active", "t-hand"),
			"sess-b": makeFakeSessionRecord("sess-b", "worker-b", "worker", "active", ""),
			"t-hand": makeFakeWorkRecord("t-hand", "in_progress", "worker-a", "sess-a"),
		},
	})
	// Holder A adds its own comment, which advances gc.comments_shown to 1 for A.
	t.Setenv("GC_SESSION_ID", "sess-a")
	t.Setenv("BEADS_ACTOR", "worker-a")
	var stdout, stderr bytes.Buffer
	if code := doBd([]string{"comments", "add", "t-hand", "handoff note from A"}, &stdout, &stderr); code != 0 {
		t.Fatalf("holder A comments add exit=%d stderr=%q", code, stderr.String())
	}

	// Ticket hands off from A to B.
	st := env.loadState(t)
	sa := st.Beads["sess-a"]
	delete(sa.Metadata, beadmeta.CurrentClaimBeadIDMetadataKey)
	st.Beads["sess-a"] = sa
	sb := st.Beads["sess-b"]
	sb.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey] = "t-hand"
	st.Beads["sess-b"] = sb
	tk := st.Beads["t-hand"]
	tk.Assignee = "worker-b"
	tk.Metadata[beadmeta.SessionIDMetadataKey] = "sess-b"
	st.Beads["t-hand"] = tk
	raw, _ := json.MarshalIndent(st, "", "  ")
	if err := os.WriteFile(env.statePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Holder B closes t-hand: must be refused once and shown A's comment!
	t.Setenv("GC_SESSION_ID", "sess-b")
	t.Setenv("BEADS_ACTOR", "worker-b")
	stdout.Reset()
	stderr.Reset()
	code := doBd([]string{"close", "t-hand"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("holder B close passed without showing prior holder A's comment (ticket-wide comments_shown hid it)")
	}
	if !strings.Contains(stderr.String(), "handoff note from A") {
		t.Fatalf("holder B refusal stderr missing A's comment: %q", stderr.String())
	}
}

func TestT4Codex9FileBackedAddDoesNotReopenFIFO(t *testing.T) {
	fifoPath := filepath.Join(t.TempDir(), "comment.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _, _ = parseBdCommentAddArgs([]string{"comments", "add", "t-1", "-f", fifoPath})
	}()
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		// Unblock any hung reader before failing the test.
		f, err := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			_ = f.Close()
		}
		t.Fatalf("parseBdCommentAddArgs reopened -f FIFO and blocked (must never read -f file a second time)")
	}
}

type failOnceCreateMailStore struct {
	*beads.MemStore
	failCreate bool
}

func (s *failOnceCreateMailStore) Create(b beads.Bead) (beads.Bead, error) {
	if s.failCreate && b.Type == "message" {
		return beads.Bead{}, errors.New("injected mail store outage")
	}
	return s.MemStore.Create(b)
}

func TestT4Codex10FailedMailSendDoesNotAdvanceNotifiedAndReportsFailure(t *testing.T) {
	mem := beads.NewMemStoreFrom(0, []beads.Bead{
		makeDispatchSessionBead("sess-worker", "worker", "active", map[string]string{
			"alias":                                "worker",
			beadmeta.CurrentClaimBeadIDMetadataKey: "t-1",
		}),
		makeDispatchSessionBead("sess-reviewer", "reviewer", "active", map[string]string{
			"alias": "reviewer",
		}),
		{
			ID:       "t-1",
			Title:    "work",
			Type:     "task",
			Status:   "in_progress",
			Assignee: "worker",
			Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-worker"},
		},
	}, nil)
	failing := &failOnceCreateMailStore{MemStore: mem, failCreate: true}
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t4-codex10"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
	}
	ticket, _ := mem.Get("t-1")
	holder, _ := sessionFrontDoor(mem).Get("sess-worker")
	comments := []bdCommentRecord{
		{ID: "c-1", IssueID: "t-1", Author: "reviewer", Text: "first note", CreatedAt: "2026-12-10T03:41:00Z"},
	}

	var stderr bytes.Buffer
	deliverCommentNotice(t.TempDir(), cfg, mem, failing, mem, ticket, holder, comments, "sess-reviewer", "reviewer", "", nil, &stderr)
	if !strings.Contains(stderr.String(), "t-1") || !strings.Contains(strings.ToLower(stderr.String()), "notice") {
		t.Fatalf("failed mail send stayed silent on stderr (want diagnostic naming t-1 and notice failure), got %q", stderr.String())
	}
	afterFail, _ := mem.Get("t-1")
	if got := afterFail.Metadata[beadmeta.CommentsNotifiedMetadataKey]; got != "" && got != "0" {
		t.Fatalf("failed mail send wrongly advanced gc.comments_notified to %q", got)
	}
}

func TestT4Codex12CloseRefusalEscapesTerminalControlBytes(t *testing.T) {
	_ = setupCommentNoticeCity(t, true, testFakeBdState{
		Beads: map[string]testFakeBdRecord{
			"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-ansi"),
			"t-ansi":      makeFakeWorkRecord("t-ansi", "in_progress", "worker", "sess-worker"),
		},
		Comments: map[string][]testFakeComment{
			"t-ansi": {{
				ID:        "c-1",
				IssueID:   "t-ansi",
				Author:    "rev\x1b]0;pwn\x07",
				Text:      "\x1b[31mred alert\x1b[0m\nsecond line",
				CreatedAt: "2026-12-10T03:41:00Z",
			}},
		},
	})
	t.Setenv("GC_SESSION_ID", "sess-worker")
	var stdout, stderr bytes.Buffer
	if code := doBd([]string{"close", "t-ansi"}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected refusal on unseen comment, got exit 0")
	}
	out := stderr.String()
	if strings.ContainsRune(out, '\x1b') || strings.ContainsRune(out, '\x07') {
		t.Fatalf("close refusal emitted raw terminal control bytes verbatim: %q", out)
	}
	if !strings.Contains(out, "red alert") || !strings.Contains(out, "second line") {
		t.Fatalf("sanitized refusal lost readable text or line breaks: %q", out)
	}
}

func TestT4Codex13SkippedScopePreservesLastOverdueStateWithoutFalseClear(t *testing.T) {
	cityDir := t.TempDir()
	cityStore := beads.NewMemStore()
	rigStore := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t4-codex13"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Rigs:      []config.Rig{{Name: "alpha", Prefix: "al", Path: filepath.Join(cityDir, "rigs", "alpha")}},
		Agents:    []config.Agent{{Name: "worker", Dir: "alpha"}},
	}
	baseNow := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	created, err := rigStore.Create(beads.Bead{
		Title:    "rig overdue ticket",
		Type:     "task",
		Status:   "open",
		Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "alpha/worker", beadmeta.DispatchAtMetadataKey: baseNow.Format(time.RFC3339)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := events.NewFake()
	var stdout, stderr bytes.Buffer

	// Tick 1 at +4m: rig alpha is available -> al ticket becomes overdue (1 overdue event).
	opts := dispatchScanOptions{
		CityPath:     cityDir,
		Cfg:          cfg,
		Now:          baseNow.Add(4 * time.Minute),
		CityStore:    cityStore,
		RigStores:    map[string]beads.Store{"alpha": rigStore},
		SessionStore: cityStore,
		MailStore:    cityStore,
		Events:       rec,
	}
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("tick 1 exit=%d stderr=%q", code, stderr.String())
	}

	// Tick 2 at +5m: rig alpha is temporarily unavailable (SkippedScopes=["rig alpha"]).
	opts.Now = baseNow.Add(5 * time.Minute)
	opts.RigStores = nil
	opts.SkippedScopes = []string{"rig alpha"}
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("tick 2 exit=%d stderr=%q", code, stderr.String())
	}

	// Tick 3 at +6m: rig alpha returns with ticket still overdue.
	opts.Now = baseNow.Add(6 * time.Minute)
	opts.RigStores = map[string]beads.Store{"alpha": rigStore}
	opts.SkippedScopes = nil
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("tick 3 exit=%d stderr=%q", code, stderr.String())
	}

	var overdueEvs []events.Event
	for _, ev := range rec.Events {
		if ev.Type == events.DispatchOverdue && ev.Subject == created.ID {
			overdueEvs = append(overdueEvs, ev)
		}
	}
	if len(overdueEvs) != 1 {
		t.Fatalf("skipped rig caused false clear/re-overdue churn: got %d dispatch.overdue events (%+v), want 1", len(overdueEvs), overdueEvs)
	}
}

func TestT4Codex14CommentNoticeUsesConfiguredExecMailProvider(t *testing.T) {
	_ = setupCommentNoticeCity(t, true, testFakeBdState{
		Beads: map[string]testFakeBdRecord{
			"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
			"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
			"t-1":           makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
		},
	})
	execLog := filepath.Join(t.TempDir(), "mail-exec.log")
	mailScript := filepath.Join(t.TempDir(), "mail-provider.sh")
	script := "#!/bin/sh\nop=\"$1\"\nbody=$(cat)\nprintf '%s|%s\\n' \"$op\" \"$body\" >> \"" + execLog + "\"\nif [ \"$op\" = \"send\" ]; then\n  printf '{\"id\":\"exec-m1\",\"from\":\"reviewer\",\"to\":\"worker\",\"subject\":\"COMMENT\",\"body\":\"ok\"}\\n'\n  exit 0\nfi\nexit 2\n"
	if err := os.WriteFile(mailScript, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_MAIL", "exec:"+mailScript)
	t.Setenv("GC_SESSION_ID", "sess-reviewer")
	t.Setenv("BEADS_ACTOR", "reviewer")

	var stdout, stderr bytes.Buffer
	if code := doBd([]string{"comments", "add", "t-1", "via exec mail"}, &stdout, &stderr); code != 0 {
		t.Fatalf("comments add exit=%d stderr=%q", code, stderr.String())
	}
	raw, err := os.ReadFile(execLog)
	if err != nil || !strings.Contains(string(raw), "send|") {
		t.Fatalf("comment notice bypassed configured exec: mail provider (execLog err=%v content=%q)", err, string(raw))
	}
}
