//go:build !windows

package processgrouptest

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestParsePSStateRequiresControlRow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		output  string
		state   string
		wantErr bool
	}{
		{"absent", "  10 S+\n", "", false},
		{"running", "  20 R+\n  10 S\n", "R", false},
		{"zombie", "  10 S\n  20 Z+\n", "Z", false},
		{"empty", "", "", true},
		{"missing control", "20 S\n", "", true},
		{"partial", "10 S\n20\n", "", true},
		{"invalid pid", "10 S\nbad Z\n", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, exists, err := parsePSState([]byte(tc.output), 20, 10)
			if (err != nil) != tc.wantErr || state != tc.state || exists != (tc.state != "") {
				t.Fatalf("got state %q, exists %t, err %v, want state %q, error %t", state, exists, err, tc.state, tc.wantErr)
			}
		})
	}
}

func TestProcessGoneFromPIDFileRecognizesZombie(t *testing.T) {
	// A synthetic proc tree lets the child exit without being reaped.
	// Use a PID above the kernel limit so even a failed probe cannot kill a process.
	const pid = "99999999"
	previous := procStatusDir
	procStatusDir = t.TempDir()
	t.Cleanup(func() { procStatusDir = previous })
	for _, dir := range []string{"self", pid} {
		if err := os.Mkdir(filepath.Join(procStatusDir, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		status := []byte("Name:\tchild ) Z\nState:\tR (running)\nPPid:\t1\n")
		if err := os.WriteFile(filepath.Join(procStatusDir, dir, "status"), status, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(procStatusDir, "child.pid")
	if err := os.WriteFile(path, []byte(pid), 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		exited := make(chan struct{})
		go func() {
			synctest.Wait() // the first probe must wait for the running child
			status := []byte("Name:\tchild ) Z\nState:\tZ (zombie)\nPPid:\t1\n")
			if err := os.WriteFile(filepath.Join(procStatusDir, pid, "status"), status, 0o600); err != nil {
				t.Error(err)
			}
			close(exited)
		}()
		RequireProcessGoneFromPIDFile(t, path, 10*time.Second)
		select {
		case <-exited:
		default:
			t.Error("reported exit while the child was still running")
		}
	})
}
