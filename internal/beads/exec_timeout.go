package beads

import (
	"os/exec"
	"time"
)

// commandTreeWaitDelay bounds how long Wait keeps reading a killed command
// tree's output pipes before returning.
const commandTreeWaitDelay = 2 * time.Second

// KillTreeOnCancel makes a command built with exec.CommandContext die with its
// whole process tree when its context ends. The command starts in a process
// group of its own, cancellation kills that group rather than only the direct
// child, and Wait stops reading the tree's output pipes commandTreeWaitDelay
// after the kill. A bd (or a script running bd) that its caller timed out on
// therefore leaves no child behind still running a store query. Call it before
// the command starts.
func KillTreeOnCancel(cmd *exec.Cmd) {
	prepareCommandForTimeout(cmd)
	cmd.Cancel = func() error {
		return killCommandTree(cmd)
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = commandTreeWaitDelay
	}
}
