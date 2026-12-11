package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/git"
	"github.com/gastownhall/gascity/internal/session"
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
		var env map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &env); err != nil {
			t.Fatalf("json.Unmarshal(%q): %v", stdout.String(), err)
		}
		if okVal, _ := env["ok"].(bool); okVal {
			t.Fatalf("refused json payload = %+v, want ok=false", env)
		}
		errObj, _ := env["error"].(map[string]any)
		if errObj == nil || errObj["code"] != "branch_held" || !strings.Contains(fmt.Sprint(errObj["message"]), "rig/worker-other") {
			t.Fatalf("refused json error = %+v, want branch_held naming rig/worker-other", errObj)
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

func TestT5Codex2RepeatGroupSlingPreservesLiveHolderRoute(t *testing.T) {
	t.Run("confirm off: repeat group sling of live-claimed ticket keeps holder route", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, true, false, "")
		sessB := f.createSession(t, "rig/worker-b", "active")
		held := f.createTask(t, "held ticket without worktree branch", "in_progress", "rig/worker-b", map[string]string{
			beadmeta.RoutedToMetadataKey:  "rig/worker-b",
			beadmeta.SessionIDMetadataKey: sessB.ID,
		})
		if err := f.cityStore.SetMetadata(sessB.ID, beadmeta.CurrentClaimBeadIDMetadataKey, held.ID); err != nil {
			t.Fatal(err)
		}

		// rig/worker-a is completely idle and first in group "builders".
		var stdout, stderr bytes.Buffer
		_ = cmdSling([]string{"builders", held.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)

		got := f.reloadRigBead(t, held.ID)
		if routed := got.Metadata[beadmeta.RoutedToMetadataKey]; routed != "rig/worker-b" {
			t.Fatalf("repeat group sling moved gc.routed_to from rig/worker-b to %q (stdout=%q stderr=%q)", routed, stdout.String(), stderr.String())
		}
	})

	t.Run("confirm on: repeat group sling of live-claimed ticket keeps holder route", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, false, "120ms")
		sessB := f.createSession(t, "rig/worker-b", "active")
		held := f.createTask(t, "held ticket confirm on", "in_progress", "rig/worker-b", map[string]string{
			beadmeta.RoutedToMetadataKey:  "rig/worker-b",
			beadmeta.SessionIDMetadataKey: sessB.ID,
		})
		if err := f.cityStore.SetMetadata(sessB.ID, beadmeta.CurrentClaimBeadIDMetadataKey, held.ID); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		_ = cmdSling([]string{"builders", held.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)

		got := f.reloadRigBead(t, held.ID)
		if routed := got.Metadata[beadmeta.RoutedToMetadataKey]; routed != "rig/worker-b" {
			t.Fatalf("confirm-on repeat group sling moved gc.routed_to from rig/worker-b to %q (stdout=%q stderr=%q)", routed, stdout.String(), stderr.String())
		}
	})

	t.Run("outside-group live holder refuses and preserves route", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, true, false, "")
		sessOther := f.createSession(t, "rig/worker-other", "active")
		held := f.createTask(t, "held outside group", "in_progress", "rig/worker-other", map[string]string{
			beadmeta.RoutedToMetadataKey:  "rig/worker-other",
			beadmeta.SessionIDMetadataKey: sessOther.ID,
		})
		if err := f.cityStore.SetMetadata(sessOther.ID, beadmeta.CurrentClaimBeadIDMetadataKey, held.ID); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", held.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 2 {
			t.Fatalf("outside-group live holder exit = %d, want 2 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		got := f.reloadRigBead(t, held.ID)
		if routed := got.Metadata[beadmeta.RoutedToMetadataKey]; routed != "rig/worker-other" {
			t.Fatalf("outside-group live holder moved gc.routed_to to %q, want rig/worker-other", routed)
		}
	})
}

func TestT5Codex1ConvoySlungToGroupAppliesChildBranchAffinity(t *testing.T) {
	t.Run("convoy with child branch outside group is refused and routes nothing", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, true, true, "")
		convoy, err := f.rigStore.Create(beads.Bead{Title: "batch convoy", Type: "convoy"})
		if err != nil {
			t.Fatal(err)
		}
		child, err := f.rigStore.Create(beads.Bead{Title: "child task", Type: "task", ParentID: convoy.ID})
		if err != nil {
			t.Fatal(err)
		}
		// Outside-group lane holds child's branch.
		f.checkoutBranch(t, "rig/worker-other", child.ID)

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", convoy.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 2 {
			t.Fatalf("convoy sling with outside-group child branch exit = %d, want 2; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "rig/worker-other") {
			t.Fatalf("refusal stdout missing holding lane rig/worker-other: %q", stdout.String())
		}
		after := f.reloadRigBead(t, child.ID)
		if got := after.Metadata[beadmeta.RoutedToMetadataKey]; got != "" {
			t.Fatalf("refused convoy sling routed child to %q, want empty", got)
		}
	})

	t.Run("convoy with child branch in group routes to branch-holding group lane", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, true, true, "")
		convoy, err := f.rigStore.Create(beads.Bead{Title: "in-group convoy", Type: "convoy"})
		if err != nil {
			t.Fatal(err)
		}
		child, err := f.rigStore.Create(beads.Bead{Title: "child task", Type: "task", ParentID: convoy.ID})
		if err != nil {
			t.Fatal(err)
		}
		// worker-a is free, worker-c holds child's branch.
		f.checkoutBranch(t, "rig/worker-c", child.ID)

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", convoy.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("convoy sling exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		after := f.reloadRigBead(t, child.ID)
		if got := after.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-c" {
			t.Fatalf("convoy child gc.routed_to = %q, want rig/worker-c (branch holder)", got)
		}
	})
}

func TestT5Codex3BranchAffinityAndDefaultsScopedPerRepository(t *testing.T) {
	t.Run("another rig default branch does not mask explicit gc.work_branch in ticket rig", func(t *testing.T) {
		cityDir := t.TempDir()
		rig1Dir := filepath.Join(cityDir, "rig1")
		rig2Dir := filepath.Join(cityDir, "rig2")
		wtB := filepath.Join(cityDir, "wt", "worker-b")
		for _, d := range []string{rig1Dir, rig2Dir, wtB} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cfg := &config.City{
			Rigs: []config.Rig{
				{Name: "rig1", Prefix: "r1", Path: rig1Dir, DefaultBranch: "main"},
				{Name: "rig2", Prefix: "r2", Path: rig2Dir, DefaultBranch: "develop"},
			},
			Agents: []config.Agent{
				{Name: "worker-a", Dir: "rig1"},
				{Name: "worker-b", Dir: "rig1", WorkDir: wtB},
			},
			LaneGroups: []config.LaneGroup{
				{Name: "r1-builders", Lanes: []string{"rig1/worker-a", "rig1/worker-b"}},
			},
		}
		res := pickSlingLaneGroup(slingGroupPickInput{
			Cfg:          cfg,
			CityPath:     cityDir,
			WorkStoreDir: rig1Dir,
			Group:        cfg.LaneGroups[0],
			Bead: beads.Bead{
				ID:       "r1-1",
				Type:     "task",
				Status:   "open",
				Metadata: map[string]string{beadmeta.WorkBranchMetadataKey: "develop"},
			},
			BeadID: "r1-1",
			ListWorktrees: func(dir string) ([]git.Worktree, error) {
				if samePath(dir, rig1Dir) || samePath(dir, wtB) {
					return []git.Worktree{
						{Path: rig1Dir, Branch: "main"},
						{Path: wtB, Branch: "develop"},
					}, nil
				}
				return []git.Worktree{{Path: rig2Dir, Branch: "develop"}}, nil
			},
		})
		if res.Refused || res.PickedLane != "rig1/worker-b" {
			t.Fatalf("picked = %q refused=%v line=%q, want rig1/worker-b (rig2 default branch 'develop' must not mask rig1 work_branch)", res.PickedLane, res.Refused, res.Line)
		}
	})

	t.Run("unrelated repository branch does not affect ticket rig pick", func(t *testing.T) {
		cityDir := t.TempDir()
		rig1Dir := filepath.Join(cityDir, "rig1")
		rig2Dir := filepath.Join(cityDir, "rig2")
		wtOther := filepath.Join(cityDir, "wt", "other-rig2")
		for _, d := range []string{rig1Dir, rig2Dir, wtOther} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cfg := &config.City{
			Rigs: []config.Rig{
				{Name: "rig1", Prefix: "r1", Path: rig1Dir, DefaultBranch: "main"},
				{Name: "rig2", Prefix: "r2", Path: rig2Dir, DefaultBranch: "main"},
			},
			Agents: []config.Agent{
				{Name: "worker-a", Dir: "rig1"},
				{Name: "other", Dir: "rig2", WorkDir: wtOther},
			},
			LaneGroups: []config.LaneGroup{
				{Name: "r1-builders", Lanes: []string{"rig1/worker-a"}},
			},
		}
		res := pickSlingLaneGroup(slingGroupPickInput{
			Cfg:          cfg,
			CityPath:     cityDir,
			WorkStoreDir: rig1Dir,
			Group:        cfg.LaneGroups[0],
			Bead:         beads.Bead{ID: "r1-9", Type: "task", Status: "open"},
			BeadID:       "r1-9",
			ListWorktrees: func(dir string) ([]git.Worktree, error) {
				if samePath(dir, rig2Dir) || samePath(dir, wtOther) {
					return []git.Worktree{
						{Path: rig2Dir, Branch: "main"},
						{Path: wtOther, Branch: "r1-9"},
					}, nil
				}
				return []git.Worktree{{Path: rig1Dir, Branch: "main"}}, nil
			},
		})
		if res.Refused || res.PickedLane != "rig1/worker-a" {
			t.Fatalf("unrelated rig2 worktree branch polluted rig1 pick: picked=%q refused=%v line=%q", res.PickedLane, res.Refused, res.Line)
		}
	})
}

func TestT5Codex4WorktreeSubdirAndClosedSessionOwnerRecognition(t *testing.T) {
	t.Run("work_dir subdir inside git worktree maps back to group lane", func(t *testing.T) {
		cityDir := t.TempDir()
		rigDir := filepath.Join(cityDir, "rig")
		wtB := filepath.Join(cityDir, "wt", "worker-b")
		subB := filepath.Join(wtB, "packages", "app")
		for _, d := range []string{rigDir, subB} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cfg := &config.City{
			Rigs: []config.Rig{{Name: "rig", Prefix: "gc", Path: rigDir}},
			Agents: []config.Agent{
				{Name: "worker-a", Dir: "rig"},
				{Name: "worker-b", Dir: "rig", WorkDir: subB},
			},
			LaneGroups: []config.LaneGroup{{Name: "builders", Lanes: []string{"rig/worker-a", "rig/worker-b"}}},
		}
		res := pickSlingLaneGroup(slingGroupPickInput{
			Cfg:          cfg,
			CityPath:     cityDir,
			WorkStoreDir: rigDir,
			Group:        cfg.LaneGroups[0],
			Bead:         beads.Bead{ID: "gc-77", Type: "task", Status: "open"},
			BeadID:       "gc-77",
			ListWorktrees: func(string) ([]git.Worktree, error) {
				return []git.Worktree{
					{Path: rigDir, Branch: "main"},
					{Path: wtB, Branch: "gc-77"},
				}, nil
			},
		})
		if res.Refused || res.PickedLane != "rig/worker-b" {
			t.Fatalf("subdir work_dir was not mapped to worktree root: picked=%q refused=%v line=%q", res.PickedLane, res.Refused, res.Line)
		}
	})

	t.Run("closed session work_dir maps retained worktree back to group lane", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, true, false, "")
		// Remove work_dir from city.toml for worker-b so only the closed session bead knows its worktree.
		wtB := filepath.Join(f.cityDir, "wt-closed", "worker-b")
		if err := os.MkdirAll(wtB, 0o755); err != nil {
			t.Fatal(err)
		}
		beadRound := f.createTask(t, "closed session round", "open", "", nil)
		sessB, err := f.cityStore.Create(beads.Bead{
			Title:  "rig/worker-b",
			Type:   "session",
			Labels: []string{"gc:session"},
			Metadata: map[string]string{
				"template":   "rig/worker-b",
				"alias":      "rig/worker-b",
				"agent_name": "rig/worker-b",
				"state":      "closed",
				"work_dir":   wtB,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.cityStore.Close(sessB.ID); err != nil {
			t.Fatal(err)
		}

		prevList := slingGroupListWorktrees
		slingGroupListWorktrees = func(string) ([]git.Worktree, error) {
			return []git.Worktree{
				{Path: f.rigDir, Branch: "main"},
				{Path: wtB, Branch: beadRound.ID},
			}, nil
		}
		t.Cleanup(func() { slingGroupListWorktrees = prevList })

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", beadRound.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("closed-session retained worktree sling exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		routed := f.reloadRigBead(t, beadRound.ID)
		if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-b" {
			t.Fatalf("gc.routed_to = %q, want rig/worker-b (owner from closed session row)", got)
		}
	})
}

func TestT5Codex5Opus5CrossStoreBusynessAndCrossRigGroupEligibility(t *testing.T) {
	t.Run("lane holding ticket in city store is seen as busy when slinging rig ticket", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, true, false, "")
		// worker-a holds an in-progress ticket in the CITY store, not the rig store.
		sessA := f.createSession(t, "rig/worker-a", "active")
		cityTask, err := f.cityStore.Create(beads.Bead{
			Title:    "city task on worker-a",
			Type:     "task",
			Assignee: sessA.ID,
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey:  "rig/worker-a",
				beadmeta.SessionIDMetadataKey: sessA.ID,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		inProg := "in_progress"
		if err := f.cityStore.Update(cityTask.ID, beads.UpdateOpts{Status: &inProg}); err != nil {
			t.Fatal(err)
		}
		// Intentionally do NOT set current_claim_bead_id so store-wide bead loading is tested.
		rigTask := f.createTask(t, "rig task", "open", "", nil)

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", rigTask.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("cmdSling exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		routed := f.reloadRigBead(t, rigTask.ID)
		if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-b" {
			t.Fatalf("gc.routed_to = %q, want rig/worker-b (worker-a holds city-store ticket %s)", got, cityTask.ID)
		}
	})

	t.Run("cross-rig group picks member matching ticket rig instead of failing cross-rig guard", func(t *testing.T) {
		cityDir := t.TempDir()
		rig1Dir := filepath.Join(cityDir, "rig1")
		rig2Dir := filepath.Join(cityDir, "rig2")
		for _, d := range []string{rig1Dir, rig2Dir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cfg := &config.City{
			Rigs: []config.Rig{
				{Name: "rig1", Prefix: "r1", Path: rig1Dir},
				{Name: "rig2", Prefix: "r2", Path: rig2Dir},
			},
			Agents: []config.Agent{
				{Name: "worker-x", Dir: "rig2"},
				{Name: "worker-b", Dir: "rig1"},
			},
			LaneGroups: []config.LaneGroup{
				{Name: "mixed-rigs", Lanes: []string{"rig2/worker-x", "rig1/worker-b"}},
			},
		}
		res := pickSlingLaneGroup(slingGroupPickInput{
			Cfg:          cfg,
			CityPath:     cityDir,
			WorkStoreDir: rig1Dir,
			Group:        cfg.LaneGroups[0],
			Bead:         beads.Bead{ID: "r1-5", Type: "task", Status: "open"},
			BeadID:       "r1-5",
			ListWorktrees: func(string) ([]git.Worktree, error) {
				return nil, nil
			},
		})
		if res.Refused || res.PickedLane != "rig1/worker-b" {
			t.Fatalf("cross-rig group picked %q (refused=%v line=%q), want rig1/worker-b for r1-5", res.PickedLane, res.Refused, res.Line)
		}
	})
}

func TestT5Codex6UnavailableLaneNeverWinsAllBusyFallbackAndRigSuspension(t *testing.T) {
	t.Run("suspended lane with lower load never wins all-busy fallback over busy healthy lane", func(t *testing.T) {
		cfg := &config.City{
			Rigs: []config.Rig{{Name: "rig", Prefix: "gc"}},
			Agents: []config.Agent{
				{Name: "worker-a", Dir: "rig", Suspended: true},
				{Name: "worker-b", Dir: "rig"},
			},
			LaneGroups: []config.LaneGroup{
				{Name: "builders", Lanes: []string{"rig/worker-a", "rig/worker-b"}},
			},
		}
		workBeads := []beads.Bead{
			// Suspended worker-a has 1 routed ticket (lower load).
			{ID: "gc-1", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-a"}},
			// Healthy worker-b has 2 tickets (higher load).
			{ID: "gc-2", Type: "task", Status: "in_progress", Assignee: "rig/worker-b", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-b"}},
			{ID: "gc-3", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-b"}},
		}
		res := pickSlingLaneGroup(slingGroupPickInput{
			Cfg:           cfg,
			Group:         cfg.LaneGroups[0],
			Bead:          beads.Bead{ID: "gc-4", Type: "task", Status: "open"},
			BeadID:        "gc-4",
			WorkBeads:     workBeads,
			ListWorktrees: func(string) ([]git.Worktree, error) { return nil, nil },
		})
		if res.Refused || res.PickedLane != "rig/worker-b" {
			t.Fatalf("all-busy fallback picked suspended lane %q (refused=%v line=%q), want healthy rig/worker-b", res.PickedLane, res.Refused, res.Line)
		}
	})

	t.Run("suspended rig makes every rig member unavailable and refuses exit 2", func(t *testing.T) {
		cfg := &config.City{
			Rigs: []config.Rig{{Name: "rig", Prefix: "gc", Suspended: true}},
			Agents: []config.Agent{
				{Name: "worker-a", Dir: "rig"},
				{Name: "worker-b", Dir: "rig"},
			},
			LaneGroups: []config.LaneGroup{
				{Name: "builders", Lanes: []string{"rig/worker-a", "rig/worker-b"}},
			},
		}
		res := pickSlingLaneGroup(slingGroupPickInput{
			Cfg:           cfg,
			Group:         cfg.LaneGroups[0],
			Bead:          beads.Bead{ID: "gc-9", Type: "task", Status: "open"},
			BeadID:        "gc-9",
			ListWorktrees: func(string) ([]git.Worktree, error) { return nil, nil },
		})
		if !res.Refused {
			t.Fatalf("all lanes on suspended rig picked %q instead of refusing (line=%q)", res.PickedLane, res.Line)
		}
	})
}

func TestT5Codex7PoolSlotGroupMemberNormalizesBasePoolRoutes(t *testing.T) {
	maxTwo := 2
	cfg := &config.City{
		Rigs: []config.Rig{{Name: "rig", Prefix: "gc"}},
		Agents: []config.Agent{
			{Name: "worker", Dir: "rig", MaxActiveSessions: &maxTwo},
			{Name: "worker-b", Dir: "rig"},
		},
		LaneGroups: []config.LaneGroup{
			{Name: "pool-grp", Lanes: []string{"rig/worker-1", "rig/worker-b"}},
		},
	}
	workBeads := []beads.Bead{
		// Base pool route written by sling when routing to pool member rig/worker-1.
		{ID: "gc-1", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker"}},
	}
	res := pickSlingLaneGroup(slingGroupPickInput{
		Cfg:           cfg,
		Group:         cfg.LaneGroups[0],
		Bead:          beads.Bead{ID: "gc-2", Type: "task", Status: "open"},
		BeadID:        "gc-2",
		WorkBeads:     workBeads,
		ListWorktrees: func(string) ([]git.Worktree, error) { return nil, nil },
	})
	if res.Refused || res.PickedLane != "rig/worker-b" {
		t.Fatalf("pool slot rig/worker-1 missed base-pool route rig/worker: picked=%q line=%q, want rig/worker-b", res.PickedLane, res.Line)
	}
}

func TestT5Codex8AllBusyKeyOnChecksLiveClaimAndWakesAsleepPickedLane(t *testing.T) {
	t.Run("all-busy key-on wakes asleep picked lane before returning exit 3", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, true, true, false, "100ms")
		// worker-a is asleep with 1 routed ticket; worker-b and worker-c each hold 2 tickets.
		sessA := f.createSession(t, "rig/worker-a", "asleep")
		_ = f.createTask(t, "queued on a", "open", "", map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-a"})
		_ = f.createTask(t, "busy b1", "open", "", map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-b"})
		_ = f.createTask(t, "busy b2", "open", "", map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-b"})
		_ = f.createTask(t, "busy c1", "open", "", map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-c"})
		_ = f.createTask(t, "busy c2", "open", "", map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-c"})
		newTask := f.createTask(t, "new queued task", "open", "", nil)

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", newTask.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 3 {
			t.Fatalf("all-busy key-on exit = %d, want 3; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		cs, err := openStoreAtForCity(f.cityDir, f.cityDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(cs) }()
		sb, err := cs.Get(sessA.ID)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(sb.Metadata["wake_request"]) != string(session.WakeCauseExplicit) {
			t.Fatalf("all-busy key-on did not request wake for asleep picked lane %s (metadata=%+v)", sessA.ID, sb.Metadata)
		}
	})
}

func TestT5Codex9Opus4FailClosedOnReadErrorsAndGitTimeout(t *testing.T) {
	t.Run("git worktree listing failure refuses exit 2 instead of falling back to empty", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, true, true, "")
		task := f.createTask(t, "git fail task", "open", "", nil)
		prevList := slingGroupListWorktrees
		slingGroupListWorktrees = func(_ string) ([]git.Worktree, error) {
			return nil, errors.New("simulated git worktree list failure")
		}
		t.Cleanup(func() { slingGroupListWorktrees = prevList })

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", task.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 2 {
			t.Fatalf("git worktree failure exit = %d, want 2 (fail closed); stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		after := f.reloadRigBead(t, task.ID)
		if got := after.Metadata[beadmeta.RoutedToMetadataKey]; got != "" {
			t.Fatalf("failed git listing still routed ticket to %q", got)
		}
	})

	t.Run("hung git worktree list is bounded by timeout", func(t *testing.T) {
		fakeBin := t.TempDir()
		fakeGit := filepath.Join(fakeBin, "git")
		if err := os.WriteFile(fakeGit, []byte("#!/bin/sh\nsleep 11\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		repoDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

		start := time.Now()
		_, err := slingGroupListWorktrees(repoDir)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatalf("expected timeout error from hung git, got nil in %v", elapsed)
		}
		if elapsed > 10*time.Second {
			t.Fatalf("hung git took %v, want bounded timeout <= 10s", elapsed)
		}
	})

	t.Run("session list error refuses pick instead of treating sessions as empty", func(t *testing.T) {
		cfg := &config.City{
			Rigs:       []config.Rig{{Name: "rig", Prefix: "gc"}},
			Agents:     []config.Agent{{Name: "worker-a", Dir: "rig"}},
			LaneGroups: []config.LaneGroup{{Name: "builders", Lanes: []string{"rig/worker-a"}}},
		}
		res := pickSlingLaneGroup(slingGroupPickInput{
			Cfg:           cfg,
			Group:         cfg.LaneGroups[0],
			Bead:          beads.Bead{ID: "gc-1", Type: "task", Status: "open"},
			BeadID:        "gc-1",
			ListWorktrees: func(string) ([]git.Worktree, error) { return nil, errors.New("broken git repo") },
		})
		if !res.Refused {
			t.Fatalf("pickSlingLaneGroup ignored git error: picked=%q line=%q", res.PickedLane, res.Line)
		}
	})
}

func TestT5Codex12Opus2ConcurrentGroupSlingsDoNotCollideOnSameFreeLane(t *testing.T) {
	// Run two concurrent gc sling calls against a file-backed city with two free lanes.
	// Synchronize them right before cmdSling so their read-then-route windows overlap.
	for trial := 0; trial < 3; trial++ {
		f := setupSlingGroupTestCity(t, false, true, false, "")
		t1 := f.createTask(t, "concurrent task 1", "open", "", nil)
		t2 := f.createTask(t, "concurrent task 2", "open", "", nil)

		var (
			wg        sync.WaitGroup
			startGate = make(chan struct{})
			codes     = make([]int, 2)
			outs      = make([]string, 2)
			errs      = make([]string, 2)
		)
		ids := []string{t1.ID, t2.ID}
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startGate
				var out, errBuf bytes.Buffer
				codes[idx] = cmdSling([]string{"builders", ids[idx]}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &out, &errBuf)
				outs[idx] = out.String()
				errs[idx] = errBuf.String()
			}(i)
		}
		close(startGate)
		wg.Wait()

		for i := 0; i < 2; i++ {
			if codes[i] != 0 {
				t.Fatalf("trial %d sling %d exit=%d stdout=%q stderr=%q", trial, i, codes[i], outs[i], errs[i])
			}
		}
		r1 := f.reloadRigBead(t, t1.ID).Metadata[beadmeta.RoutedToMetadataKey]
		r2 := f.reloadRigBead(t, t2.ID).Metadata[beadmeta.RoutedToMetadataKey]
		if r1 == r2 {
			t.Fatalf("trial %d concurrent group slings collided on same lane %q (t1=%q t2=%q)", trial, r1, r1, r2)
		}
	}
}

func TestT5Codex13AllBusyJSONSetsTopLevelQueuedTrueWithKeyOn(t *testing.T) {
	f := setupSlingGroupTestCity(t, true, true, false, "100ms")
	_ = f.createTask(t, "busy a", "open", "", map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-a"})
	_ = f.createTask(t, "busy b", "open", "", map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-b"})
	_ = f.createTask(t, "busy c", "open", "", map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-c"})
	queuedTask := f.createTask(t, "queued json task", "open", "", nil)

	var stdout, stderr bytes.Buffer
	code := cmdSlingWithJSON([]string{"builders", queuedTask.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", true, &stdout, &stderr)
	if code != 3 {
		t.Fatalf("all-busy key-on JSON exit = %d, want 3; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	var payload slingJSONResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &payload); err != nil {
		t.Fatalf("json.Unmarshal(%q): %v", stdout.String(), err)
	}
	if !payload.Queued {
		t.Fatalf("all-busy key-on JSON top-level queued = false, want true (matching claim.state=%q): %s", payload.Claim.State, stdout.String())
	}
}

func TestT5Opus3ExactBranchMatchWinsAndAmbiguousMatchesRefuse(t *testing.T) {
	cityDir := t.TempDir()
	rigDir := filepath.Join(cityDir, "rig")
	wtA := filepath.Join(cityDir, "wt", "worker-a")
	wtB := filepath.Join(cityDir, "wt", "worker-b")
	for _, d := range []string{rigDir, wtA, wtB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.City{
		Rigs: []config.Rig{{Name: "rig", Prefix: "gc", Path: rigDir}},
		Agents: []config.Agent{
			{Name: "worker-a", Dir: "rig", WorkDir: wtA},
			{Name: "worker-b", Dir: "rig", WorkDir: wtB},
		},
		LaneGroups: []config.LaneGroup{{Name: "builders", Lanes: []string{"rig/worker-a", "rig/worker-b"}}},
	}

	t.Run("exact branch match beats earlier token-only worktree", func(t *testing.T) {
		res := pickSlingLaneGroup(slingGroupPickInput{
			Cfg:          cfg,
			CityPath:     cityDir,
			WorkStoreDir: rigDir,
			Group:        cfg.LaneGroups[0],
			Bead:         beads.Bead{ID: "gc-1", Type: "task", Status: "open"},
			BeadID:       "gc-1",
			ListWorktrees: func(string) ([]git.Worktree, error) {
				return []git.Worktree{
					{Path: rigDir, Branch: "main"},
					{Path: wtA, Branch: "gc-2-on-gc-1"},
					{Path: wtB, Branch: "gc-1"},
				}, nil
			},
		})
		if res.Refused || res.PickedLane != "rig/worker-b" {
			t.Fatalf("exact branch holder worker-b lost to token match: picked=%q refused=%v line=%q", res.PickedLane, res.Refused, res.Line)
		}
	})

	t.Run("ambiguous token matches refuse naming both holders", func(t *testing.T) {
		res := pickSlingLaneGroup(slingGroupPickInput{
			Cfg:          cfg,
			CityPath:     cityDir,
			WorkStoreDir: rigDir,
			Group:        cfg.LaneGroups[0],
			Bead:         beads.Bead{ID: "gc-1", Type: "task", Status: "open"},
			BeadID:       "gc-1",
			ListWorktrees: func(string) ([]git.Worktree, error) {
				return []git.Worktree{
					{Path: rigDir, Branch: "main"},
					{Path: wtA, Branch: "feat/gc-1-part1"},
					{Path: wtB, Branch: "fix/gc-1-part2"},
				}, nil
			},
		})
		if !res.Refused {
			t.Fatalf("ambiguous branch matches picked %q instead of refusing (line=%q)", res.PickedLane, res.Line)
		}
		if !strings.Contains(res.Line, "rig/worker-a") || !strings.Contains(res.Line, "rig/worker-b") {
			t.Fatalf("ambiguous refusal line missing both holders: %q", res.Line)
		}
	})
}

func TestT5Opus7ParkedTicketDoesNotBlockLaneAndBlockedDeferredMakesLaneBusy(t *testing.T) {
	t.Run("ticket routed to lane but parked on mayor leaves lane free", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, true, false, "")
		_ = f.createTask(t, "parked on mayor", "open", "mayor", map[string]string{
			beadmeta.RoutedToMetadataKey: "rig/worker-a",
		})
		newTask := f.createTask(t, "new work", "open", "", nil)

		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", newTask.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("cmdSling exit=%d stderr=%q", code, stderr.String())
		}
		routed := f.reloadRigBead(t, newTask.ID)
		if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-a" {
			t.Fatalf("gc.routed_to = %q, want rig/worker-a (parked ticket on mayor must not mark worker-a busy)", got)
		}
	})

	for _, st := range []string{"blocked", "deferred"} {
		t.Run(st+"_routed_ticket_makes_lane_busy", func(t *testing.T) {
			f := setupSlingGroupTestCity(t, false, true, false, "")
			_ = f.createTask(t, st+" ticket", st, "", map[string]string{
				beadmeta.RoutedToMetadataKey: "rig/worker-a",
			})
			newTask := f.createTask(t, "new work", "open", "", nil)

			var stdout, stderr bytes.Buffer
			code := cmdSling([]string{"builders", newTask.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
			if code != 0 {
				t.Fatalf("cmdSling exit=%d stderr=%q", code, stderr.String())
			}
			routed := f.reloadRigBead(t, newTask.ID)
			if got := routed.Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-b" {
				t.Fatalf("gc.routed_to = %q, want rig/worker-b (%s routed ticket on worker-a must mark worker-a busy)", got, st)
			}
		})
	}
}

func TestT5Opus10AllBusyPokeFailureStillPrintsQueuedLine(t *testing.T) {
	f := setupSlingGroupTestCity(t, true, true, false, "100ms")
	_ = f.createTask(t, "busy a", "open", "", map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-a"})
	_ = f.createTask(t, "busy b", "open", "", map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-b"})
	_ = f.createTask(t, "busy c", "open", "", map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-c"})
	queuedTask := f.createTask(t, "queued poke fail", "open", "", nil)

	stubSlingPoke(t, func(string) error { return errors.New("controller unreachable") })

	var stdout, stderr bytes.Buffer
	code := cmdSling([]string{"builders", queuedTask.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
	if code != 3 {
		t.Fatalf("all-busy poke fail exit = %d, want 3; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "queued:") || !strings.Contains(stdout.String(), "rig/worker-a") {
		t.Fatalf("all-busy poke failure dropped queued line / picked lane:\n%s", stdout.String())
	}
}

func TestT5Opus11GroupOrderSuspendedSkipAndNoGroupSilence(t *testing.T) {
	t.Run("agent wins over same-named lane group", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, false, false, "")
		// Append a lane_group whose name equals an existing agent ("rig/worker-a") pointing at worker-b.
		cityTomlPath := filepath.Join(f.cityDir, "city.toml")
		raw, err := os.ReadFile(cityTomlPath)
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, []byte("\n[[lane_group]]\nname = \"rig/worker-a\"\nlanes = [\"rig/worker-b\", \"rig/worker-c\"]\n")...)
		if err := os.WriteFile(cityTomlPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		task := f.createTask(t, "agent-first task", "open", "", nil)
		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"rig/worker-a", task.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("cmdSling exit=%d stderr=%q", code, stderr.String())
		}
		if got := f.reloadRigBead(t, task.ID).Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-a" {
			t.Fatalf("same-named group shadowed agent: gc.routed_to = %q, want rig/worker-a", got)
		}
	})

	t.Run("suspended first lane in group is skipped", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, true, false, "")
		cityTomlPath := filepath.Join(f.cityDir, "city.toml")
		raw, err := os.ReadFile(cityTomlPath)
		if err != nil {
			t.Fatal(err)
		}
		updated := strings.Replace(string(raw), "name = \"worker-a\"\ndir = \"rig\"\nmax_active_sessions = 1\n", "name = \"worker-a\"\ndir = \"rig\"\nmax_active_sessions = 1\nsuspended = true\n", 1)
		if err := os.WriteFile(cityTomlPath, []byte(updated), 0o644); err != nil {
			t.Fatal(err)
		}
		task := f.createTask(t, "skip suspended task", "open", "", nil)
		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"builders", task.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("cmdSling exit=%d stderr=%q", code, stderr.String())
		}
		if got := f.reloadRigBead(t, task.ID).Metadata[beadmeta.RoutedToMetadataKey]; got != "rig/worker-b" {
			t.Fatalf("suspended first lane was not skipped: gc.routed_to = %q, want rig/worker-b", got)
		}
	})

	t.Run("no-group city runs zero git calls and preserves exact unknown-target stderr", func(t *testing.T) {
		f := setupSlingGroupTestCity(t, false, false, false, "")
		gitCalls := 0
		prevList := slingGroupListWorktrees
		slingGroupListWorktrees = func(_ string) ([]git.Worktree, error) {
			gitCalls++
			return nil, nil
		}
		t.Cleanup(func() { slingGroupListWorktrees = prevList })

		task := f.createTask(t, "no-group unknown", "open", "", nil)
		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"no-such-lane", task.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 1 {
			t.Fatalf("unknown target exit = %d, want 1", code)
		}
		if gitCalls != 0 {
			t.Fatalf("no-group unknown target ran %d git calls, want 0", gitCalls)
		}
		if stdout.Len() != 0 {
			t.Fatalf("no-group unknown target stdout = %q, want empty", stdout.String())
		}
		cfg, err := loadCityConfig(f.cityDir)
		if err != nil {
			t.Fatal(err)
		}
		wantErr := agentNotFoundMsg("gc sling", "no-such-lane", cfg) + "\n"
		if stderr.String() != wantErr {
			t.Fatalf("no-group unknown target stderr = %q, want exact %q", stderr.String(), wantErr)
		}
	})
}

func TestT5Opus12DryRunGroupSlingShowsGroupPreviewLine(t *testing.T) {
	f := setupSlingGroupTestCity(t, false, true, false, "")
	task := f.createTask(t, "dry run group task", "open", "", nil)

	var stdout, stderr bytes.Buffer
	code := cmdSling([]string{"builders", task.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, true, "", "", &stdout, &stderr)
	if code != 0 {
		t.Fatalf("dry-run group sling exit = %d, want 0; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "picked: lane rig/worker-a of builders") {
		t.Fatalf("dry-run group sling omitted group pick line:\n%s", stdout.String())
	}
	if got := f.reloadRigBead(t, task.ID).Metadata[beadmeta.RoutedToMetadataKey]; got != "" {
		t.Fatalf("dry-run mutated gc.routed_to=%q", got)
	}
}

func TestT5Opus13GroupRefusalJSONUsesMayorForm1ErrorObject(t *testing.T) {
	f := setupSlingGroupTestCity(t, true, true, true, "50ms")
	beadForeign := f.createTask(t, "json form1 refusal", "open", "", nil)
	f.checkoutBranch(t, "rig/worker-other", beadForeign.ID)

	var stdout, stderr bytes.Buffer
	code := cmdSlingWithJSON([]string{"builders", beadForeign.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", true, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("cmdSlingWithJSON refusal exit = %d, want 2; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	var env map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &env); err != nil {
		t.Fatalf("json.Unmarshal(%q): %v", stdout.String(), err)
	}
	if okVal, _ := env["ok"].(bool); okVal {
		t.Fatalf("group refusal JSON must have ok=false (Mayor Form 1), got: %s", stdout.String())
	}
	errObj, ok := env["error"].(map[string]any)
	if !ok || errObj == nil {
		t.Fatalf("group refusal JSON missing error object (Mayor Form 1): %s", stdout.String())
	}
	if errObj["code"] != "branch_held" {
		t.Fatalf("error.code = %v, want branch_held", errObj["code"])
	}
	if !strings.Contains(fmt.Sprint(errObj["message"]), "rig/worker-other") {
		t.Fatalf("error.message = %v, want rig/worker-other", errObj["message"])
	}
}

func TestT5Opus17DeletedUnprunedWorktreeUnderSymlinkStillMatchesLane(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real")
	symRoot := filepath.Join(base, "link")
	if err := os.MkdirAll(filepath.Join(realRoot, "wt-b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRoot, symRoot); err != nil {
		t.Fatal(err)
	}
	// Simulate deleted, unpruned worktree directory.
	if err := os.Remove(filepath.Join(realRoot, "wt-b")); err != nil {
		t.Fatal(err)
	}
	// Ensure git binary is available for sanity only; test canonicalizeGroupPath directly.
	_ = exec.ErrNotFound
	gotSym := canonicalizeGroupPath(filepath.Join(symRoot, "wt-b"))
	gotReal := canonicalizeGroupPath(filepath.Join(realRoot, "wt-b"))
	if gotSym != gotReal {
		t.Fatalf("deleted worktree canonical path mismatch through symlink: sym=%q vs real=%q", gotSym, gotReal)
	}
}
