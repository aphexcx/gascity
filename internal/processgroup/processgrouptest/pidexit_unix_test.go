//go:build !windows

package processgrouptest

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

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
