//go:build darwin && cgo

package processgroup

/*
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <spawn.h>
#include <stdlib.h>
#include <unistd.h>

typedef struct {
	int src_fd;
	int dst_fd;
	int open_devnull; // 0 = dup2/inherit src_fd -> dst_fd; 1 = /dev/null O_RDONLY; 2 = /dev/null O_WRONLY
} gc_fd_action;

static char **gc_alloc_cstr_array(size_t n) {
	return (char **)calloc(n, sizeof(char *));
}

static void gc_set_cstr_array(char **arr, size_t idx, char *val) {
	arr[idx] = val;
}

static void gc_free_cstr_array(char **arr, size_t n) {
	if (arr == NULL) {
		return;
	}
	for (size_t i = 0; i < n; i++) {
		free(arr[i]);
	}
	free(arr);
}

static int gc_posix_spawn(
	pid_t *out_pid,
	const char *path,
	char *const argv[],
	char *const envp[],
	const char *chdir_path,
	int setpgid,
	pid_t pgid,
	const gc_fd_action *fd_actions,
	int num_fd_actions
) {
	posix_spawn_file_actions_t fa;
	int rc = posix_spawn_file_actions_init(&fa);
	if (rc != 0) {
		return rc;
	}

	posix_spawnattr_t attr;
	rc = posix_spawnattr_init(&attr);
	if (rc != 0) {
		posix_spawn_file_actions_destroy(&fa);
		return rc;
	}

	short flags = POSIX_SPAWN_CLOEXEC_DEFAULT | POSIX_SPAWN_SETSIGMASK;
	if (setpgid) {
		flags |= POSIX_SPAWN_SETPGROUP;
		rc = posix_spawnattr_setpgroup(&attr, pgid);
		if (rc != 0) {
			goto cleanup;
		}
	}

	sigset_t empty_mask;
	sigemptyset(&empty_mask);
	rc = posix_spawnattr_setsigmask(&attr, &empty_mask);
	if (rc != 0) {
		goto cleanup;
	}

	rc = posix_spawnattr_setflags(&attr, flags);
	if (rc != 0) {
		goto cleanup;
	}

	if (chdir_path != NULL && chdir_path[0] != '\0') {
#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wdeprecated-declarations"
		rc = posix_spawn_file_actions_addchdir_np(&fa, chdir_path);
#pragma clang diagnostic pop
		if (rc != 0) {
			goto cleanup;
		}
	}

	for (int i = 0; i < num_fd_actions; i++) {
		const gc_fd_action *a = &fd_actions[i];
		if (a->open_devnull == 1) {
			rc = posix_spawn_file_actions_addopen(&fa, a->dst_fd, "/dev/null", O_RDONLY, 0);
		} else if (a->open_devnull == 2) {
			rc = posix_spawn_file_actions_addopen(&fa, a->dst_fd, "/dev/null", O_WRONLY, 0);
		} else if (a->src_fd == a->dst_fd) {
			rc = posix_spawn_file_actions_addinherit_np(&fa, a->dst_fd);
		} else {
			rc = posix_spawn_file_actions_adddup2(&fa, a->src_fd, a->dst_fd);
		}
		if (rc != 0) {
			goto cleanup;
		}
	}

	rc = posix_spawn(out_pid, path, &fa, &attr, argv, envp);

cleanup:
	posix_spawnattr_destroy(&attr);
	posix_spawn_file_actions_destroy(&fa);
	return rc;
}
*/
import "C"

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// RunCommand executes cmd using posix_spawn(2) on Darwin to avoid fork()-induced
// copy-on-write page faults in large long-running processes such as the
// supervisor. Commands using unsupported attributes fall back to cmd.Run().
func RunCommand(ctx context.Context, cmd *exec.Cmd) error {
	if cmd == nil {
		return errors.New("processgroup: nil command")
	}
	if cmd.Err != nil {
		return cmd.Err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if !canUsePosixSpawn(cmd) {
		return cmd.Run()
	}
	return runPosixSpawn(ctx, cmd)
}

// OutputCommand runs cmd and returns its standard output, mirroring
// (*exec.Cmd).Output() while avoiding Darwin fork() COW faults.
func OutputCommand(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	if cmd == nil {
		return nil, errors.New("processgroup: nil command")
	}
	if cmd.Stdout != nil {
		return nil, errors.New("exec: Stdout already set")
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout

	captureErr := cmd.Stderr == nil
	var stderr *prefixSuffixSaver
	if captureErr {
		stderr = &prefixSuffixSaver{N: 32 << 10}
		cmd.Stderr = stderr
	}
	err := RunCommand(ctx, cmd)
	if err != nil && captureErr {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			ee.Stderr = stderr.Bytes()
		}
	}
	return stdout.Bytes(), err
}

// CombinedOutputCommand runs cmd and returns its combined standard output and
// standard error, mirroring (*exec.Cmd).CombinedOutput() while avoiding Darwin
// fork() COW faults.
func CombinedOutputCommand(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	if cmd == nil {
		return nil, errors.New("processgroup: nil command")
	}
	if cmd.Stdout != nil {
		return nil, errors.New("exec: Stdout already set")
	}
	if cmd.Stderr != nil {
		return nil, errors.New("exec: Stderr already set")
	}
	var b bytes.Buffer
	cmd.Stdout = &b
	cmd.Stderr = &b
	err := RunCommand(ctx, cmd)
	return b.Bytes(), err
}

// startDetachedImpl starts cmd and returns the wait that reaps it. The caller
// starts that wait.
func startDetachedImpl(cmd *exec.Cmd) (wait func(), err error) {
	if cmd == nil {
		return nil, errors.New("processgroup: nil command")
	}
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	if !canUsePosixSpawnDetached(cmd) {
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return func() { _ = cmd.Wait() }, nil
	}
	proc, err := startDetachedPosixSpawn(cmd)
	if err != nil {
		return nil, err
	}
	cmd.Process = proc
	return func() { _, _ = proc.Wait() }, nil
}

func canUsePosixSpawn(cmd *exec.Cmd) bool {
	// Let os/exec report invalid strings before C.CString can truncate
	// them. Environ already discards invalid entries, so inspect Env here.
	hasNUL := func(s string) bool { return strings.IndexByte(s, 0) >= 0 }
	if cmd.Path == "" || hasNUL(cmd.Path) || hasNUL(cmd.Dir) ||
		slices.ContainsFunc(cmd.Args, hasNUL) || slices.ContainsFunc(cmd.Env, hasNUL) {
		return false
	}
	if len(cmd.ExtraFiles) > 0 {
		return false
	}
	// If Path has no directory separator, defer to os/exec error semantics.
	if filepath.Base(cmd.Path) == cmd.Path {
		return false
	}
	// Avoid ambiguity around relative Path + non-empty Dir.
	if cmd.Dir != "" && !filepath.IsAbs(cmd.Path) {
		return false
	}
	if sys := cmd.SysProcAttr; sys != nil {
		if sys.Chroot != "" || sys.Credential != nil || sys.Ptrace || sys.Setsid ||
			sys.Setctty || sys.Noctty || sys.Foreground || sys.Ctty != 0 {
			return false
		}
		if sys.Pgid < 0 {
			return false
		}
	}
	// Avoid source/destination FD overlap below fd 3.
	if f, ok := cmd.Stdin.(*os.File); ok {
		fd := int(f.Fd())
		if fd < 3 && fd != 0 {
			return false
		}
	}
	if f, ok := cmd.Stdout.(*os.File); ok {
		fd := int(f.Fd())
		if fd < 3 && fd != 1 {
			return false
		}
	}
	if f, ok := cmd.Stderr.(*os.File); ok {
		fd := int(f.Fd())
		if fd < 3 && fd != 2 {
			return false
		}
	}
	return true
}

func canUsePosixSpawnDetached(cmd *exec.Cmd) bool {
	if !canUsePosixSpawn(cmd) {
		return false
	}
	// Detached spawns do not retain parent pipe-pumping goroutines.
	if cmd.Stdin != nil {
		if _, ok := cmd.Stdin.(*os.File); !ok {
			return false
		}
	}
	if !isDirectDetachedWriter(cmd.Stdout) || !isDirectDetachedWriter(cmd.Stderr) {
		return false
	}
	return true
}

func isDirectDetachedWriter(w io.Writer) bool {
	if w == nil || w == io.Discard {
		return true
	}
	_, ok := w.(*os.File)
	return ok
}

func sameWriter(a, b io.Writer) bool {
	if a == nil || b == nil {
		return false
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	return ta == tb && ta.Comparable() && a == b
}

func startDetachedPosixSpawn(cmd *exec.Cmd) (*os.Process, error) {
	var actions [3]C.gc_fd_action
	var keepAlive []any

	if f, ok := cmd.Stdin.(*os.File); ok {
		actions[0] = C.gc_fd_action{src_fd: C.int(f.Fd()), dst_fd: 0}
		keepAlive = append(keepAlive, f)
	} else {
		actions[0] = C.gc_fd_action{dst_fd: 0, open_devnull: 1}
	}

	if f, ok := cmd.Stdout.(*os.File); ok {
		actions[1] = C.gc_fd_action{src_fd: C.int(f.Fd()), dst_fd: 1}
		keepAlive = append(keepAlive, f)
	} else {
		actions[1] = C.gc_fd_action{dst_fd: 1, open_devnull: 2}
	}

	if f, ok := cmd.Stderr.(*os.File); ok {
		actions[2] = C.gc_fd_action{src_fd: C.int(f.Fd()), dst_fd: 2}
		keepAlive = append(keepAlive, f)
	} else {
		actions[2] = C.gc_fd_action{dst_fd: 2, open_devnull: 2}
	}

	pid, err := invokePosixSpawn(cmd, actions[:])
	runtime.KeepAlive(keepAlive)
	if err != nil {
		return nil, err
	}
	return os.FindProcess(pid)
}

func closeFiles(files []*os.File) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

func watchSpawnCancel(ctx context.Context, cmd *exec.Cmd, kill func() error, waitDone <-chan struct{}, parentPipes []*os.File, copies <-chan error) (*time.Timer, error) {
	select {
	case <-waitDone:
		return nil, nil
	case <-ctx.Done():
	}
	cancel := cmd.Cancel
	if cancel == nil {
		cancel = kill
	}
	var cancelErr error
	if err := cancel(); err == nil {
		cancelErr = ctx.Err()
	} else if !errors.Is(err, os.ErrProcessDone) {
		cancelErr = fmt.Errorf("exec: canceling Cmd: %w", err)
	}
	if cmd.WaitDelay == 0 {
		return nil, cancelErr
	}
	timer := time.NewTimer(cmd.WaitDelay)
	select {
	case <-waitDone:
		return timer, cancelErr
	case <-timer.C:
		if err := kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			cancelErr = fmt.Errorf("exec: killing Cmd: %w", err)
		}
		// Wait drains one result per pipe only after this watcher returns.
		// Report the expired delay before closing an outstanding copy can
		// turn it into a misleading file-closed error.
		if cancelErr == nil && len(copies) < len(parentPipes) {
			cancelErr = exec.ErrWaitDelay
		}
		closeFiles(parentPipes)
		return nil, cancelErr
	}
}

func runPosixSpawn(ctx context.Context, cmd *exec.Cmd) error {
	var actions [3]C.gc_fd_action
	var keepAlive []any
	var childClose []*os.File
	var parentPipes []*os.File

	cleanupOnError := func() {
		closeFiles(childClose)
		closeFiles(parentPipes)
	}

	var copyFns []func() error

	// Stdin (fd 0).
	switch in := cmd.Stdin.(type) {
	case nil:
		actions[0] = C.gc_fd_action{dst_fd: 0, open_devnull: 1}
	case *os.File:
		actions[0] = C.gc_fd_action{src_fd: C.int(in.Fd()), dst_fd: 0}
		keepAlive = append(keepAlive, in)
	default:
		pr, pw, err := os.Pipe()
		if err != nil {
			cleanupOnError()
			return err
		}
		actions[0] = C.gc_fd_action{src_fd: C.int(pr.Fd()), dst_fd: 0}
		childClose = append(childClose, pr)
		parentPipes = append(parentPipes, pw)
		keepAlive = append(keepAlive, pr)
		copyFns = append(copyFns, func() error {
			_, err := io.Copy(pw, in)
			closeErr := pw.Close()
			// As in os/exec, a child may exit without consuming all stdin.
			var pe *os.PathError
			if errors.As(err, &pe) && pe.Op == "write" && pe.Path == "|1" && errors.Is(pe.Err, syscall.EPIPE) {
				err = nil
			}
			if err != nil {
				return err
			}
			return closeErr
		})
	}

	// Stdout (fd 1) and Stderr (fd 2).
	if sameWriter(cmd.Stdout, cmd.Stderr) && cmd.Stdout != io.Discard {
		if f, ok := cmd.Stdout.(*os.File); ok {
			fd := C.int(f.Fd())
			actions[1] = C.gc_fd_action{src_fd: fd, dst_fd: 1}
			actions[2] = C.gc_fd_action{src_fd: fd, dst_fd: 2}
			keepAlive = append(keepAlive, f)
		} else {
			pr, pw, err := os.Pipe()
			if err != nil {
				cleanupOnError()
				return err
			}
			actions[1] = C.gc_fd_action{src_fd: C.int(pw.Fd()), dst_fd: 1}
			actions[2] = C.gc_fd_action{src_fd: C.int(pw.Fd()), dst_fd: 2}
			childClose = append(childClose, pw)
			parentPipes = append(parentPipes, pr)
			keepAlive = append(keepAlive, pw)
			w := cmd.Stdout
			copyFns = append(copyFns, func() error {
				_, err := io.Copy(w, pr)
				closeErr := pr.Close()
				if err != nil {
					return err
				}
				return closeErr
			})
		}
	} else {
		setupWriter := func(w io.Writer, targetFD int) error {
			if w == nil || w == io.Discard {
				actions[targetFD] = C.gc_fd_action{dst_fd: C.int(targetFD), open_devnull: 2}
				return nil
			}
			if f, ok := w.(*os.File); ok {
				actions[targetFD] = C.gc_fd_action{src_fd: C.int(f.Fd()), dst_fd: C.int(targetFD)}
				keepAlive = append(keepAlive, f)
				return nil
			}
			pr, pw, err := os.Pipe()
			if err != nil {
				return err
			}
			actions[targetFD] = C.gc_fd_action{src_fd: C.int(pw.Fd()), dst_fd: C.int(targetFD)}
			childClose = append(childClose, pw)
			parentPipes = append(parentPipes, pr)
			keepAlive = append(keepAlive, pw)
			copyFns = append(copyFns, func() error {
				_, err := io.Copy(w, pr)
				closeErr := pr.Close()
				if err != nil {
					return err
				}
				return closeErr
			})
			return nil
		}
		if err := setupWriter(cmd.Stdout, 1); err != nil {
			cleanupOnError()
			return err
		}
		if err := setupWriter(cmd.Stderr, 2); err != nil {
			cleanupOnError()
			return err
		}
	}

	pid, err := invokePosixSpawn(cmd, actions[:])
	runtime.KeepAlive(keepAlive)
	// Always close child pipe ends in parent immediately after spawn.
	closeFiles(childClose)
	if err != nil {
		closeFiles(parentPipes)
		return err
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		closeFiles(parentPipes)
		return err
	}
	cmd.Process = proc

	ioErrCh := make(chan error, len(copyFns))
	for _, fn := range copyFns {
		go func(f func() error) { ioErrCh <- f() }(fn)
	}

	// One deadline covers both the child and its pipes. When cancellation
	// starts the timer, a successful exit does not restart it.
	var cancelErr error
	var timer *time.Timer
	var waitDone, watchDone chan struct{}
	if ctx != nil && ctx.Done() != nil {
		waitDone, watchDone = make(chan struct{}), make(chan struct{})
		go func() {
			defer close(watchDone)
			timer, cancelErr = watchSpawnCancel(ctx, cmd, proc.Kill, waitDone, parentPipes, ioErrCh)
		}()
	}

	ps, waitErr := proc.Wait()
	cmd.ProcessState = ps
	if waitDone != nil {
		close(waitDone)
		<-watchDone
	}

	var copyErr error
	var deadline <-chan time.Time
	if timer == nil && cmd.WaitDelay > 0 && len(ioErrCh) < len(copyFns) && cancelErr == nil {
		timer = time.NewTimer(cmd.WaitDelay)
	}
	if timer != nil {
		defer timer.Stop()
		deadline = timer.C
	}
	for range copyFns {
		select {
		case err := <-ioErrCh:
			if copyErr == nil {
				copyErr = err
			}
		case <-deadline:
			deadline = nil
			closeFiles(parentPipes)
			copyErr = exec.ErrWaitDelay
			<-ioErrCh
		}
	}
	if waitErr != nil {
		return waitErr
	}
	if ps != nil && !ps.Success() {
		return &exec.ExitError{ProcessState: ps}
	}
	if cancelErr != nil {
		return cancelErr
	}
	return copyErr
}

func invokePosixSpawn(cmd *exec.Cmd, actions []C.gc_fd_action) (int, error) {
	args := cmd.Args
	if len(args) == 0 {
		args = []string{cmd.Path}
	}
	env := cmd.Environ()

	cPath := C.CString(cmd.Path)
	defer C.free(unsafe.Pointer(cPath))

	var cDir *C.char
	if cmd.Dir != "" {
		cDir = C.CString(cmd.Dir)
		defer C.free(unsafe.Pointer(cDir))
	}

	cArgv := C.gc_alloc_cstr_array(C.size_t(len(args) + 1))
	if cArgv == nil {
		return 0, syscall.ENOMEM
	}
	defer C.gc_free_cstr_array(cArgv, C.size_t(len(args)))
	for i, a := range args {
		C.gc_set_cstr_array(cArgv, C.size_t(i), C.CString(a))
	}

	cEnvp := C.gc_alloc_cstr_array(C.size_t(len(env) + 1))
	if cEnvp == nil {
		return 0, syscall.ENOMEM
	}
	defer C.gc_free_cstr_array(cEnvp, C.size_t(len(env)))
	for i, e := range env {
		C.gc_set_cstr_array(cEnvp, C.size_t(i), C.CString(e))
	}

	var setpgid C.int
	var pgid C.pid_t
	if sys := cmd.SysProcAttr; sys != nil && sys.Setpgid {
		setpgid = 1
		pgid = C.pid_t(sys.Pgid)
	}

	var pid C.pid_t
	var actionsPtr *C.gc_fd_action
	if len(actions) > 0 {
		actionsPtr = &actions[0]
	}

	rc := C.gc_posix_spawn(
		&pid,
		cPath,
		cArgv,
		cEnvp,
		cDir,
		setpgid,
		pgid,
		actionsPtr,
		C.int(len(actions)),
	)
	if rc != 0 {
		// os.StartProcess checks Dir separately only without SysProcAttr.
		if cmd.Dir != "" && cmd.SysProcAttr == nil {
			if _, err := os.Stat(cmd.Dir); err != nil {
				var pe *os.PathError
				if errors.As(err, &pe) {
					return 0, &os.PathError{Op: "chdir", Path: cmd.Dir, Err: pe.Err}
				}
			}
		}
		return 0, &os.PathError{Op: "fork/exec", Path: cmd.Path, Err: syscall.Errno(rc)}
	}
	return int(pid), nil
}

// prefixSuffixSaver keeps the first N and last N bytes written, matching
// os/exec's stderr capture for Output().
type prefixSuffixSaver struct {
	N         int
	prefix    []byte
	suffix    []byte
	suffixOff int
	skipped   int64
}

func (w *prefixSuffixSaver) Write(p []byte) (int, error) {
	origLen := len(p)
	p = w.fill(&w.prefix, p)
	if overage := len(p) - w.N; overage > 0 {
		p = p[overage:]
		w.skipped += int64(overage)
	}
	p = w.fill(&w.suffix, p)
	for len(p) > 0 {
		n := copy(w.suffix[w.suffixOff:], p)
		p = p[n:]
		w.skipped += int64(n)
		w.suffixOff += n
		if w.suffixOff == w.N {
			w.suffixOff = 0
		}
	}
	return origLen, nil
}

func (w *prefixSuffixSaver) fill(dst *[]byte, p []byte) []byte {
	remain := w.N - len(*dst)
	if remain <= 0 {
		return p
	}
	add := min(len(p), remain)
	*dst = append(*dst, p[:add]...)
	return p[add:]
}

func (w *prefixSuffixSaver) Bytes() []byte {
	if w.suffix == nil {
		return w.prefix
	}
	if w.skipped == 0 {
		return append(w.prefix, w.suffix...)
	}
	var buf bytes.Buffer
	buf.Grow(len(w.prefix) + len(w.suffix) + 50)
	buf.Write(w.prefix)
	fmt.Fprintf(&buf, "\n... omitting %d bytes ...\n", w.skipped)
	buf.Write(w.suffix[w.suffixOff:])
	buf.Write(w.suffix[:w.suffixOff])
	return buf.Bytes()
}
