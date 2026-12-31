//go:build !darwin || !cgo

package processgroup

import (
	"context"
	"errors"
	"os/exec"
)

// RunCommand executes cmd. On Darwin with CGO enabled, this uses posix_spawn(2);
// on other targets it delegates directly to cmd.Run().
func RunCommand(ctx context.Context, cmd *exec.Cmd) error {
	if cmd == nil {
		return errors.New("processgroup: nil command")
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return cmd.Run()
}

// OutputCommand runs cmd and returns its standard output.
func OutputCommand(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	if cmd == nil {
		return nil, errors.New("processgroup: nil command")
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return cmd.Output()
}

// CombinedOutputCommand runs cmd and returns its combined standard output and
// standard error.
func CombinedOutputCommand(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	if cmd == nil {
		return nil, errors.New("processgroup: nil command")
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return cmd.CombinedOutput()
}

// startDetachedImpl starts cmd and returns the wait that reaps it. The caller
// starts that wait.
func startDetachedImpl(cmd *exec.Cmd) (wait func(), err error) {
	if cmd == nil {
		return nil, errors.New("processgroup: nil command")
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() { _ = cmd.Wait() }, nil
}
