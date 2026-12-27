package sling

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

type assignmentGuardExit struct{}

func (assignmentGuardExit) Error() string { return "assignment precondition failed" }
func (assignmentGuardExit) ExitCode() int { return 13 }

// Reassignment must work on bd's pre-revision schema without stealing a claim
// that arrives after the read. The runner models bd's atomic guard verdict.
func TestReassignBdAssignmentGuards(t *testing.T) {
	for _, tc := range []struct {
		name             string
		status           string
		claimDuringWrite bool
	}{
		{name: "open", status: "open"},
		{name: "deferred", status: "deferred"},
		{name: "blocked", status: "blocked"},
		{name: "intervening claim", status: "open", claimDuringWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := beads.Bead{ID: "bd-42", Status: tc.status, Assignee: "human", Metadata: map[string]string{"gc.work_outcome": "blocked", "gc.work_commit": "old", "unrelated": "keep"}}
			updates := 0
			store := beads.NewBdStore("/city", func(_, _ string, args ...string) ([]byte, error) {
				if slices.Contains(args, "--help") {
					return []byte("--if-assignee --if-status"), nil
				}
				if args[0] == "show" {
					return json.Marshal([]beads.Bead{state})
				}
				if args[0] != "update" {
					return nil, fmt.Errorf("unexpected bd command: %v", args)
				}
				updates++
				flag := func(name string) string {
					i := slices.Index(args, name)
					if i < 0 || i+1 == len(args) {
						t.Fatalf("missing %s in %v", name, args)
					}
					return args[i+1]
				}
				if got := flag("--if-status"); got != tc.status {
					t.Fatalf("raw status guard = %q, want %q", got, tc.status)
				}
				if got := flag("--if-assignee"); got != "human" {
					t.Fatalf("assignee guard = %q", got)
				}
				if tc.claimDuringWrite {
					state.Status, state.Assignee = "in_progress", "worker-session"
					return nil, assignmentGuardExit{}
				}
				state.Status, state.Assignee = flag("--status"), flag("--assignee")
				for _, key := range append(append([]string{}, ParkReleaseMetadataKeys...), "gc.work_outcome", "gc.work_commit") {
					if !slices.Contains(args, key+"=") {
						t.Errorf("missing atomic metadata clear %s in %v", key, args)
					}
					state.Metadata[key] = ""
				}
				return nil, nil
			})
			before, err := store.Get(state.ID)
			if err != nil {
				t.Fatal(err)
			}
			err = reopenForReassignInStore(store, state.ID, before, "", "sess-caller")
			if tc.claimDuringWrite {
				if err == nil {
					t.Fatal("reassignment succeeded over intervening claim")
				}
				if state.Status != "in_progress" || state.Assignee != "worker-session" || !reflect.DeepEqual(state.Metadata, before.Metadata) {
					t.Fatalf("claim or metadata overwritten: %+v", state)
				}
			} else if err != nil || state.Status != "open" || state.Assignee != "" || state.Metadata["gc.work_outcome"] != "" || state.Metadata["unrelated"] != "keep" {
				t.Fatalf("reassignment failed: state=%+v err=%v", state, err)
			}
			if updates != 1 {
				t.Errorf("updates = %d, want one guarded attempt", updates)
			}
		})
	}
}

func TestReassignBdValidatesCanonicalHold(t *testing.T) {
	for _, tc := range []struct{ name, status, deadline, wantErr string }{
		{name: "indefinite", status: "deferred"},
		{name: "expired", status: "deferred", deadline: "2000-01-01T00:00:00Z"},
		{name: "scheduled", status: "deferred", deadline: "2099-01-01T00:00:00Z", wantErr: "clear the scheduled deferral before reassignment"},
		{name: "closed", status: "closed", wantErr: "is closed"},
		{name: "claimed", status: "in_progress", wantErr: "in_progress"},
		{name: "invalid deadline", status: "deferred", deadline: "broken", wantErr: "parsing JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			store := beads.NewBdStore("/city", func(_, _ string, args ...string) ([]byte, error) {
				if slices.Contains(args, "--help") {
					return []byte("--if-assignee --if-status"), nil
				}
				if args[0] == "show" {
					row := map[string]string{"id": "bd-42", "status": tc.status, "assignee": "human"}
					if tc.deadline != "" {
						row["defer_until"] = tc.deadline
					}
					return json.Marshal([]map[string]string{row})
				}
				if args[0] != "update" {
					return nil, fmt.Errorf("unexpected bd command: %v", args)
				}
				writes++
				return nil, nil
			})
			// The optimized SQL projection exposes normalized status but may
			// omit deferral fields. The canonical read must govern the release.
			err := reopenForReassignInStore(store, "bd-42", beads.Bead{ID: "bd-42", Status: "open", Assignee: "human"}, "", "sess-caller")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || writes != 0 {
					t.Fatalf("error=%v writes=%d", err, writes)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("error=%v writes=%d", err, writes)
			}
		})
	}
}

// On a store that guards the assignment and not the revision, a run-record value
// written after the first read is the one the release clears, so it is the one the
// reassign log has to keep.
func TestReassignBdLogKeepsTheValueItClears(t *testing.T) {
	row := beads.Bead{ID: "bd-42", Status: "open", Assignee: "human", Metadata: map[string]string{
		beadmeta.OutcomeMetadataKey:      "pass",
		beadmeta.FailureClassMetadataKey: "written-later",
	}}
	var written []string
	store := beads.NewBdStore("/city", func(_, _ string, args ...string) ([]byte, error) {
		switch {
		case slices.Contains(args, "--help"):
			return []byte("--if-assignee --if-status"), nil
		case args[0] == "show":
			return json.Marshal([]beads.Bead{row})
		case args[0] == "update":
			written = args
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected bd command: %v", args)
	})
	firstRead := beads.Bead{ID: "bd-42", Status: "open", Assignee: "human", Metadata: map[string]string{beadmeta.OutcomeMetadataKey: "fail"}}
	if err := reopenForReassignInStore(store, "bd-42", firstRead, "", "sess-caller"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{beadmeta.OutcomeMetadataKey + "=", beadmeta.FailureClassMetadataKey + "="} {
		if !slices.Contains(written, want) {
			t.Errorf("bd update %q does not clear %s", written, want)
		}
	}
	const wantLine = ` reassigned by sess-caller; cleared assignee="human" gc.outcome="pass" gc.failure_class="written-later"`
	if !slices.ContainsFunc(written, func(arg string) bool {
		return strings.HasPrefix(arg, beadmeta.ReassignLogMetadataKey+"=") && strings.HasSuffix(arg, wantLine)
	}) {
		t.Errorf("bd update %q does not log %q in the same command", written, wantLine)
	}
}

// The old holder's name goes out in the one guarded bd command that empties the
// assignee, whether that bd checks the revision or only status and assignee: a
// refused release logs nothing, and one that lands cannot lose the name.
func TestReassignBdNamesTheHolderInTheReleasingWrite(t *testing.T) {
	for _, tc := range []struct {
		name, help string
		flags      map[string]string
	}{
		{"revision", "--if-revision", map[string]string{"--if-revision": "7", "--assignee": ""}},
		{"status and assignee", "--if-assignee --if-status", map[string]string{"--if-status": "open", "--if-assignee": "human", "--assignee": ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := beads.Bead{ID: "bd-42", Status: "open", Assignee: "human", Revision: 7}
			var updates [][]string
			store := beads.NewBdStore("/city", func(_, _ string, args ...string) ([]byte, error) {
				switch {
				case slices.Contains(args, "--help"):
					return []byte(tc.help), nil
				case slices.Contains(args, "show"):
					return json.Marshal([]beads.Bead{row})
				case slices.Contains(args, "update"):
					updates = append(updates, args)
					return nil, nil
				}
				return nil, fmt.Errorf("unexpected bd command: %v", args)
			})
			if err := reopenForReassignInStore(store, row.ID, row, "", "sess-caller"); err != nil {
				t.Fatal(err)
			}
			if len(updates) != 1 {
				t.Fatalf("bd updates = %q, want one", updates)
			}
			for flag, want := range tc.flags {
				if i := slices.Index(updates[0], flag); i < 0 || i+1 == len(updates[0]) || updates[0][i+1] != want {
					t.Errorf("bd update %q lacks %s %q", updates[0], flag, want)
				}
			}
			const wantLine = ` reassigned by sess-caller; cleared assignee="human"`
			if !slices.ContainsFunc(updates[0], func(arg string) bool {
				return strings.HasPrefix(arg, beadmeta.ReassignLogMetadataKey+"=") && strings.HasSuffix(arg, wantLine)
			}) {
				t.Errorf("bd update %q does not log %q", updates[0], wantLine)
			}
		})
	}
}
