package dolt_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const recoverScript = "commands/recover/run.sh"

// writeFakeDoltForRecover writes a stub `dolt` binary that runs body.
func writeFakeDoltForRecover(t *testing.T, body string) string {
	t.Helper()
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "dolt"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write fake dolt: %v", err)
	}
	return binDir
}

// runRecoverWithHost runs the script against a dolt that always succeeds with
// empty output, so the read-only write probe reports "writable" and the script
// exits 0 without invoking gc-beads-bd.
func runRecoverWithHost(t *testing.T, host string) ([]byte, error) {
	t.Helper()
	return runRecoverWithDolt(t, host, "exit 0")
}

func runRecoverWithDolt(t *testing.T, host, dolt string) ([]byte, error) {
	t.Helper()
	root := repoRoot(t)
	binDir := writeFakeDoltForRecover(t, dolt)
	cityPath := t.TempDir()

	cmd := exec.Command("sh", filepath.Join(root, recoverScript))
	cmd.Env = append(filteredEnv(
		"PATH", "GC_DOLT_HOST", "GC_DOLT_PORT", "GC_DOLT_USER",
		"GC_DOLT_PASSWORD", "GC_DOLT_DATA_DIR", "GC_CITY_PATH", "GC_PACK_DIR",
		"GC_CITY_RUNTIME_DIR", "GC_PACK_STATE_DIR", "GC_DOLT_LOG_FILE",
		"GC_BEADS_BD_SCRIPT",
	),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GC_CITY_PATH="+cityPath,
		"GC_PACK_DIR="+root,
		"GC_DOLT_PORT=3311",
		"GC_DOLT_USER=root",
		"GC_DOLT_PASSWORD=",
	)
	if host != "" {
		cmd.Env = append(cmd.Env, "GC_DOLT_HOST="+host)
	}
	return cmd.CombinedOutput()
}

// TestRecoverTreatsLocalHostsAsManaged pins the recover script's host
// classification to the P0.5 contract: empty, 127.0.0.1 (the managed bind
// default), 0.0.0.0 (the explicit wildcard opt-out), localhost, and ::1 all
// mean a GC-managed local server, so recovery must proceed past the
// remote-host guard. Matches contract.DoltHostIsLocal.
func TestRecoverTreatsLocalHostsAsManaged(t *testing.T) {
	for _, host := range []string{"", "127.0.0.1", "0.0.0.0", "localhost", "::1"} {
		name := host
		if name == "" {
			name = "unset"
		}
		t.Run(name, func(t *testing.T) {
			out, err := runRecoverWithHost(t, host)
			if err != nil {
				t.Fatalf("gc dolt recover refused GC_DOLT_HOST=%q as if remote: %v\n%s", host, err, out)
			}
			if strings.Contains(string(out), "not supported for remote dolt servers") {
				t.Fatalf("recover misclassified local host %q as remote:\n%s", host, out)
			}
		})
	}
}

func TestRecoverRejectsRemoteHostWithDiagnostic(t *testing.T) {
	out, err := runRecoverWithHost(t, "db.example.com")
	if err == nil {
		t.Fatalf("gc dolt recover unexpectedly proceeded for a remote host:\n%s", out)
	}
	if !strings.Contains(string(out), "not supported for remote dolt servers") {
		t.Fatalf("recover did not explain remote-host refusal:\n%s", out)
	}
}

// The dolt client warns about each folder below the caller's working directory
// that it may not read. A folder's name says nothing about the server, which
// gets a restart when it is read-only.
func TestRecoverReadOnlyCheckIgnoresTheClientsWarnings(t *testing.T) {
	const warn = `echo 'time="2026-01-02T03:04:05Z" level=warning msg="failed to load database configuration at /home/alice/read-only with error: permission denied"' >&2
`
	for _, tc := range []struct {
		name, dolt   string
		wantReadOnly bool
	}{
		{"write works", warn + "exit 0", false},
		// A healthy server's answer to the probe, which selects no database.
		{"write fails", warn + "echo 'Error 1105 (HY000): no database selected' >&2; exit 1", false},
		{"read-only", warn + "echo 'Error 1105 (HY000): database hq is read only' >&2; exit 1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runRecoverWithDolt(t, "", tc.dolt)
			if got := strings.Contains(string(out), "is in read-only state. Attempting recovery"); got != tc.wantReadOnly {
				t.Fatalf("read-only = %t, want %t (err %v):\n%s", got, tc.wantReadOnly, err, out)
			}
			if !tc.wantReadOnly && err != nil {
				t.Fatalf("gc dolt recover of a writable server: %v\n%s", err, out)
			}
		})
	}
}
