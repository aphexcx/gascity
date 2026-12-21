//go:build darwin

package tmux

import (
	"context"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type ttyForegroundProcess struct {
	PID   int
	Start string
}

// foregroundTTYProcesses returns foreground process-group members attached to
// ttyPath on Darwin using native stat + kern.proc.all without execing `ps`.
func foregroundTTYProcesses(ctx context.Context, ttyPath string) ([]ttyForegroundProcess, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Stat(ttyPath, &st); err != nil {
		return nil, err
	}
	kprocs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	out := make([]ttyForegroundProcess, 0, 4)
	for _, kp := range kprocs {
		pid := int(kp.Proc.P_pid)
		if pid <= 1 {
			continue
		}
		if kp.Eproc.Tdev != st.Rdev || kp.Eproc.Pgid != kp.Eproc.Tpgid {
			continue
		}
		if kp.Proc.P_starttime.Sec <= 0 {
			continue
		}
		start := strings.Join(strings.Fields(time.Unix(kp.Proc.P_starttime.Sec, 0).UTC().Format(time.ANSIC)), " ")
		out = append(out, ttyForegroundProcess{
			PID:   pid,
			Start: start,
		})
	}
	return out, nil
}
