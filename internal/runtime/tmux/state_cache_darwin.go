//go:build darwin

package tmux

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// fetchProcessSnapshotForPanes captures the OS process table natively via
// Darwin sysctl (kern.proc.all + targeted kern.procargs2) with zero ps execs.
// When panePIDs is non-empty, argv resolution via kern.procargs2 is restricted
// to those pane PIDs and their descendant subtrees (up to
// maxProcessDescendantDepth). When panePIDs is nil, argv is resolved for all
// processes owned by the current UID.
func fetchProcessSnapshotForPanes(ctx context.Context, panePIDs []string) (processSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return processSnapshot{}, fmt.Errorf("fetching Darwin process snapshot: %w", err)
	}
	kprocs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return processSnapshot{}, fmt.Errorf("fetching Darwin process snapshot via kern.proc.all: %w", err)
	}

	processes := make([]processRuntimeState, 0, len(kprocs))
	pidIndex := make(map[string]int, len(kprocs))
	pidNumeric := make(map[string]int, len(kprocs))
	children := make(map[string][]string, len(kprocs))
	selfUID := uint32(os.Getuid())
	var selfUIDPIDs []string

	for _, kp := range kprocs {
		pid := int(kp.Proc.P_pid)
		ppid := int(kp.Eproc.Ppid)
		if pid <= 0 {
			continue
		}
		pidStr := strconv.Itoa(pid)
		ppidStr := strconv.Itoa(ppid)
		comm := strings.TrimSpace(unix.ByteSliceToString(kp.Proc.P_comm[:]))
		idx := len(processes)
		processes = append(processes, processRuntimeState{
			PID:     pidStr,
			PPID:    ppidStr,
			Command: comm,
		})
		pidIndex[pidStr] = idx
		pidNumeric[pidStr] = pid
		if ppidStr != "" {
			children[ppidStr] = append(children[ppidStr], pidStr)
		}
		if panePIDs == nil && kp.Eproc.Ucred.Uid == selfUID {
			selfUIDPIDs = append(selfUIDPIDs, pidStr)
		}
	}

	var targetPIDs []string
	if panePIDs != nil {
		targetPIDs = collectPaneSubtreePIDs(panePIDs, pidIndex, children, maxProcessDescendantDepth)
	} else {
		targetPIDs = selfUIDPIDs
	}

	for _, pidStr := range targetPIDs {
		if ctx.Err() != nil {
			break
		}
		pid, ok := pidNumeric[pidStr]
		if !ok || pid <= 0 {
			continue
		}
		execPath, argv, err := darwinProcArgs2(pid)
		if err != nil {
			continue
		}
		idx := pidIndex[pidStr]
		proc := &processes[idx]
		if len(argv) > 0 {
			proc.Args = strings.Join(argv, " ")
		}
		// p_comm in kinfo_proc is truncated to MAXCOMLEN (15 bytes + NUL).
		// Recover the full executable basename from kern.procargs2 when p_comm
		// is empty or appears truncated.
		if execBase := filepath.Base(strings.TrimSpace(execPath)); execBase != "" && execBase != "." && execBase != string(filepath.Separator) {
			if proc.Command == "" || (len(proc.Command) >= 15 && strings.HasPrefix(execBase, proc.Command)) {
				proc.Command = execBase
			}
		}
		if proc.Command == "" && len(argv) > 0 {
			proc.Command = filepath.Base(strings.TrimSpace(argv[0]))
		}
	}

	if err := ctx.Err(); err != nil {
		return processSnapshot{}, fmt.Errorf("reading Darwin process arguments: %w", err)
	}
	return newProcessSnapshot(processes), nil
}

func collectPaneSubtreePIDs(panePIDs []string, pidIndex map[string]int, children map[string][]string, maxDepth int) []string {
	type queueItem struct {
		pid   string
		depth int
	}
	seen := make(map[string]struct{}, len(panePIDs)*4)
	queue := make([]queueItem, 0, len(panePIDs)*4)
	out := make([]string, 0, len(panePIDs)*4)

	for _, raw := range panePIDs {
		pid := strings.TrimSpace(raw)
		if pid == "" {
			continue
		}
		if _, exists := pidIndex[pid]; !exists {
			continue
		}
		if _, dup := seen[pid]; dup {
			continue
		}
		seen[pid] = struct{}{}
		queue = append(queue, queueItem{pid: pid, depth: 0})
		out = append(out, pid)
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth >= maxDepth {
			continue
		}
		for _, child := range children[cur.pid] {
			if _, dup := seen[child]; dup {
				continue
			}
			seen[child] = struct{}{}
			queue = append(queue, queueItem{pid: child, depth: cur.depth + 1})
			out = append(out, child)
		}
	}
	return out
}

func darwinProcArgs2(pid int) (string, []string, error) {
	data, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", nil, err
	}
	return parseDarwinProcArgs2(data)
}

// parseDarwinProcArgs2 extracts execPath and argv from Darwin's kern.procargs2
// buffer: little-endian uint32 argc, NUL-terminated executable path, NUL
// padding, then argc NUL-terminated argv strings.
func parseDarwinProcArgs2(data []byte) (string, []string, error) {
	const argcSize = 4
	if len(data) < argcSize {
		return "", nil, fmt.Errorf("procargs2 buffer too short: %d", len(data))
	}
	argcValue := binary.LittleEndian.Uint32(data[:argcSize])
	if uint64(argcValue) > uint64(len(data)) {
		return "", nil, fmt.Errorf("procargs2 argc %d exceeds buffer size %d", argcValue, len(data))
	}
	argc := int(argcValue)

	rest := data[argcSize:]
	execEnd := bytes.IndexByte(rest, 0)
	if execEnd < 0 {
		return "", nil, fmt.Errorf("procargs2 buffer missing terminated exec path")
	}
	execPath := string(rest[:execEnd])
	rest = rest[execEnd+1:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}

	argv := make([]string, 0, argc)
	for len(argv) < argc {
		argEnd := bytes.IndexByte(rest, 0)
		if argEnd < 0 {
			return execPath, argv, fmt.Errorf("procargs2 ended after %d of %d arguments", len(argv), argc)
		}
		argv = append(argv, string(rest[:argEnd]))
		rest = rest[argEnd+1:]
	}
	return execPath, argv, nil
}
