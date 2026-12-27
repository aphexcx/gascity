//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func prepareProviderOpCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		if cmd == nil || cmd.Process == nil {
			return nil
		}
		pgid, err := syscall.Getpgid(cmd.Process.Pid)
		if err == nil {
			if killErr := syscall.Kill(-pgid, syscall.SIGKILL); killErr != nil &&
				!errors.Is(killErr, syscall.ESRCH) {
				return killErr
			}
			return nil
		}
		if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			return killErr
		}
		return nil
	}
}

// prepareHookRunCommand is prepareProviderOpCommand for the command of gc hook
// run, which is asked to stop before it is killed (hookStopGrace). The caller
// calls the function it returns when the command has ended. It kills what a
// stopped command has left behind in its process group.
func prepareHookRunCommand(cmd *exec.Cmd) (ended func()) {
	prepareProviderOpCommand(cmd)
	var kill *time.Timer
	// The group's number is the command's pid, and is not given to another as long
	// as anything is in the group.
	signalGroup := func(sig syscall.Signal) error {
		err := syscall.Kill(-cmd.Process.Pid, sig)
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
			// It ended by itself, so os/exec reports its own status. macOS says
			// EPERM as long as nobody has waited for it.
			return os.ErrProcessDone
		}
		return err
	}
	cmd.Cancel = func() error {
		kill = time.AfterFunc(hookStopGrace, func() { _ = signalGroup(syscall.SIGKILL) })
		return signalGroup(syscall.SIGTERM)
	}
	cmd.WaitDelay += hookStopGrace
	return func() {
		if kill != nil && kill.Stop() {
			_ = signalGroup(syscall.SIGKILL)
		}
	}
}
