//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

func hookCutoffSignals() []os.Signal {
	return []os.Signal{syscall.SIGTERM}
}

func prepareProviderOpCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		return killProcessGroup(cmd, syscall.SIGKILL)
	}
}

// prepareHookRunCommand configures a `gc hook run` child in its own process
// group and sends SIGTERM to the group on timeout before escalating to SIGKILL
// after grace. Stopping the returned cleanup function cancels any pending
// SIGKILL timer once cmd.Run returns so a recycled pgid is never signaled.
func prepareHookRunCommand(cmd *exec.Cmd, grace time.Duration) func() {
	if grace < 20*time.Millisecond {
		prepareProviderOpCommand(cmd)
		return func() {}
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	var (
		mu       sync.Mutex
		finished bool
		timer    *time.Timer
	)
	cmd.Cancel = func() error {
		mu.Lock()
		if !finished && timer == nil {
			timer = time.AfterFunc(grace, func() {
				mu.Lock()
				done := finished
				mu.Unlock()
				if done {
					return
				}
				_ = killProcessGroup(cmd, syscall.SIGKILL)
			})
		}
		mu.Unlock()
		return killProcessGroup(cmd, syscall.SIGTERM)
	}
	return func() {
		mu.Lock()
		finished = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
	}
}

func killProcessGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err == nil {
		if killErr := syscall.Kill(-pgid, sig); killErr != nil &&
			!errors.Is(killErr, syscall.ESRCH) {
			return killErr
		}
		return nil
	}
	if sig == syscall.SIGKILL {
		if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			return killErr
		}
		return nil
	}
	if sigErr := cmd.Process.Signal(sig); sigErr != nil && !errors.Is(sigErr, os.ErrProcessDone) && !errors.Is(sigErr, syscall.ESRCH) {
		return sigErr
	}
	return nil
}
