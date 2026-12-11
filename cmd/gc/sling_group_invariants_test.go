package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/git"
	"github.com/gastownhall/gascity/internal/session"
)

// TestSlingGroupCrossRigInlineWorkAndForceOption verifies that in a cross-rig
// lane group, inline text work is not pinned to the first member's rig, and
// --force is not dropped by the group's rig-eligibility filter.
func TestSlingGroupCrossRigInlineWorkAndForceOption(t *testing.T) {
	setupCrossRigCity := func(t *testing.T, workerBExtraTOML string) (beads.Store, beads.Store) {
		t.Helper()
		configureIsolatedRuntimeEnv(t)
		t.Setenv("GC_BEADS", "file")
		t.Setenv("GC_SESSION", "fake")
		stubSlingPoke(t, func(string) error { return nil })

		cityDir := t.TempDir()
		rigADir := filepath.Join(cityDir, "rigA")
		rigBDir := filepath.Join(cityDir, "rigB")
		for _, d := range []string{rigADir, rigBDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := ensureScopedFileStoreLayout(cityDir); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{cityDir, rigADir, rigBDir} {
			if err := ensurePersistedScopeLocalFileStore(d); err != nil {
				t.Fatal(err)
			}
		}
		cityTOML := builtinImportsTOML("core") + `
[workspace]
prefix = "ct"

[beads]
provider = "file"

[[rigs]]
name = "rigA"
prefix = "ra"

[[rigs]]
name = "rigB"
prefix = "gc"

[[agent]]
name = "worker-a"
dir = "rigA"
max_active_sessions = 1

[[agent]]
name = "worker-b"
dir = "rigB"
max_active_sessions = 1
` + workerBExtraTOML + `

[[lane_group]]
name = "mixed"
lanes = ["rigA/worker-a", "rigB/worker-b"]
`
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityTOML), 0o644); err != nil {
			t.Fatal(err)
		}
		siteTOML := fmt.Sprintf("workspace_name = \"cross-rig\"\nworkspace_prefix = \"ct\"\n\n[[rig]]\nname = \"rigA\"\npath = %q\n\n[[rig]]\nname = \"rigB\"\npath = %q\n", rigADir, rigBDir)
		if err := os.WriteFile(filepath.Join(cityDir, ".gc", "site.toml"), []byte(siteTOML), 0o644); err != nil {
			t.Fatal(err)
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
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = closeBeadStoreHandle(cityStore) })
		storeA, err := openStoreAtForCity(rigADir, cityDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = closeBeadStoreHandle(storeA) })
		storeB, err := openStoreAtForCity(rigBDir, cityDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = closeBeadStoreHandle(storeB) })
		return storeA, storeB
	}

	t.Run("inline_text_picks_free_second_rig_member_when_first_is_busy", func(t *testing.T) {
		storeA, storeB := setupCrossRigCity(t, "")
		// Make rigA/worker-a busy with an open routed task.
		if _, err := storeA.Create(beads.Bead{
			Title:    "existing work on A",
			Type:     "task",
			Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rigA/worker-a"},
		}); err != nil {
			t.Fatal(err)
		}
		var dryOut, dryErr bytes.Buffer
		dryCode := cmdSling([]string{"mixed", "inline task for any free member"}, false, false, false, "", nil, "", true, false, false, "", true, false, true, "", "", &dryOut, &dryErr)
		if dryCode != 0 || !strings.Contains(dryOut.String(), "picked: lane rigB/worker-b of mixed") {
			t.Fatalf("inline cross-rig group dry-run exit=%d stdout=%q stderr=%q, want picked rigB/worker-b", dryCode, dryOut.String(), dryErr.String())
		}
		var stdout, stderr bytes.Buffer
		code := cmdSling([]string{"mixed", "inline task for any free member"}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("inline cross-rig group sling exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
		}
		if !strings.Contains(stdout.String(), "rigB/worker-b") {
			t.Fatalf("inline cross-rig group sling pinned work to busy rigA/worker-a instead of picking free rigB/worker-b: stdout=%q", stdout.String())
		}
		bList, err := storeB.List(beads.ListQuery{IncludeClosed: true, AllowScan: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(bList) != 1 || bList[0].Metadata[beadmeta.RoutedToMetadataKey] != "rigB/worker-b" {
			t.Fatalf("inline cross-rig group sling did not create/route task in rigB store: %+v", bList)
		}
	})

	t.Run("force_flag_allows_free_cross_rig_member", func(t *testing.T) {
		markerPath := filepath.Join(t.TempDir(), "custom-routed.txt")
		customSling := fmt.Sprintf("sling_query = %q\n", fmt.Sprintf("printf '%%s' '{}' > %q", markerPath))
		storeA, _ := setupCrossRigCity(t, customSling)
		if _, err := storeA.Create(beads.Bead{
			Title:    "busy task on A",
			Type:     "task",
			Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rigA/worker-a"},
		}); err != nil {
			t.Fatal(err)
		}
		targetBead, err := storeA.Create(beads.Bead{
			Title: "rigA bead slung with force",
			Type:  "task",
		})
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		// force = true (3rd bool parameter in cmdSling).
		code := cmdSling([]string{"mixed", targetBead.ID}, false, false, true, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("force cross-rig group sling exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
		}
		gotMarker, err := os.ReadFile(markerPath)
		if err != nil || strings.TrimSpace(string(gotMarker)) != targetBead.ID {
			t.Fatalf("force cross-rig group sling did not route to free custom-query rigB/worker-b: marker=%q err=%v stdout=%q", string(gotMarker), err, stdout.String())
		}
		if !strings.Contains(stdout.String(), "rigB/worker-b") {
			t.Fatalf("force cross-rig group sling stdout = %q, want rigB/worker-b", stdout.String())
		}
	})
}

// TestSlingGroupSharedWorktreeRootRefusedAsAmbiguous verifies that when two
// lanes' directories resolve to the same linked worktree root outside city/rig
// roots, branch affinity refuses as ambiguous regardless of lane order.
func TestSlingGroupSharedWorktreeRootRefusedAsAmbiguous(t *testing.T) {
	cityDir := t.TempDir()
	rigDir := filepath.Join(cityDir, "rig")
	sharedWT := filepath.Join(t.TempDir(), "shared-wt")
	subA := filepath.Join(sharedWT, "svc-a")
	subB := filepath.Join(sharedWT, "svc-b")
	for _, d := range []string{rigDir, subA, subB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Make sharedWT a real git repository so rev-parse --show-toplevel returns sharedWT.
	gitCmd(t, sharedWT, "init", "-q")

	runOrder := func(t *testing.T, lanes []string, agents []config.Agent) slingGroupPickResult {
		t.Helper()
		cfg := &config.City{
			Rigs:       []config.Rig{{Name: "rig", Prefix: "gc", Path: rigDir}},
			Agents:     agents,
			LaneGroups: []config.LaneGroup{{Name: "builders", Lanes: lanes}},
		}
		return pickSlingLaneGroup(slingGroupPickInput{
			Cfg:          cfg,
			CityPath:     cityDir,
			WorkStoreDir: rigDir,
			Group:        cfg.LaneGroups[0],
			Bead:         beads.Bead{ID: "gc-55", Type: "task", Status: "open"},
			BeadID:       "gc-55",
			ListWorktrees: func(string) ([]git.Worktree, error) {
				return []git.Worktree{
					{Path: rigDir, Branch: "main"},
					{Path: sharedWT, Branch: "gc-55"},
				}, nil
			},
		})
	}

	orderAB := runOrder(t,
		[]string{"rig/worker-a", "rig/worker-b"},
		[]config.Agent{
			{Name: "worker-a", Dir: "rig", WorkDir: subA},
			{Name: "worker-b", Dir: "rig", WorkDir: subB},
		},
	)
	orderBA := runOrder(t,
		[]string{"rig/worker-b", "rig/worker-a"},
		[]config.Agent{
			{Name: "worker-b", Dir: "rig", WorkDir: subB},
			{Name: "worker-a", Dir: "rig", WorkDir: subA},
		},
	)

	if !orderAB.Refused || !orderBA.Refused {
		t.Fatalf("shared worktree root was not refused as ambiguous in both orders: AB=(refused=%v picked=%q line=%q) BA=(refused=%v picked=%q line=%q)",
			orderAB.Refused, orderAB.PickedLane, orderAB.Line, orderBA.Refused, orderBA.PickedLane, orderBA.Line)
	}
}

// TestSlingGroupGitCallsDoNotGrowWithClosedSessions verifies that closed
// session rows do not add git worktree-list or rev-parse subprocesses during
// a group sling.
func TestSlingGroupGitCallsDoNotGrowWithClosedSessions(t *testing.T) {
	runWithClosedCount := func(t *testing.T, closedCount int) int {
		t.Helper()
		f := setupSlingGroupTestCity(t, false, true, false, "")
		// Initialize rigDir as a real git repository.
		gitCmd(t, f.rigDir, "init", "-q")
		for i := 0; i < closedCount; i++ {
			wtDir := filepath.Join(f.cityDir, fmt.Sprintf("old-wt-%03d", i))
			if err := os.MkdirAll(wtDir, 0o755); err != nil {
				t.Fatal(err)
			}
			sb, err := f.cityStore.Create(beads.Bead{
				Title:  "rig/worker-a",
				Type:   "session",
				Labels: []string{"gc:session"},
				Metadata: map[string]string{
					"template":   "rig/worker-a",
					"alias":      "rig/worker-a",
					"agent_name": "rig/worker-a",
					"state":      "closed",
					"work_dir":   wtDir,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.cityStore.Close(sb.ID); err != nil {
				t.Fatal(err)
			}
		}

		// Wrap git on PATH to count every git invocation during cmdSling.
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatalf("LookPath(git): %v", err)
		}
		gitLog := filepath.Join(t.TempDir(), "git-calls.log")
		wrapDir := t.TempDir()
		wrapScript := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nexec %q \"$@\"\n", gitLog, realGit)
		if err := os.WriteFile(filepath.Join(wrapDir, "git"), []byte(wrapScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", wrapDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		task := f.createTask(t, "group task", "open", "", nil)
		var stdout, stderr bytes.Buffer
		if code := cmdSling([]string{"builders", task.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr); code != 0 {
			t.Fatalf("cmdSling exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
		}
		raw, _ := os.ReadFile(gitLog)
		calls := 0
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.TrimSpace(line) != "" {
				calls++
			}
		}
		return calls
	}

	callsZero := runWithClosedCount(t, 0)
	callsFifty := runWithClosedCount(t, 50)
	if callsFifty > callsZero {
		t.Fatalf("group sling git calls grew with closed session rows: 0 closed=%d calls, 50 closed=%d calls", callsZero, callsFifty)
	}
}

// TestSlingGroupRepeatSlingPreservesInProgressHolderRoute verifies that a
// repeat group sling of an in-progress ticket with an assignee or gc.session_id
// never moves gc.routed_to when the holder is asleep, closed, or missing, both
// when confirm is off and when confirm is on.
func TestSlingGroupRepeatSlingPreservesInProgressHolderRoute(t *testing.T) {
	for _, confirmOn := range []bool{false, true} {
		mode := "confirm_off"
		if confirmOn {
			mode = "confirm_on"
		}
		for _, tc := range []struct {
			name        string
			holderLane  string
			holderState string // "asleep", "closed", "missing"
		}{
			{name: "in_group_asleep_holder", holderLane: "rig/worker-b", holderState: "asleep"},
			{name: "in_group_closed_holder", holderLane: "rig/worker-b", holderState: "closed"},
			{name: "in_group_missing_holder", holderLane: "rig/worker-b", holderState: "missing"},
			{name: "outside_group_asleep_holder", holderLane: "rig/worker-other", holderState: "asleep"},
			{name: "outside_group_closed_holder", holderLane: "rig/worker-other", holderState: "closed"},
			{name: "outside_group_missing_holder", holderLane: "rig/worker-other", holderState: "missing"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := setupSlingGroupTestCity(t, confirmOn, true, false, "80ms")
				meta := map[string]string{
					beadmeta.RoutedToMetadataKey: tc.holderLane,
				}
				switch tc.holderState {
				case "asleep":
					sess := f.createSession(t, tc.holderLane, "asleep")
					meta[beadmeta.SessionIDMetadataKey] = sess.ID
					if err := f.cityStore.SetMetadata(sess.ID, beadmeta.CurrentClaimBeadIDMetadataKey, "pending"); err != nil {
						t.Fatal(err)
					}
				case "closed":
					sess := f.createSession(t, tc.holderLane, "closed")
					if err := f.cityStore.Close(sess.ID); err != nil {
						t.Fatal(err)
					}
					meta[beadmeta.SessionIDMetadataKey] = sess.ID
				case "missing":
					meta[beadmeta.SessionIDMetadataKey] = "sess-deleted-or-missing"
				}
				held := f.createTask(t, "held ticket", "in_progress", tc.holderLane, meta)
				if tc.holderState == "asleep" {
					if err := f.cityStore.SetMetadata(meta[beadmeta.SessionIDMetadataKey], beadmeta.CurrentClaimBeadIDMetadataKey, held.ID); err != nil {
						t.Fatal(err)
					}
				}

				// rig/worker-a is completely idle and first in "builders".
				var stdout, stderr bytes.Buffer
				_ = cmdSling([]string{"builders", held.ID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)

				got := f.reloadRigBead(t, held.ID)
				if routed := got.Metadata[beadmeta.RoutedToMetadataKey]; routed != tc.holderLane {
					t.Fatalf("repeat group sling moved gc.routed_to from %q to %q (holderState=%s confirmOn=%v stdout=%q stderr=%q)",
						tc.holderLane, routed, tc.holderState, confirmOn, stdout.String(), stderr.String())
				}
			})
		}
	}
}

// TestSlingGroupOverlappingLockHelperProcess is a subprocess entrypoint used by
// TestSlingGroupConcurrentOverlappingGroupsDoNotCollideOnSharedLane so two real
// OS processes contend on the file lock simultaneously.
func TestSlingGroupOverlappingLockHelperProcess(t *testing.T) {
	if os.Getenv("GC_TEST_OVERLAPPING_GROUP_HELPER") != "1" {
		return
	}
	cityDir := os.Getenv("GC_TEST_HELPER_CITY")
	groupName := os.Getenv("GC_TEST_HELPER_GROUP")
	beadID := os.Getenv("GC_TEST_HELPER_BEAD")
	readyFile := os.Getenv("GC_TEST_HELPER_READY")
	goFile := os.Getenv("GC_TEST_HELPER_GO")
	if cityDir == "" || groupName == "" || beadID == "" {
		t.Fatal("missing helper env")
	}
	configureIsolatedRuntimeEnv(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")
	t.Setenv("GC_CITY", cityDir)
	t.Setenv("GC_CITY_PATH", cityDir)
	stubSlingPoke(t, func(string) error { return nil })
	t.Chdir(cityDir)
	origCityFlag := cityFlag
	cityFlag = cityDir
	t.Cleanup(func() { cityFlag = origCityFlag })

	if readyFile != "" {
		_ = os.WriteFile(readyFile, []byte("ready"), 0o600)
	}
	for goFile != "" {
		if _, err := os.Stat(goFile); err == nil {
			break
		}
	}

	var stdout, stderr bytes.Buffer
	code := cmdSling([]string{groupName, beadID}, false, false, false, "", nil, "", true, false, false, "", true, false, false, "", "", &stdout, &stderr)
	if code != 0 && code != 3 {
		t.Fatalf("helper cmdSling(%s, %s) exit=%d stdout=%q stderr=%q", groupName, beadID, code, stdout.String(), stderr.String())
	}
}

// TestSlingGroupConcurrentOverlappingGroupsDoNotCollideOnSharedLane runs ten
// two-process trials where two overlapping groups share one free lane
// (rig/worker-a) and each group's other lane is busy. The two concurrent slings
// must never both land on the shared free lane.
func TestSlingGroupConcurrentOverlappingGroupsDoNotCollideOnSharedLane(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	const trials = 10
	collisions := 0
	for trial := 0; trial < trials; trial++ {
		cityDir := t.TempDir()
		rigDir := filepath.Join(cityDir, "rig")
		if err := os.MkdirAll(rigDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := ensureScopedFileStoreLayout(cityDir); err != nil {
			t.Fatal(err)
		}
		if err := ensurePersistedScopeLocalFileStore(cityDir); err != nil {
			t.Fatal(err)
		}
		if err := ensurePersistedScopeLocalFileStore(rigDir); err != nil {
			t.Fatal(err)
		}
		cityTOML := builtinImportsTOML("core") + `
[workspace]
prefix = "ct"

[beads]
provider = "file"

[[rigs]]
name = "rig"
prefix = "gc"

[[agent]]
name = "worker-a"
dir = "rig"
max_active_sessions = 1

[[agent]]
name = "worker-b"
dir = "rig"
max_active_sessions = 1

[[agent]]
name = "worker-c"
dir = "rig"
max_active_sessions = 1

[[lane_group]]
name = "group-left"
lanes = ["rig/worker-b", "rig/worker-a"]

[[lane_group]]
name = "group-right"
lanes = ["rig/worker-c", "rig/worker-a"]
`
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityTOML), 0o644); err != nil {
			t.Fatal(err)
		}
		siteTOML := fmt.Sprintf("workspace_name = \"overlap\"\nworkspace_prefix = \"ct\"\n\n[[rig]]\nname = \"rig\"\npath = %q\n", rigDir)
		if err := os.WriteFile(filepath.Join(cityDir, ".gc", "site.toml"), []byte(siteTOML), 0o644); err != nil {
			t.Fatal(err)
		}
		writeBuiltinImportsLock(t, cityDir, "core")

		t.Setenv("GC_BEADS", "file")
		rigStore, err := openStoreAtForCity(rigDir, cityDir)
		if err != nil {
			t.Fatal(err)
		}
		// Keep worker-b and worker-c busy (load 1 each); worker-a is the sole shared free lane.
		for _, lane := range []string{"rig/worker-b", "rig/worker-c"} {
			if _, err := rigStore.Create(beads.Bead{
				Title:    "busy on " + lane,
				Type:     "task",
				Metadata: map[string]string{beadmeta.RoutedToMetadataKey: lane},
			}); err != nil {
				t.Fatal(err)
			}
		}
		b1, err := rigStore.Create(beads.Bead{Title: "left task", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		b2, err := rigStore.Create(beads.Bead{Title: "right task", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		_ = closeBeadStoreHandle(rigStore)

		syncDir := t.TempDir()
		ready1 := filepath.Join(syncDir, "ready1")
		ready2 := filepath.Join(syncDir, "ready2")
		goFile := filepath.Join(syncDir, "go")

		type helperResult struct {
			out string
			err error
		}
		quotedExe := "'" + strings.ReplaceAll(exe, "'", "'\\''") + "'"
		helperCmd := quotedExe + " '-test.run=^TestSlingGroupOverlappingLockHelperProcess$' -test.count=1"
		startHelper := func(group, beadID, readyPath string) <-chan helperResult {
			ch := make(chan helperResult, 1)
			env := append(os.Environ(),
				"GC_TEST_OVERLAPPING_GROUP_HELPER=1",
				"GC_TEST_HELPER_CITY="+cityDir,
				"GC_TEST_HELPER_GROUP="+group,
				"GC_TEST_HELPER_BEAD="+beadID,
				"GC_TEST_HELPER_READY="+readyPath,
				"GC_TEST_HELPER_GO="+goFile,
			)
			go func() {
				out, err := shellWorkQueryWithEnv(helperCmd, cityDir, env)
				ch <- helperResult{out: out, err: err}
			}()
			return ch
		}
		ch1 := startHelper("group-left", b1.ID, ready1)
		ch2 := startHelper("group-right", b2.ID, ready2)
		var res1, res2 helperResult
		var done1, done2 bool
		for {
			_, e1 := os.Stat(ready1)
			_, e2 := os.Stat(ready2)
			if e1 == nil && e2 == nil {
				break
			}
			select {
			case res1 = <-ch1:
				done1 = true
				_ = os.WriteFile(goFile, []byte("go"), 0o600)
				if !done2 {
					res2 = <-ch2
				}
				t.Fatalf("trial %d helper 1 exited before ready: err=%v (%s) helper2: err=%v (%s)", trial, res1.err, res1.out, res2.err, res2.out)
			case res2 = <-ch2:
				done2 = true
				_ = os.WriteFile(goFile, []byte("go"), 0o600)
				if !done1 {
					res1 = <-ch1
				}
				t.Fatalf("trial %d helper 2 exited before ready: err=%v (%s) helper1: err=%v (%s)", trial, res2.err, res2.out, res1.err, res1.out)
			default:
			}
		}
		if err := os.WriteFile(goFile, []byte("go"), 0o600); err != nil {
			t.Fatal(err)
		}
		res1 = <-ch1
		res2 = <-ch2
		if res1.err != nil || res2.err != nil {
			t.Fatalf("trial %d helper failed: err1=%v (%s) err2=%v (%s)", trial, res1.err, res1.out, res2.err, res2.out)
		}

		checkStore, err := openStoreAtForCity(rigDir, cityDir)
		if err != nil {
			t.Fatal(err)
		}
		got1, err := checkStore.Get(b1.ID)
		if err != nil {
			t.Fatal(err)
		}
		got2, err := checkStore.Get(b2.ID)
		if err != nil {
			t.Fatal(err)
		}
		_ = closeBeadStoreHandle(checkStore)

		r1 := got1.Metadata[beadmeta.RoutedToMetadataKey]
		r2 := got2.Metadata[beadmeta.RoutedToMetadataKey]
		if r1 == "rig/worker-a" && r2 == "rig/worker-a" {
			collisions++
		}
		_ = session.BeadType
	}
	if collisions > 0 {
		t.Fatalf("concurrent overlapping group slings collided on shared free lane rig/worker-a in %d of %d trials, want 0", collisions, trials)
	}
}
