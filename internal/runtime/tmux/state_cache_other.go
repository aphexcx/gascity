//go:build !darwin

package tmux

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/gastownhall/gascity/internal/processgroup"
)

func fetchProcessSnapshotForPanes(ctx context.Context, _ []string) (processSnapshot, error) {
	out, err := processgroup.OutputCommand(ctx, exec.CommandContext(ctx, "ps", processSnapshotPSArgs()...))
	if err != nil {
		return processSnapshot{}, fmt.Errorf("fetching process snapshot: %w", err)
	}
	return parseProcessSnapshot(string(out)), nil
}

func parseProcessSnapshot(out string) processSnapshot {
	processes := make([]processRuntimeState, 0)
	for _, line := range strings.Split(out, "\n") {
		process, ok := parseProcessSnapshotLineFixedColumns(line)
		if !ok {
			continue
		}
		processes = append(processes, process)
	}
	return newProcessSnapshot(processes)
}
