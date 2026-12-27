package main

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

// The tests of this file hold gc dispatch status, gc mail status and gc mail
// sent to the truth about a ticket, a session and a mail in any city, so the
// switch ([dispatch] confirm) is off unless a test says otherwise.

var truthNow = time.Date(2026, 12, 9, 4, 20, 30, 0, time.UTC)

func truthConfig(agents ...config.Agent) *config.City {
	return &config.City{Workspace: config.Workspace{Name: "truth-city"}, Agents: agents}
}

func truthLane(name string) config.Agent {
	return config.Agent{Name: name, Dir: "rig", MaxActiveSessions: intPtr(1)}
}

// truthTicket is an open ticket routed 600 seconds before truthNow.
func truthTicket(id, route string, meta map[string]string) beads.Bead {
	all := map[string]string{
		beadmeta.RoutedToMetadataKey: route,
		dispatchAtMetadataKey:        truthNow.Add(-600 * time.Second).Format(time.RFC3339),
	}
	maps.Copy(all, meta)
	return beads.Bead{ID: id, Title: "ticket " + id, Type: "task", Status: "open", Metadata: all}
}

// truthClaimed is a ticket in progress under a session.
func truthClaimed(id, route, sessionID string) beads.Bead {
	b := truthTicket(id, route, map[string]string{beadmeta.SessionIDMetadataKey: sessionID})
	b.Status, b.Assignee = "in_progress", sessionID
	return b
}

func truthStore(rows ...beads.Bead) *beads.MemStore { return beads.NewMemStoreFrom(100, rows, nil) }

func truthOptions(t *testing.T, cfg *config.City, store beads.Store) dispatchScanOptions {
	t.Helper()
	return dispatchScanOptions{
		CityPath: t.TempDir(), Cfg: cfg, Now: truthNow,
		CityStore: store, SessionStore: store, MailStore: store,
	}
}

// truthStatus runs gc dispatch status and returns the lines below the first,
// which is about the health file.
func truthStatus(t *testing.T, opts dispatchScanOptions) []string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := runDispatchStatus(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("gc dispatch status = %d; stderr=%q", code, stderr.String())
	}
	return strings.Split(strings.TrimSpace(stdout.String()), "\n")[1:]
}

func requireStatusLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("gc dispatch status lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func truthFileStore(t *testing.T, path string) *beads.FileStore {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := beads.OpenFileStore(fsys.OSFS{}, path)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func truthCreate(t *testing.T, store beads.Store, b beads.Bead) beads.Bead {
	t.Helper()
	status, assignee := b.Status, b.Assignee
	b.ID, b.Status = "", ""
	created, err := store.Create(b)
	if err != nil {
		t.Fatal(err)
	}
	if status != "" && status != "open" {
		if err := store.Update(created.ID, beads.UpdateOpts{Status: &status, Assignee: &assignee}); err != nil {
			t.Fatal(err)
		}
	}
	return created
}

// failingReadStore fails the reads a test names and serves every other one.
type failingReadStore struct {
	beads.Store
	listErr func(beads.ListQuery) error
	getErr  func(id string) error
}

func (s *failingReadStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if s.listErr != nil {
		if err := s.listErr(q); err != nil {
			return nil, err
		}
	}
	return s.Store.List(q)
}

func (s *failingReadStore) Get(id string) (beads.Bead, error) {
	if s.getErr != nil {
		if err := s.getErr(id); err != nil {
			return beads.Bead{}, err
		}
	}
	return s.Store.Get(id)
}

// An older workflow root names its lane in gc.run_target.

func TestDispatchStatusListsAWorkflowRootByItsRunTarget(t *testing.T) {
	root := func(id string, meta map[string]string) beads.Bead {
		all := map[string]string{
			beadmeta.KindMetadataKey:      beadmeta.KindWorkflow,
			beadmeta.RunTargetMetadataKey: "rig/worker-a",
			beadmeta.RoutedToMetadataKey:  "",
		}
		maps.Copy(all, meta)
		return truthTicket(id, "", all)
	}
	opts := truthOptions(t, truthConfig(truthLane("worker-a")), truthStore(
		root("gc-1", nil),
		// No worker can claim these.
		root("gc-2", map[string]string{beadmeta.WorkflowExpandedMetadataKey: "true"}),
		root("gc-3", map[string]string{beadmeta.InstantiatingMetadataKey: "true"}),
		root("gc-4", map[string]string{beadmeta.DeferredRoutedToMetadataKey: "rig/worker-a"}),
		root("gc-5", map[string]string{beadmeta.KindMetadataKey: "scope"}),
	))
	requireStatusLines(t, truthStatus(t, opts),
		"not claimed after 600 s: gc-1 (lane rig/worker-a is asleep; no live session)")
}

// The words say what was found.

func TestDispatchStatusWordsAreTrue(t *testing.T) {
	parked := func(meta map[string]string) beads.Bead {
		all := map[string]string{beadmeta.ParkedAtMetadataKey: truthNow.Add(-time.Minute).Format(time.RFC3339)}
		maps.Copy(all, meta)
		return truthTicket("gc-1", "rig/worker-a", all)
	}
	for _, tc := range []struct {
		name  string
		store beads.Store
		want  string
	}{
		{
			"a parked ticket",
			truthStore(parked(map[string]string{
				beadmeta.ParkFailuresMetadataKey: "3", beadmeta.StartFailureMetadataKey: "exit 1",
				beadmeta.ParkReasonMetadataKey: "exit 1 (the start before it: no such worktree)",
			})),
			"not claimed: gc-1 start failed 3 times: exit 1 (the start before it: no such worktree); parked",
		},
		{
			"a parked ticket with the reason alone",
			truthStore(parked(map[string]string{beadmeta.ParkReasonMetadataKey: "no such worktree", beadmeta.ParkFailuresMetadataKey: "3"})),
			"not claimed: gc-1 start failed 3 times: no such worktree; parked",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := truthConfig(truthLane("worker-a"))
			requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, tc.store)), tc.want)
		})
	}
}

// The mail verbs answer about mail, and only from what they could read.

func TestMailStatusRefusesABeadThatIsNoMail(t *testing.T) {
	opts := truthOptions(t, truthConfig(), truthStore(truthTicket("gc-1", "rig/worker-a", nil)))
	for _, jsonOut := range []bool{false, true} {
		var stdout, stderr bytes.Buffer
		if code := runMailStatus(opts, "gc-1", jsonOut, &stdout, &stderr); code == 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "gc-1") {
			t.Errorf("gc mail status of a task (json %v) = %d, stdout=%q stderr=%q; want a refusal that names gc-1", jsonOut, code, stdout.String(), stderr.String())
		}
	}
}

func TestMailVerbsSayWhenTheSessionsCannotBeRead(t *testing.T) {
	down := errors.New("the sessions are unreadable")
	mail := beads.Bead{
		ID: "gc-1", Title: "a mail", Type: "message", Status: "open", From: "asker", Assignee: "sess-a",
		CreatedAt: truthNow.Add(-time.Hour), Metadata: map[string]string{
			"mail.notify": "true", "mail.reader_session": "sess-a", "mail.ack_at": truthNow.Add(-time.Hour).Format(time.RFC3339),
			"mail.ack_session": "sess-a", "mail.ack_incarnation": "1", "mail.ack_kind": "injected",
		},
	}
	opts := truthOptions(t, truthConfig(), truthStore(mail, makeDispatchSessionBead("sess-a", "rig/worker-a", "active", nil)))
	verbs := map[string]func(dispatchScanOptions, bool, *bytes.Buffer, *bytes.Buffer) int{
		"gc mail status": func(o dispatchScanOptions, jsonOut bool, stdout, stderr *bytes.Buffer) int {
			return runMailStatus(o, "gc-1", jsonOut, stdout, stderr)
		},
		"gc mail sent": func(o dispatchScanOptions, jsonOut bool, stdout, stderr *bytes.Buffer) int {
			return runMailSent(o, false, "asker", jsonOut, stdout, stderr)
		},
	}
	for name, run := range verbs {
		var stdout, stderr bytes.Buffer
		if code := run(opts, false, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "acked") {
			t.Fatalf("%s = %d, stdout=%q stderr=%q; want the mail acknowledged", name, code, stdout.String(), stderr.String())
		}
		broken := opts
		broken.SessionStore = &failingReadStore{Store: opts.SessionStore, listErr: func(beads.ListQuery) error { return down }}
		for _, jsonOut := range []bool{false, true} {
			stdout.Reset()
			stderr.Reset()
			if code := run(broken, jsonOut, &stdout, &stderr); code == 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), down.Error()) {
				t.Errorf("%s with unreadable sessions (json %v) = %d, stdout=%q stderr=%q; want the failure and no state", name, jsonOut, code, stdout.String(), stderr.String())
			}
		}
	}
}
