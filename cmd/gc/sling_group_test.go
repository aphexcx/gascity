package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/git"
)

type slingGroupTestFixture struct {
	cityDir    string
	rigDir     string
	cityStore  beads.Store
	rigStore   beads.Store
	worktrees  map[string]string
	branches   map[string]string
	gitEnabled bool
}

func setupSlingGroupTestCity(t *testing.T, confirmOn bool, withGroups bool, withGitWorktrees bool, claimBound string) *slingGroupTestFixture {
	t.Helper()
	configureIsolatedRuntimeEnv(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")
	stubSlingPoke(t, func(string) error { return nil })

	cityDir := t.TempDir()
	rigDir := filepath.Join(cityDir, "rig")
	if err := os.MkdirAll(rigDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(rig): %v", err)
	}
	if err := ensureScopedFileStoreLayout(cityDir); err != nil {
		t.Fatalf("ensureScopedFileStoreLayout: %v", err)
	}
	if err := ensurePersistedScopeLocalFileStore(cityDir); err != nil {
		t.Fatalf("ensurePersistedScopeLocalFileStore(city): %v", err)
	}
	if err := ensurePersistedScopeLocalFileStore(rigDir); err != nil {
		t.Fatalf("ensurePersistedScopeLocalFileStore(rig): %v", err)
	}

	worktrees := make(map[string]string)
	branches := make(map[string]string)
	if withGitWorktrees {
		wtRoot := filepath.Join(cityDir, "wt")
		if err := os.MkdirAll(wtRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, lane := range []string{"worker-a", "worker-b", "worker-c", "worker-other"} {
			wtPath := filepath.Join(wtRoot, lane)
			if err := os.MkdirAll(wtPath, 0o755); err != nil {
				t.Fatal(err)
			}
			worktrees["rig/"+lane] = wtPath
		}
		prevList := slingGroupListWorktrees
		slingGroupListWorktrees = func(string) ([]git.Worktree, error) {
			out := []git.Worktree{{Path: rigDir, Branch: "main"}}
			for _, lane := range []string{"worker-a", "worker-b", "worker-c", "worker-other"} {
				qn := "rig/" + lane
				out = append(out, git.Worktree{
					Path:   worktrees[qn],
					Branch: branches[qn],
				})
			}
			return out, nil
		}
		t.Cleanup(func() { slingGroupListWorktrees = prevList })
	}

	var b strings.Builder
	b.WriteString(builtinImportsTOML("core"))
	b.WriteString("\n[workspace]\nprefix = \"ct\"\n\n")
	b.WriteString("[beads]\nprovider = \"file\"\n\n")
	if confirmOn {
		if claimBound == "" {
			claimBound = "80ms"
		}
		fmt.Fprintf(&b, "[dispatch]\nconfirm = \"on\"\nclaim_bound = %q\n\n", claimBound)
	}
	b.WriteString("[[rigs]]\nname = \"rig\"\nprefix = \"gc\"\n\n")
	for _, lane := range []string{"worker-a", "worker-b", "worker-c", "worker-other"} {
		fmt.Fprintf(&b, "[[agent]]\nname = %q\ndir = \"rig\"\nmax_active_sessions = 1\n", lane)
		if wtPath, ok := worktrees["rig/"+lane]; ok {
			fmt.Fprintf(&b, "work_dir = %q\n", wtPath)
		}
		b.WriteString("\n")
	}
	if withGroups {
		b.WriteString("[[lane_group]]\nname = \"builders\"\nlanes = [\"rig/worker-a\", \"rig/worker-b\", \"rig/worker-c\"]\n")
	}

	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(b.String()), 0o644); err != nil {
		t.Fatalf("WriteFile(city.toml): %v", err)
	}
	siteToml := fmt.Sprintf("workspace_name = \"group-demo\"\nworkspace_prefix = \"ct\"\n\n[[rig]]\nname = \"rig\"\npath = %q\n", rigDir)
	if err := os.WriteFile(filepath.Join(cityDir, ".gc", "site.toml"), []byte(siteToml), 0o644); err != nil {
		t.Fatalf("WriteFile(site.toml): %v", err)
	}
	writeBuiltinImportsLock(t, cityDir, "core")

	t.Chdir(cityDir)
	t.Setenv("GC_CITY", cityDir)
	t.Setenv("GC_CITY_PATH", cityDir)
	origCityFlag := cityFlag
	origRigFlag := rigFlag
	cityFlag = cityDir
	rigFlag = ""
	t.Cleanup(func() {
		cityFlag = origCityFlag
		rigFlag = origRigFlag
	})

	cityStore, err := openStoreAtForCity(cityDir, cityDir)
	if err != nil {
		t.Fatalf("openStoreAtForCity(city): %v", err)
	}
	t.Cleanup(func() { _ = closeBeadStoreHandle(cityStore) })
	rigStore, err := openStoreAtForCity(rigDir, cityDir)
	if err != nil {
		t.Fatalf("openStoreAtForCity(rig): %v", err)
	}
	t.Cleanup(func() { _ = closeBeadStoreHandle(rigStore) })

	return &slingGroupTestFixture{
		cityDir:    cityDir,
		rigDir:     rigDir,
		cityStore:  cityStore,
		rigStore:   rigStore,
		worktrees:  worktrees,
		branches:   branches,
		gitEnabled: withGitWorktrees,
	}
}

func (f *slingGroupTestFixture) createTask(t *testing.T, title, status, assignee string, meta map[string]string) beads.Bead {
	t.Helper()
	b, err := f.rigStore.Create(beads.Bead{
		Title:    title,
		Type:     "task",
		Assignee: assignee,
		Metadata: meta,
	})
	if err != nil {
		t.Fatalf("rigStore.Create(%q): %v", title, err)
	}
	if status != "" && status != "open" {
		st := status
		if err := f.rigStore.Update(b.ID, beads.UpdateOpts{Status: &st}); err != nil {
			t.Fatalf("rigStore.Update(%s, status=%s): %v", b.ID, status, err)
		}
		b.Status = status
	}
	return b
}

func (f *slingGroupTestFixture) createSession(t *testing.T, template, state string) beads.Bead {
	t.Helper()
	meta := map[string]string{
		"template":   template,
		"alias":      template,
		"agent_name": template,
		"state":      state,
	}
	if wtPath, ok := f.worktrees[template]; ok {
		meta["work_dir"] = wtPath
	}
	s, err := f.cityStore.Create(beads.Bead{
		Title:    template,
		Type:     "session",
		Labels:   []string{"gc:session"},
		Metadata: meta,
	})
	if err != nil {
		t.Fatalf("cityStore.Create(session %s): %v", template, err)
	}
	return s
}

func (f *slingGroupTestFixture) checkoutBranch(t *testing.T, lane, branch string) {
	t.Helper()
	if _, ok := f.worktrees[lane]; !ok {
		t.Fatalf("no worktree configured for lane %q", lane)
	}
	f.branches[lane] = branch
}

func (f *slingGroupTestFixture) reloadRigBead(t *testing.T, id string) beads.Bead {
	t.Helper()
	st, err := openStoreAtForCity(f.rigDir, f.cityDir)
	if err != nil {
		t.Fatalf("reopen rig store: %v", err)
	}
	defer func() { _ = closeBeadStoreHandle(st) }()
	b, err := st.Get(id)
	if err != nil {
		t.Fatalf("rigStore.Get(%s): %v", id, err)
	}
	return b
}

func TestSlingGroupPicksFirstFreeLane(t *testing.T) {
	t.Run("picks first free lane skipping in_progress and routed-waiting lanes and waits for claim", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, false, "400ms")

		// worker-a holds an in-progress ticket via a live session.
		sessA := f.createSession(t, "rig/worker-a", "active")
		beadA := f.createTask(t, "active task on a", "in_progress", sessA.ID, map[string]string{
			beadmeta.RoutedToMetadataKey:  "rig/worker-a",
			beadmeta.SessionIDMetadataKey: sessA.ID,
		})
		if err := f.cityStore.SetMetadata(sessA.ID, beadmeta.CurrentClaimBeadIDMetadataKey, beadA.ID); err != nil {
			t.Fatal(err)
		}

		// worker-b has no live claim, but has an open ticket routed and waiting — NOT free.
		beadWait := f.createTask(t, "waiting task on b", "open", "", map[string]string{
			beadmeta.RoutedToMetadataKey: "rig/worker-b",
		})
		_ = f.createSession(t, "rig/worker-b", "asleep")

		// worker-c is free (live idle session).
		sessC := f.createSession(t, "rig/worker-c", "active")
		beadNew := f.createTask(t, "new group task", "open", "", nil)

		// Simulate worker-c claiming beadNew immediately after routing pokes the controller.
		stubSlingPoke(t, func(string) error {
			st, err := openStoreAtForCity(f.rigDir, f.cityDir)
			if err != nil {
				return err
			}
			defer func() { _ = closeBeadStoreHandle(st) }()
			b, getErr := st.Get(beadNew.ID)
			if getErr == nil && b.Metadata[beadmeta.RoutedToMetadataKey] == "rig/worker-c" {
				inProg := "in_progress"
				assignee := sessC.ID
				_ = st.Update(beadNew.ID, beads.UpdateOpts{Status: &inProg, Assignee: &assignee})
				_ = st.SetMetadata(beadNew.ID, beadmeta.SessionIDMetadataKey, sessC.ID)
				if cs, csErr := openStoreAtForCity(f.cityDir, f.cityDir); csErr == nil {
					_ = cs.SetMetadata(sessC.ID, beadmeta.CurrentClaimBeadIDMetadataKey, beadNew.ID)
					_ = closeBeadStoreHandle(cs)
				}
			}
			return nil
		})

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", beadNew.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)

		if code != 0 {
			t.Fatalf("cmdSling(builders, %s) exit = %d, want 0; stdout=%q stderr=%q", beadNew.ID, code, stdout.String(), stderr.String())
		}
		gotOut := stdout.String()
		for _, want := range []string{
			"picked: lane rig/worker-c of builders",
			"rig/worker-a holds " + beadA.ID,
			"rig/worker-b holds " + beadWait.ID,
			"claimed: " + beadNew.ID + " by " + sessC.ID,
		} {
			if !strings.Contains(gotOut, want) {
				t.Errorf("stdout missing %q:\n%s", want, gotOut)
			}
		}
		routed := f.reloadRigBead(t, beadNew.ID)
		if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-c" {
			t.Fatalf("gc.routed_to = %q, want rig/worker-c", got)
		}
	})

	t.Run("every lane busy reads as queued with each lane ticket and returns immediately", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, false, "10s")

		sessA := f.createSession(t, "rig/worker-a", "active")
		beadA := f.createTask(t, "active a", "in_progress", sessA.ID, map[string]string{
			beadmeta.RoutedToMetadataKey:  "rig/worker-a",
			beadmeta.SessionIDMetadataKey: sessA.ID,
		})
		if err := f.cityStore.SetMetadata(sessA.ID, beadmeta.CurrentClaimBeadIDMetadataKey, beadA.ID); err != nil {
			t.Fatal(err)
		}

		beadB := f.createTask(t, "waiting b", "open", "", map[string]string{
			beadmeta.RoutedToMetadataKey: "rig/worker-b",
		})

		sessC := f.createSession(t, "rig/worker-c", "active")
		beadC := f.createTask(t, "active c", "in_progress", sessC.ID, map[string]string{
			beadmeta.RoutedToMetadataKey:  "rig/worker-c",
			beadmeta.SessionIDMetadataKey: sessC.ID,
		})
		if err := f.cityStore.SetMetadata(sessC.ID, beadmeta.CurrentClaimBeadIDMetadataKey, beadC.ID); err != nil {
			t.Fatal(err)
		}

		beadNew := f.createTask(t, "queued task", "open", "", nil)

		start := time.Now()
		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", beadNew.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		elapsed := time.Since(start)

		if code != 3 {
			t.Fatalf("cmdSling(builders, %s) exit = %d, want 3 (queued); stdout=%q stderr=%q", beadNew.ID, code, stdout.String(), stderr.String())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("all-busy group sling waited %v, want immediate return", elapsed)
		}
		gotOut := stdout.String()
		for _, want := range []string{
			"queued:",
			beadNew.ID,
			"builders",
			"rig/worker-a holds " + beadA.ID,
			"rig/worker-b holds " + beadB.ID,
			"rig/worker-c holds " + beadC.ID,
		} {
			if !strings.Contains(gotOut, want) {
				t.Errorf("stdout missing %q:\n%s", want, gotOut)
			}
		}
		routed := f.reloadRigBead(t, beadNew.ID)
		if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-a" {
			t.Fatalf("gc.routed_to = %q, want fallback lane rig/worker-a", got)
		}
	})

	t.Run("json output for group sling emits valid json with picked target", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, false, "40ms")
		beadNew := f.createTask(t, "json group task", "open", "", nil)

		defer setSlingConfirmFlags(false, true)()
		var stdout, stderr bytes.Buffer
		code := cmdSlingWithJSON([]string{"builders", beadNew.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", true, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("cmdSlingWithJSON(builders, %s) exit = %d, want 0; stdout=%q stderr=%q", beadNew.ID, code, stdout.String(), stderr.String())
		}
		var payload slingJSONResult
		if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &payload); err != nil {
			t.Fatalf("json.Unmarshal(%q): %v", stdout.String(), err)
		}
		if payload.Target != "rig/worker-a" {
			t.Fatalf("json target = %q, want rig/worker-a", payload.Target)
		}
		if payload.Claim == nil {
			t.Fatalf("json claim = nil, want non-nil claim object")
		}
		if payload.Claim.Group != "builders" {
			t.Fatalf("json claim.group = %q, want builders", payload.Claim.Group)
		}
	})

	t.Run("skips held lane and wakes asleep free lane", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, false, "40ms")

		// worker-a is held until the future; worker-b is asleep (drained) and free.
		heldUntil := time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339)
		sessA := f.createSession(t, "rig/worker-a", "asleep")
		if err := f.cityStore.SetMetadata(sessA.ID, "held_until", heldUntil); err != nil {
			t.Fatal(err)
		}
		sessB := f.createSession(t, "rig/worker-b", "asleep")
		if err := f.cityStore.SetMetadata(sessB.ID, "sleep_reason", "drained"); err != nil {
			t.Fatal(err)
		}
		beadNew := f.createTask(t, "wake asleep picked lane", "open", "", nil)

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", beadNew.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 3 {
			t.Fatalf("cmdSling(builders, %s) exit = %d, want 3 (asleep unclaimed); stdout=%q stderr=%q", beadNew.ID, code, stdout.String(), stderr.String())
		}
		gotOut := stdout.String()
		for _, want := range []string{"picked: lane rig/worker-b of builders", "rig/worker-a is held", "wake requested"} {
			if !strings.Contains(gotOut, want) {
				t.Errorf("stdout missing %q:\n%s", want, gotOut)
			}
		}
		cs, err := openStoreAtForCity(f.cityDir, f.cityDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(cs) }()
		gotSessB, err := cs.Get(sessB.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotSessB.Metadata["wake_request"] != "explicit" {
			t.Fatalf("picked asleep lane wake_request = %q, want explicit", gotSessB.Metadata["wake_request"])
		}
		if gotSessB.Metadata["sleep_reason"] != "drained" {
			t.Fatalf("picked asleep lane sleep_reason = %q, want drained", gotSessB.Metadata["sleep_reason"])
		}
		gotSessA, err := cs.Get(sessA.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotSessA.Metadata["wake_request"] != "" {
			t.Fatalf("held lane wake_request = %q, want empty", gotSessA.Metadata["wake_request"])
		}
	})

	t.Run("not-ready ticket slung to group is refused before routing without printing picked", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, false, "40ms")
		held, err := f.rigStore.Create(beads.Bead{
			Title:  "held task",
			Type:   "task",
			Labels: []string{beadmeta.HoldExternalLabel},
		})
		if err != nil {
			t.Fatalf("rigStore.Create(held): %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", held.ID}, false, false, false, "", nil, "", false, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 2 {
			t.Fatalf("cmdSling(builders, %s) exit = %d, want 2; stdout=%q stderr=%q", held.ID, code, stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), "picked:") {
			t.Fatalf("not-ready group sling printed picked line:\n%s", stdout.String())
		}
		if !strings.Contains(stdout.String(), "not slung:") || !strings.Contains(stdout.String(), beadmeta.HoldExternalLabel) {
			t.Fatalf("not-ready group sling stdout = %q, want not slung naming %s", stdout.String(), beadmeta.HoldExternalLabel)
		}
		after := f.reloadRigBead(t, held.ID)
		if after.Metadata[beadmeta.RoutedToMetadataKey] != "" {
			t.Fatalf("not-ready group sling routed bead to %q", after.Metadata[beadmeta.RoutedToMetadataKey])
		}
	})
}

// A lane of a group is judged by the sessions that take its work, as the same lane is by
// name. Beside the seat that has the lane's own name, a session opened by hand is none:
// what it holds does not make the lane busy, and the seat gets its wake.
func TestSlingGroupJudgesALaneByItsSeats(t *testing.T) {
	until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	const lanes = `
[[agent]]
name = "pool"
dir = "rig"
max_active_sessions = 2

[[named_session]]
template = "pool"
dir = "rig"
mode = "always"

[[lane_group]]
name = "solo"
lanes = ["rig/pool"]

[[lane_group]]
name = "pair"
lanes = ["rig/pool", "rig/worker-a"]
`
	for _, tc := range []struct {
		name   string
		target string
		seat   map[string]string // what the record of the seat says beside
		byHand map[string]string // the same of the session opened by hand
		routed bool              // the work that one holds is routed to the lane
		picked string            // the lane that gets the ticket
		line   string            // what a sling to a group says first
		woken  bool              // the seat gets a wake, with the switch on
	}{
		{name: "the lane by name, for comparison", target: "rig/pool", picked: "rig/pool", woken: true},
		{name: "the only lane of a group", target: "solo", picked: "rig/pool", line: "picked: lane rig/pool of solo\n", woken: true},
		{name: "the first lane of a group", target: "pair", picked: "rig/pool", line: "picked: lane rig/pool of pair\n", woken: true},
		{
			name: "a held session opened by hand", target: "pair", byHand: map[string]string{"state": "asleep", "held_until": until},
			picked: "rig/pool", line: "picked: lane rig/pool of pair\n", woken: true,
		},
		{
			name: "a held seat beside a session opened by hand that runs", target: "pair", seat: map[string]string{"held_until": until},
			picked: "rig/worker-a", line: "picked: lane rig/worker-a of pair (rig/pool is held)\n",
		},
		{
			name: "work of the lane that is under way", target: "pair", routed: true,
			picked: "rig/worker-a", line: "picked: lane rig/worker-a of pair (rig/pool holds ",
		},
	} {
		for _, confirm := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, confirm %v", tc.name, confirm), func(t *testing.T) {
				f := setupSlingGroupTestCity(t, confirm, true, false, "")
				path := filepath.Join(f.cityDir, "city.toml")
				city, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append(city, lanes...), 0o600); err != nil {
					t.Fatal(err)
				}
				seat := truthCreate(t, f.cityStore, truthNamed("", "rig/pool", "asleep", tc.seat))
				byHand := truthCreate(t, f.cityStore, truthByHand("active", tc.byHand))
				var route string
				if tc.routed {
					route = "rig/pool"
				}
				held := f.createTask(t, "separate work", "in_progress", byHand.ID, map[string]string{beadmeta.SessionIDMetadataKey: byHand.ID, beadmeta.RoutedToMetadataKey: route})
				if err := f.cityStore.SetMetadata(byHand.ID, beadmeta.CurrentClaimBeadIDMetadataKey, held.ID); err != nil {
					t.Fatal(err)
				}
				ticket := f.createTask(t, "fresh", "open", "", nil)
				defer setSlingConfirmFlags(false, true)()
				var stdout, stderr bytes.Buffer
				code := cmdSling([]string{tc.target, ticket.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
				if got := f.reloadRigBead(t, ticket.ID).Metadata[beadmeta.RoutedToMetadataKey]; code != 0 || got != tc.picked || !strings.Contains(stdout.String(), tc.line) {
					t.Errorf("gc sling %s --no-wait = %d, %q %q, routed to %q; want 0, %q and %s", tc.target, code, stdout.String(), stderr.String(), got, tc.line, tc.picked)
				}
				for id, want := range map[string]bool{seat.ID: tc.woken && confirm, byHand.ID: false} {
					cityStore, err := openStoreAtForCity(f.cityDir, f.cityDir)
					if err != nil {
						t.Fatal(err)
					}
					b, err := cityStore.Get(id)
					if err := errors.Join(err, closeBeadStoreHandle(cityStore)); err != nil {
						t.Fatal(err)
					}
					if got := b.Metadata["wake_request"] != ""; got != want {
						t.Errorf("wake requested of %s (%s) = %v, want %v", id, b.Metadata["alias"], got, want)
					}
				}
			})
		}
	}
}

func TestSlingGroupBranchWorktreeAffinity(t *testing.T) {
	t.Run("ticket whose branch a group lane worktree holds goes to that lane even when earlier lane is free", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, true, "50ms")

		beadRound := f.createTask(t, "round two task", "open", "", nil)
		// worker-a and worker-b are free, but worker-c's worktree holds beadRound's branch.
		f.checkoutBranch(t, "rig/worker-c", beadRound.ID)

		defer setSlingConfirmFlags(false, true)()
		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", beadRound.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("cmdSling(builders, %s) exit = %d, want 0; stdout=%q stderr=%q", beadRound.ID, code, stdout.String(), stderr.String())
		}
		gotOut := stdout.String()
		for _, want := range []string{
			"picked: lane rig/worker-c of builders",
			beadRound.ID,
		} {
			if !strings.Contains(gotOut, want) {
				t.Errorf("stdout missing %q:\n%s", want, gotOut)
			}
		}
		routed := f.reloadRigBead(t, beadRound.ID)
		if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-c" {
			t.Fatalf("gc.routed_to = %q, want rig/worker-c", got)
		}
	})

	t.Run("ticket with explicit gc.work_branch checked out in group lane goes to that lane", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, true, "50ms")

		beadCustom := f.createTask(t, "custom branch round", "open", "", map[string]string{
			beadmeta.WorkBranchMetadataKey: "feat/custom-round",
		})
		f.checkoutBranch(t, "rig/worker-b", "feat/custom-round")

		defer setSlingConfirmFlags(false, true)()
		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", beadCustom.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("cmdSling(builders, %s) exit = %d, want 0; stdout=%q stderr=%q", beadCustom.ID, code, stdout.String(), stderr.String())
		}
		routed := f.reloadRigBead(t, beadCustom.ID)
		if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-b" {
			t.Fatalf("gc.routed_to = %q, want rig/worker-b", got)
		}
		if !strings.Contains(stdout.String(), "picked: lane rig/worker-b of builders") || !strings.Contains(stdout.String(), "feat/custom-round") {
			t.Errorf("stdout missing branch pick explanation:\n%s", stdout.String())
		}
	})

	t.Run("ticket whose branch is held by a lane outside the group is refused with that lane name and writes nothing", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, true, "50ms")

		beadForeign := f.createTask(t, "foreign branch round", "open", "", nil)
		// worker-other is NOT in group "builders".
		f.checkoutBranch(t, "rig/worker-other", beadForeign.ID)

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", beadForeign.ID}, false, false, false, "", nil, "", false, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 2 {
			t.Fatalf("cmdSling(builders, %s) exit = %d, want 2 (refused); stdout=%q stderr=%q", beadForeign.ID, code, stdout.String(), stderr.String())
		}
		gotOut := stdout.String()
		for _, want := range []string{"not slung:", beadForeign.ID, "rig/worker-other", "builders"} {
			if !strings.Contains(gotOut, want) {
				t.Errorf("refusal stdout missing %q:\n%s", want, gotOut)
			}
		}
		after := f.reloadRigBead(t, beadForeign.ID)
		if got := after.Metadata[beadmeta.RoutedToMetadataKey]; got != "" {
			t.Fatalf("refused sling wrote gc.routed_to=%q, want empty", got)
		}
		if got := after.Metadata[beadmeta.DispatchAtMetadataKey]; got != "" {
			t.Fatalf("refused sling wrote gc.dispatch_at=%q, want empty", got)
		}
		// Verify no auto-convoy was created.
		st, err := openStoreAtForCity(f.rigDir, f.cityDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(st) }()
		all, err := st.List(beads.ListQuery{AllowScan: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range all {
			if b.Type == "convoy" {
				t.Fatalf("refused sling created convoy %s", b.ID)
			}
		}
	})

	t.Run("whole-token branch matching does not collide on prefix", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, true, "50ms")

		beadOne := f.createTask(t, "prefix test", "open", "", nil)
		// Checkout a branch that extends beadOne.ID with extra digits (not a whole token).
		f.checkoutBranch(t, "rig/worker-other", beadOne.ID+"0")

		defer setSlingConfirmFlags(false, true)()
		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", beadOne.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("cmdSling(builders, %s) exit = %d, want 0 (not confused with %s0); stdout=%q stderr=%q", beadOne.ID, code, beadOne.ID, stdout.String(), stderr.String())
		}
		routed := f.reloadRigBead(t, beadOne.ID)
		if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-a" {
			t.Fatalf("gc.routed_to = %q, want rig/worker-a", got)
		}
	})

	t.Run("branch held by busy group lane still routes back to that lane instead of moving to a free sibling", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, true, "10s")

		// worker-a is free, worker-b holds another active ticket AND holds beadRound's branch.
		sessB := f.createSession(t, "rig/worker-b", "active")
		beadOther := f.createTask(t, "active other task", "in_progress", sessB.ID, map[string]string{
			beadmeta.RoutedToMetadataKey:  "rig/worker-b",
			beadmeta.SessionIDMetadataKey: sessB.ID,
		})
		if err := f.cityStore.SetMetadata(sessB.ID, beadmeta.CurrentClaimBeadIDMetadataKey, beadOther.ID); err != nil {
			t.Fatal(err)
		}
		beadRound := f.createTask(t, "round on busy lane", "open", "", nil)
		f.checkoutBranch(t, "rig/worker-b", beadRound.ID)

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", beadRound.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 3 {
			t.Fatalf("cmdSling(builders, %s) exit = %d, want 3 (queued on branch holder); stdout=%q stderr=%q", beadRound.ID, code, stdout.String(), stderr.String())
		}
		routed := f.reloadRigBead(t, beadRound.ID)
		if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-b" {
			t.Fatalf("gc.routed_to = %q, want rig/worker-b (branch holder)", got)
		}
		gotOut := stdout.String()
		for _, want := range []string{"picked: lane rig/worker-b of builders", "holds branch " + beadRound.ID, "queued: " + beadRound.ID + " behind " + beadOther.ID} {
			if !strings.Contains(gotOut, want) {
				t.Errorf("stdout missing %q:\n%s", want, gotOut)
			}
		}
	})

	t.Run("json refusal when branch is held outside group names holding lane", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, true, "50ms")
		beadForeign := f.createTask(t, "json foreign branch", "open", "", nil)
		f.checkoutBranch(t, "rig/worker-other", beadForeign.ID)

		var stdout, stderr bytes.Buffer
		code := cmdSlingWithJSON([]string{"builders", beadForeign.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", true, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("cmdSlingWithJSON(builders, %s) exit = %d, want 2; stdout=%q stderr=%q", beadForeign.ID, code, stdout.String(), stderr.String())
		}
		var payload slingJSONResult
		if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &payload); err != nil {
			t.Fatalf("json.Unmarshal(%q): %v", stdout.String(), err)
		}
		if payload.Success || payload.Routed {
			t.Fatalf("refused json payload = %+v, want success=false routed=false", payload)
		}
		if payload.Claim == nil || payload.Claim.State != "not_slung" || payload.Claim.Reason != "branch_held" || payload.Claim.Behind != "rig/worker-other" {
			t.Fatalf("refused json claim = %+v, want not_slung/branch_held/rig/worker-other", payload.Claim)
		}
	})
}

func TestSlingNamedLaneNeverMovedWithGroupListed(t *testing.T) {
	t.Run("confirm on: named sling stays on busy lane even when group sibling is free", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, false, "10s")

		sessA := f.createSession(t, "rig/worker-a", "active")
		beadA := f.createTask(t, "held on a", "in_progress", sessA.ID, map[string]string{
			beadmeta.RoutedToMetadataKey:  "rig/worker-a",
			beadmeta.SessionIDMetadataKey: sessA.ID,
		})
		if err := f.cityStore.SetMetadata(sessA.ID, beadmeta.CurrentClaimBeadIDMetadataKey, beadA.ID); err != nil {
			t.Fatal(err)
		}
		// worker-b and worker-c in group "builders" are completely free.
		beadNamed := f.createTask(t, "named lane task", "open", "", nil)

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"rig/worker-a", beadNamed.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 3 {
			t.Fatalf("cmdSling(rig/worker-a, %s) exit = %d, want 3 (queued on named lane); stdout=%q stderr=%q", beadNamed.ID, code, stdout.String(), stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("cmdSling(rig/worker-a, %s) stderr = %q, want empty", beadNamed.ID, stderr.String())
		}
		routed := f.reloadRigBead(t, beadNamed.ID)
		if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-a" {
			t.Fatalf("named lane sling moved target to %q, want rig/worker-a", got)
		}
		if strings.Contains(stdout.String(), "picked:") || strings.Contains(stdout.String(), "rig/worker-b") {
			t.Fatalf("named lane sling unexpectedly showed group pick:\n%s", stdout.String())
		}
		if !strings.Contains(stdout.String(), "queued: "+beadNamed.ID+" behind "+beadA.ID) {
			t.Fatalf("stdout = %q, want queued behind %s", stdout.String(), beadA.ID)
		}
	})

	t.Run("confirm off: named sling with group listed preserves exact base bytes and writes no dispatch keys", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, true, false, "")
		beadNamed := f.createTask(t, "named switch-off task", "open", "", nil)

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"rig/worker-a", beadNamed.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("cmdSling(rig/worker-a, %s) exit = %d, want 0; stderr=%q", beadNamed.ID, code, stderr.String())
		}
		wantOut := fmt.Sprintf("Slung %s → rig/worker-a\n", beadNamed.ID)
		if stdout.String() != wantOut {
			t.Fatalf("stdout = %q, want %q", stdout.String(), wantOut)
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
		routed := f.reloadRigBead(t, beadNamed.ID)
		if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-a" {
			t.Fatalf("gc.routed_to = %q, want rig/worker-a", got)
		}
		if got := routed.Metadata[beadmeta.DispatchAtMetadataKey]; got != "" {
			t.Fatalf("switch-off sling wrote gc.dispatch_at=%q, want empty", got)
		}
	})
}
