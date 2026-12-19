//go:build !darwin

package tmux

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/processgroup"
	"github.com/gastownhall/gascity/internal/runtime/proctable"
)

type ttyForegroundProcess struct {
	PID   int
	Start string
}

func foregroundTTYProcesses(ctx context.Context, ttyPath string) ([]ttyForegroundProcess, error) {
	// Claude records UTC ps lstart on BSDs and /proc start ticks on Linux.
	ctx, cancel := context.WithTimeout(ctx, tmuxSubprocessTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-t", strings.TrimPrefix(ttyPath, "/dev/"), "-o", "pid=,pgid=,tpgid=,lstart=")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	processes, err := processgroup.OutputCommand(ctx, cmd)
	if err != nil {
		return nil, err
	}
	var out []ttyForegroundProcess
	for line := range strings.SplitSeq(string(processes), "\n") {
		process := strings.Fields(line)
		if len(process) != 8 || process[1] != process[2] {
			continue
		}
		pid, err := strconv.Atoi(process[0])
		if err != nil || pid <= 1 {
			continue
		}
		start := strings.Join(process[3:], " ")
		if runtime.GOOS == "linux" {
			identity, err := proctable.ProcessIdentity(pid)
			if err != nil {
				continue
			}
			_, start, _ = strings.Cut(identity, ":")
		}
		out = append(out, ttyForegroundProcess{
			PID:   pid,
			Start: start,
		})
	}
	return out, nil
}
