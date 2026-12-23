//go:build windows

package main

import (
	"os"
	"os/exec"
	"time"
)

func hookCutoffSignals() []os.Signal {
	return nil
}

func prepareProviderOpCommand(cmd *exec.Cmd) {
	// Windows provider cleanup remains direct-process-only until provider ops use job objects.
	cmd.Cancel = func() error {
		if cmd == nil || cmd.Process == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
}

func prepareHookRunCommand(cmd *exec.Cmd, _ time.Duration) func() {
	prepareProviderOpCommand(cmd)
	return func() {}
}
