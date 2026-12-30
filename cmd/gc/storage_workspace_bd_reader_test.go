package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/gastownhall/gascity/internal/storebinding/beadsworkspace"
)

// Round-2 finding 3 on PR 210: a city pins one bd through [workspace.env]
// BD_BIN while the controller's process PATH carries another. The
// beads-workspace binding compiled into this binary judges the bd the city
// runs, through the reader the city's native schema gate and its stand-down
// monitor use, so admission and the monitor read the same executable, in both
// directions.
func TestWorkspaceBindingJudgesTheBdTheCityRunsNotThePATHOne(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake bd executables are POSIX scripts")
	}
	linked, older := "bd version 1.4.0 (linked series)", "bd version 1.3.1 (older series)"
	for _, tc := range []struct {
		name           string
		pinned, onPATH string
	}{
		{name: "bd 1.4 pinned, bd 1.3.1 first on PATH", pinned: linked, onPATH: older},
		{name: "bd 1.3.1 pinned, bd 1.4 first on PATH", pinned: older, onPATH: linked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pathDir := t.TempDir()
			writeFakeBdVersionScript(t, filepath.Join(pathDir, "bd"), tc.onPATH)
			t.Setenv("PATH", pathDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			pinned := filepath.Join(t.TempDir(), "pinned bd", "bd")
			writeFakeBdVersionScript(t, pinned, tc.pinned)
			city := writeBDCity(t, "[workspace.env]\nBD_BIN = "+strconv.Quote(pinned)+"\n")

			factory := compiledWorkspaceProviderFactory(t)
			if factory.BDVersion == nil {
				t.Fatal("the compiled beads-workspace factory reads bd from the process PATH, not from the city")
			}
			admission, err := factory.BDVersion(city)
			if err != nil {
				t.Fatalf("the workspace binding's bd reader: %v", err)
			}
			monitor, err := newBeadsPreflightChecker(city, "bd").BDVersion()
			if err != nil {
				t.Fatalf("the city's native gate bd reader: %v", err)
			}
			if admission != tc.pinned || monitor != tc.pinned {
				t.Fatalf("workspace admission read %q and the city's gate read %q, want both the pinned %q (PATH has %q)", admission, monitor, tc.pinned, tc.onPATH)
			}
		})
	}
}

func compiledWorkspaceProviderFactory(t *testing.T) beadsworkspace.ProviderFactory {
	t.Helper()
	for _, factory := range compiledStorageProviderFactories() {
		if workspace, ok := factory.(beadsworkspace.ProviderFactory); ok {
			return workspace
		}
	}
	t.Fatal("no beads-workspace factory is compiled in")
	return beadsworkspace.ProviderFactory{}
}

// writeFakeBdVersionScript writes an executable bd at path whose `bd version`
// prints line.
func writeFakeBdVersionScript(t *testing.T, path, line string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$1\" = version ]; then printf '%s\\n' " + strconv.Quote(line) + "; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}
