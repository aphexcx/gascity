package nudgepoller

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func writeLogFile(t *testing.T, path string, content []byte, age time.Duration) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func requireContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s holds %d bytes, want %d", filepath.Base(path), len(got), len(want))
	}
}

func TestAttachLogKeepsEarlierLinesUpToItsLimit(t *testing.T) {
	pidPath := filepath.Join(t.TempDir(), "key.pid")
	path := LogPath(pidPath)
	attach := func(line string) {
		t.Helper()
		cmd := new(exec.Cmd)
		release, err := AttachLog(cmd, pidPath)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if cmd.Stdout != cmd.Stderr {
			t.Error("the poller's two outputs go to different places")
		}
		if _, err := cmd.Stderr.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	attach("one\n")
	attach("two\n")
	requireContent(t, path, []byte("one\ntwo\n"))

	full := bytes.Repeat([]byte("x"), LogMaxBytes)
	writeLogFile(t, path, full, 0)
	attach("three\n")
	requireContent(t, path, []byte("three\n"))
	requireContent(t, path+".1", full)
}

func TestAttachLogWithoutALogLeavesTheOutputAlone(t *testing.T) {
	pidPath := filepath.Join(t.TempDir(), "key.pid")
	if err := os.Mkdir(LogPath(pidPath), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := new(exec.Cmd)
	release, err := AttachLog(cmd, pidPath)
	if err == nil {
		t.Error("nobody is told that the log could not be opened")
	}
	if cmd.Stdout != nil || cmd.Stderr != nil {
		t.Errorf("output = %v, %v, want none", cmd.Stdout, cmd.Stderr)
	}
	release()
}

func TestAttachLogRemovesLogsNobodyNeeds(t *testing.T) {
	dir := t.TempDir()
	old := LogRetention + time.Hour
	for name, age := range map[string]time.Duration{
		"gone-old.log": old, "gone-old.log.1": old,
		"gone-new.log": time.Hour, "gone-new.log.1": time.Hour,
		"quiet.log": old, "quiet.log.1": old, "quiet.pid": old,
		"own.log": old, "own.log.1": old,
		"gone-old.pid.lock": old, LockFileName: old,
	} {
		writeLogFile(t, filepath.Join(dir, name), []byte("line\n"), age)
	}
	writeLogFile(t, filepath.Join(dir, "gone-empty.log"), nil, time.Minute)
	writeLogFile(t, filepath.Join(dir, "running-empty.log"), nil, old)
	writeLogFile(t, filepath.Join(dir, "running-empty.pid"), []byte("1\n"), old)

	release, err := AttachLog(new(exec.Cmd), filepath.Join(dir, "own.pid"))
	if err != nil {
		t.Fatal(err)
	}
	release()

	for name, want := range map[string]bool{
		"gone-old.log": false, "gone-old.log.1": false, "gone-empty.log": false,
		"gone-new.log": true, "gone-new.log.1": true,
		"quiet.log": true, "quiet.log.1": true, "quiet.pid": true,
		"running-empty.log": true, "running-empty.pid": true,
		"own.log": true, "own.log.1": true,
		"gone-old.pid.lock": true, LockFileName: true,
	} {
		_, err := os.Stat(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if kept := err == nil; kept != want {
			t.Errorf("%s kept = %t, want %t", name, kept, want)
		}
	}
}

func TestTrimLogKeepsARunningPollersLogInBounds(t *testing.T) {
	for name, mode := range map[string]int{"append": os.O_APPEND, "offset": 0} {
		t.Run(name, func(t *testing.T) {
			pidPath := filepath.Join(t.TempDir(), "key.pid")
			out, err := os.OpenFile(LogPath(pidPath), os.O_CREATE|os.O_WRONLY|mode, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close() //nolint:errcheck
			almost := bytes.Repeat([]byte("x"), LogMaxBytes-1)
			if _, err := out.Write(almost); err != nil {
				t.Fatal(err)
			}
			if err := TrimLog(pidPath, out); err != nil {
				t.Fatal(err)
			}
			requireContent(t, LogPath(pidPath), almost)
			for _, line := range []string{"\n", "next\n"} {
				if _, err := out.WriteString(line); err != nil {
					t.Fatal(err)
				}
				if err := TrimLog(pidPath, out); err != nil {
					t.Fatal(err)
				}
			}
			requireContent(t, LogPath(pidPath), []byte("next\n"))
			requireContent(t, LogPath(pidPath)+".1", append(almost, '\n'))
		})
	}
}

// A log that cannot be set aside is emptied all the same.
func TestTrimLogBoundsALogItCannotKeep(t *testing.T) {
	pidPath := filepath.Join(t.TempDir(), "key.pid")
	if err := os.Mkdir(LogPath(pidPath)+".1", 0o755); err != nil {
		t.Fatal(err)
	}
	writeLogFile(t, LogPath(pidPath), bytes.Repeat([]byte("x"), LogMaxBytes), 0)
	out, err := os.OpenFile(LogPath(pidPath), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close() //nolint:errcheck
	if err := TrimLog(pidPath, out); err == nil {
		t.Error("nobody is told that the lines were lost")
	}
	requireContent(t, LogPath(pidPath), nil)
}

// An operator who runs a poller by hand owns the file its output goes to.
func TestTrimLogLeavesAnotherFileAlone(t *testing.T) {
	dir := t.TempDir()
	full := bytes.Repeat([]byte("x"), LogMaxBytes)
	theirs := filepath.Join(dir, "theirs.txt")
	writeLogFile(t, theirs, full, 0)
	writeLogFile(t, filepath.Join(dir, "key.log"), full, 0)
	out, err := os.OpenFile(theirs, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close() //nolint:errcheck
	if err := TrimLog(filepath.Join(dir, "key.pid"), out); err != nil {
		t.Fatal(err)
	}
	requireContent(t, theirs, full)
	requireContent(t, filepath.Join(dir, "key.log"), full)
}
