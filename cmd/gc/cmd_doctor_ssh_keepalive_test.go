package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doctor"
)

func TestBuildDoctorChecksRegistersSSHChecks(t *testing.T) {
	cityDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte("[workspace]\nname = \"demo\"\n"), 0o644); err != nil {
		t.Fatalf("write city.toml: %v", err)
	}
	t.Setenv("GC_DOLT", "skip")
	cfg := &config.City{
		Workspace: config.Workspace{Name: "demo"},
		Rigs:      []config.Rig{{Name: "gascity", Path: cityDir, Prefix: "ga"}},
	}

	names := doctorCheckNames(buildDoctorChecks(cityDir, cfg, nil, buildDoctorChecksOpts{
		ControllerRunning:    false,
		SkipCityDoltCheck:    true,
		SkipManagedDoltCheck: true,
		SkipRigDoltChecks:    true,
	}))
	for _, want := range []string{"rig:gascity:ssh-keepalive", "session-ssh-command"} {
		if doctorCheckIndex(names, want) < 0 {
			t.Errorf("%s missing; names=%v", want, names)
		}
	}
}

// A repository's core.sshCommand can hold a secret, and doctor's output lands
// in logs and bug reports.
func TestDoctorShowsNoSSHCommandInTextOrJSON(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	rig := config.Rig{Name: "app", Path: t.TempDir()}
	runGitInTest(t, rig.Path, "init")
	runGitInTest(t, rig.Path, "config", "core.sshCommand", "/opt/quillfeather --as marzipan")
	hook := filepath.Join(rig.Path, ".githooks", "pre-push")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexec make test-fast-parallel\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	d := &doctor.Doctor{}
	d.Register(doctor.NewRigSSHKeepaliveCheck(rig))
	d.Register(doctor.NewSessionSSHCommandCheck(rig.Path, []config.Rig{rig}))
	for name, write := range map[string]func(io.Writer) error{
		"text": func(w io.Writer) error {
			d.Run(&doctor.CheckContext{CityPath: rig.Path, Verbose: true}, w, true)
			return nil
		},
		"json": func(w io.Writer) error {
			return writeDoctorJSON(w, d.Run(&doctor.CheckContext{CityPath: rig.Path, Verbose: true}, io.Discard, true))
		},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			if err := write(&out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "app") {
				t.Errorf("output does not name the rig:\n%s", out.String())
			}
			for _, secret := range []string{"quillfeather", "marzipan"} {
				if strings.Contains(out.String(), secret) {
					t.Errorf("output shows %q:\n%s", secret, out.String())
				}
			}
		})
	}
}
