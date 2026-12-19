package tmux

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gastownhall/gascity/internal/processgroup"
	"github.com/gastownhall/gascity/internal/runtime/proctable"
	"github.com/mattn/go-runewidth"
	"github.com/rivo/uniseg"
	"golang.org/x/text/unicode/norm"
)

const measuredClaudeVersion = "2.1.309"

// matchPastedComposer returns clipped only for a proven, detached viewport.
// Both the fresh-paste and same-delivery retry paths use this comparison.
func (t *Tmux) matchPastedComposer(ctx context.Context, target string, r composerReading, message, prefix string, allowTail bool) (clipped bool, err error) {
	if r.matches(message, 0) {
		return false, nil
	}
	pane := exactPaneTarget(target)
	out, err := t.runCtx(ctx, "display-message", "-p", "-t", pane, "#{pane_width}")
	if err != nil {
		return false, fmt.Errorf("reading pasted composer width: %w", err)
	}
	width, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || width <= 2 {
		return false, fmt.Errorf("invalid pasted composer width %q", out)
	}
	if r.matches(message, width-2) {
		return false, nil
	}
	// 2.1.309 reserves three prompt columns and one cursor column.
	// A clipped frame proves the last rows of this owned paste. An earlier
	// duplicate with identical final rows is invisible at the viewport cap.
	if !allowTail || len(r.rows) < 3 || !claudeWrappedTail(message, width-4, r.rows) {
		return false, errNudgeRenderingUnrecognized
	}
	// Sample the geometry and input together. A resize between the original
	// capture and this check must not turn an under-cap fragment into proof.
	const geometry = "#{pane_width}\t#{pane_height}\t#{alternate_on}\t#{pane_current_command}"
	out, err = t.runCtx(ctx, "display-message", "-p", "-t", pane, geometry, ";",
		"capture-pane", "-p", "-e", "-J", "-t", pane)
	if err != nil {
		return false, fmt.Errorf("observing Claude input viewport: %w", err)
	}
	header, frame, ok := strings.Cut(out, "\n")
	fields := strings.Split(header, "\t")
	if !ok || len(fields) != 4 || fields[0] != strconv.Itoa(width) || fields[2] != "1" {
		return false, errNudgeRenderingUnrecognized
	}
	height, err := strconv.Atoi(fields[1])
	if err != nil || height < 1 || len(r.rows) != max(3, height/2-5) ||
		!slices.Equal(r.rows, readNudgeComposer(frame, prefix, true).rows) {
		return false, errNudgeRenderingUnrecognized
	}
	// Some native builds use the version as their foreground command;
	// others report the executable name and publish the version by PID.
	if fields[3] != measuredClaudeVersion && !t.measuredClaudeProcess(ctx, pane, fields[3]) {
		return false, errNudgeRenderingUnrecognized
	}
	return true, nil
}

// claudeWrappedTail models the single-line printable input measured in
// 2.1.309. Its hard word wrap retains spaces in the layout, trims the start of
// soft continuations for display, and paints trailing spaces as row padding.
// Claude measures NFC text in terminal cells and splits on grapheme boundaries.
// Explicit newlines and terminal controls need a full paste.
func claudeWrappedTail(message string, width int, visible []string) bool {
	if width <= 0 || len(visible) == 0 {
		return false
	}
	message = norm.NFC.String(strings.ReplaceAll(message, "\t", claudePastedTab))
	if !utf8.ValidString(message) || strings.IndexFunc(message, unicode.IsControl) >= 0 {
		return false
	}
	var rows []string
	start, end, cells := 0, 0, 0
	newRow := func() {
		row := message[start:end]
		if start > 0 {
			row = strings.TrimLeftFunc(row, unicode.IsSpace)
		}
		rows = append(rows, strings.TrimRight(row, " "))
		start, cells = end, 0
	}
	for i, word := range strings.Split(message, " ") {
		if i > 0 {
			if cells == width {
				newRow()
			}
			end++ // The space occupies a cell even when it will be trimmed.
			cells++
		}
		room, wordWidth := width-cells, 0
		// The measured width table is for individual Unicode scalars.
		// Joined glyphs can have different widths and hard-break positions.
		if uniseg.GraphemeClusterCount(word) != utf8.RuneCountInString(word) {
			return false
		}
		for _, r := range word {
			w := claudeCellWidth(r)
			if w == 0 {
				return false
			}
			wordWidth += w
		}
		if wordWidth <= room {
			end += len(word)
			cells += wordWidth
			continue
		}
		if cells > 0 {
			// A long word starts in the remaining cells only if doing so
			// saves a row compared with breaking it on a fresh row.
			if (wordWidth-room+width-1)/width == (wordWidth+width-1)/width {
				newRow()
			}
		}
		for _, r := range word {
			n := claudeCellWidth(r)
			if n > width {
				return false
			}
			if cells+n > width {
				newRow()
			}
			end += utf8.RuneLen(r)
			cells += n
		}
	}
	newRow()
	return len(rows) > len(visible) && slices.Equal(rows[len(rows)-len(visible):], visible)
}

// Claude Code 2.1.309 embeds Bun 1.4.4. For printable single-scalar letters,
// numbers, punctuation and symbols its cell widths match go-runewidth's narrow
// mode except for the zero-width characters below. The class test checks the
// entire scalar table against the pinned Bun oracle. Zero means unmeasured or
// unsuitable for proving a clipped layout.
func claudeCellWidth(r rune) int {
	if r >= ' ' && r <= '~' {
		return 1
	}
	if !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsPunct(r) && !unicode.IsSymbol(r) {
		return 0
	}
	switch {
	case r == 0x0980, r == 0x0c80, r == 0x0d3a,
		r >= 0x1160 && r <= 0x11ff, r >= 0xd7b0 && r <= 0xd7c6, r >= 0xd7cb && r <= 0xd7fb:
		return 0
	}
	condition := runewidth.Condition{EastAsianWidth: false, StrictEmojiNeutral: true}
	return condition.RuneWidth(r)
}

// measuredClaudeProcess checks the running foreground process against Claude's
// native sessions/<pid>.json. The pane reference and process start distinguish
// a live record from a different pane or an earlier use of the same PID.
func (t *Tmux) measuredClaudeProcess(ctx context.Context, pane, command string) bool {
	if command != "claude" && command != "claude.exe" && command != "node" {
		return false
	}
	const identity = "#{pane_tty}\t#{HOME}\t#{CLAUDE_CONFIG_DIR}\t#{session_name}:#{window_id}.#{pane_id}"
	out, err := t.runCtx(ctx, "display-message", "-p", "-t", pane, identity)
	fields := strings.Split(strings.TrimSuffix(out, "\n"), "\t")
	if err != nil || len(fields) != 4 || !strings.HasPrefix(fields[0], "/dev/") {
		return false
	}
	root := fields[2]
	if root == "" {
		root = filepath.Join(fields[1], ".claude")
	}
	if !filepath.IsAbs(root) {
		return false
	}
	// Claude records UTC ps lstart on Darwin and /proc start ticks on Linux.
	ctx, cancel := context.WithTimeout(ctx, tmuxSubprocessTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-t", strings.TrimPrefix(fields[0], "/dev/"), "-o", "pid=,pgid=,tpgid=,lstart=")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	processes, err := processgroup.OutputCommand(ctx, cmd)
	if err != nil {
		return false
	}
	found := false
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
		version := claudeSessionVersion(root, pid, fields[3], start)
		if version != "" {
			if found || version != measuredClaudeVersion {
				return false
			}
			found = true
		}
	}
	return found
}

func claudeSessionVersion(root string, pid int, pane, start string) string {
	f, err := os.Open(filepath.Join(root, "sessions", strconv.Itoa(pid)+".json"))
	if err != nil {
		return ""
	}
	var record struct {
		PID                            int
		Kind, Tmux, Version, ProcStart string
	}
	err = json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&record)
	if closeErr := f.Close(); err != nil || closeErr != nil ||
		record.PID != pid || record.Kind != "interactive" || record.Tmux != pane ||
		strings.Join(strings.Fields(record.ProcStart), " ") != start {
		return ""
	}
	return record.Version
}
