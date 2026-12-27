package nudgepoller

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// LogMaxBytes is the size at which a poller's log is set aside as
	// <log>.1, in place of the one set aside before it. A poller key keeps
	// those two files and no more.
	LogMaxBytes = 1 << 20

	// LogRetention is how long the log of a poller that is gone can be read,
	// counted from its last line.
	LogRetention = 7 * 24 * time.Hour

	logSuffix      = ".log"
	setAsideSuffix = ".1"
)

// LogPath returns the log of the poller whose PID file is pidPath.
func LogPath(pidPath string) string {
	return strings.TrimSuffix(pidPath, ".pid") + logSuffix
}

// AttachLog makes cmd, a poller about to start, write its output to its log,
// after the lines of the pollers before it. It also removes the logs of other
// pollers that nobody needs any more. The caller holds the poller's PID lock and
// calls release once cmd has started.
//
// An error is for the caller to report and no reason not to start: a poller
// without a log still delivers. Its output is then discarded.
func AttachLog(cmd *exec.Cmd, pidPath string) (release func(), err error) {
	path := LogPath(pidPath)
	pruneErr := pruneLogs(filepath.Dir(pidPath), filepath.Base(path))
	log, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return func() {}, errors.Join(pruneErr, fmt.Errorf("opening the nudge poller's log: %w", err))
	}
	cmd.Stdout, cmd.Stderr = log, log
	return func() { _ = log.Close() }, errors.Join(pruneErr, TrimLog(pidPath, log))
}

// TrimLog sets the log of the poller at pidPath aside once it holds LogMaxBytes.
// A poller lives as long as its session, so it calls this for its own output
// while it runs. It does nothing when out is not that log, as when an operator
// runs a poller by hand.
func TrimLog(pidPath string, out *os.File) error {
	written, err := out.Stat()
	if err != nil {
		return fmt.Errorf("reading the size of the nudge poller's log: %w", err)
	}
	if !written.Mode().IsRegular() || written.Size() < LogMaxBytes {
		return nil
	}
	path := LogPath(pidPath)
	if log, err := os.Stat(path); err != nil || !os.SameFile(written, log) {
		return nil
	}
	// The poller goes on writing to the file it was started with, so the lines
	// move and the file stays. It is emptied even when they could not be kept:
	// a log on a full disk must not go on growing.
	copyErr := copyLog(path, path+setAsideSuffix)
	if err := out.Truncate(0); err != nil {
		return errors.Join(copyErr, fmt.Errorf("emptying the nudge poller's log: %w", err))
	}
	// Only a file opened without O_APPEND has an offset to go back from.
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		return errors.Join(copyErr, fmt.Errorf("rewinding the nudge poller's log: %w", err))
	}
	return copyErr
}

func copyLog(from, to string) (err error) {
	src, err := os.Open(from)
	if err != nil {
		return fmt.Errorf("setting the nudge poller's log aside: %w", err)
	}
	defer src.Close() //nolint:errcheck // read-only
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("setting the nudge poller's log aside: %w", err)
	}
	_, copyErr := io.Copy(dst, src)
	if err := errors.Join(copyErr, dst.Close()); err != nil {
		return fmt.Errorf("setting the nudge poller's log aside: %w", err)
	}
	return nil
}

// pruneLogs removes the logs in pollersDir that are empty or older than
// LogRetention. It spares keep and the logs of pollers that have a PID file. The
// directory lock keeps every other poller from starting meanwhile.
func pruneLogs(pollersDir, keep string) error {
	entries, err := os.ReadDir(pollersDir)
	if err != nil {
		return fmt.Errorf("looking for old nudge poller logs: %w", err)
	}
	present := make(map[string]bool, len(entries))
	for _, entry := range entries {
		present[entry.Name()] = true
	}
	var errs []error
	for _, entry := range entries {
		log := strings.TrimSuffix(entry.Name(), setAsideSuffix)
		stem, ok := strings.CutSuffix(log, logSuffix)
		if !ok || log == keep || present[stem+".pid"] || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil && info.Size() > 0 && time.Since(info.ModTime()) < LogRetention {
			continue
		}
		if err == nil {
			err = os.Remove(filepath.Join(pollersDir, entry.Name()))
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("removing an old nudge poller log: %w", err))
		}
	}
	return errors.Join(errs...)
}
