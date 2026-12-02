//go:build (linux && !android) || (darwin && !ios)

package apisocket

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// peerUIDOf reads the account of the process on the other end of conn; tests
// replace it.
var peerUIDOf = peerUID

// Listen serves on the API socket for folder and returns the listener and the
// socket's path. It creates the socket's folder 0700 when missing, refuses a
// folder or parent another account could open or replace (ErrUnsafeFolder),
// takes the socket's lock (a file beside it) for the listener's life, removes
// a stale socket left by a crash but nothing else, listens, and sets the
// socket 0600 before returning, so before the first accept. A lock held
// elsewhere, or a socket that answers, means another gc serves the API there:
// a refusal that leaves that socket alone. The returned listener closes every
// connection from another account; onRefused, when not nil, is told about
// each one. Closing it removes the socket, then releases the lock.
func Listen(folder string, onRefused func(error)) (net.Listener, string, error) {
	path := Path(folder)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", fmt.Errorf("creating gc API socket folder %s: %w", dir, err)
	}
	if err := checkFolder(dir, true); err != nil {
		return nil, "", err
	}
	lock, err := lockSocket(path)
	if err != nil {
		return nil, "", err
	}
	lis, err := listenLocked(path)
	if err != nil {
		_ = lock.Close()
		return nil, "", err
	}
	return &peerCheckedListener{Listener: lis, uid: effectiveUID(), onRefused: onRefused, lock: lock}, path, nil
}

// listenLocked listens on path, which the caller's lock guards, and restricts
// the socket to its owner.
func listenLocked(path string) (net.Listener, error) {
	if err := removeStaleSocket(path); err != nil {
		return nil, err
	}
	lis, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listening on gc API socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = lis.Close()
		return nil, fmt.Errorf("restricting gc API socket %s to its owner: %w", path, err)
	}
	return lis, nil
}

// socketInUse is the refusal when another gc serves the API socket at path.
func socketInUse(path string) error {
	return fmt.Errorf("another gc is serving the API socket at %s; stop it first", path)
}

// lockSocket takes an exclusive lock on path's lock file (path + ".lock",
// 0600, beside the socket) and returns the open file that holds it.
func lockSocket(path string) (*os.File, error) {
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening gc API socket lock %s.lock: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, socketInUse(path)
		}
		return nil, fmt.Errorf("locking gc API socket %s: %w", path, err)
	}
	return f, nil
}

// checkFolder refuses a socket folder that is a symlink, is not a folder,
// belongs to another account, or has any group or other permission bit. With
// parent set it also refuses a parent folder that belongs to an account other
// than this one or root, or that another account can write without the sticky
// bit (which would let it rename the socket folder away and put its own in
// place).
func checkFolder(dir string, parent bool) error {
	uid := effectiveUID()
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrUnsafeFolder, dir, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s is a symlink; the socket folder must be a real folder", ErrUnsafeFolder, dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a folder", ErrUnsafeFolder, dir)
	}
	owner, err := ownerOf(info)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrUnsafeFolder, dir, err)
	}
	if owner != uid {
		return fmt.Errorf("%w: %s is owned by uid %d, not by this account (uid %d); that account or an administrator must remove it before gc can serve its API there", ErrUnsafeFolder, dir, owner, uid)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%w: %s has mode %04o, which lets other accounts in; run: chmod 700 %s", ErrUnsafeFolder, dir, perm, dir)
	}
	if !parent {
		return nil
	}
	up := filepath.Dir(dir)
	pinfo, err := os.Stat(up)
	if err != nil {
		return fmt.Errorf("%w: parent %s: %w", ErrUnsafeFolder, up, err)
	}
	powner, err := ownerOf(pinfo)
	if err != nil {
		return fmt.Errorf("%w: parent %s: %w", ErrUnsafeFolder, up, err)
	}
	if powner != uid && powner != 0 {
		return fmt.Errorf("%w: parent %s is owned by uid %d, not by this account (uid %d) or root", ErrUnsafeFolder, up, powner, uid)
	}
	if pinfo.Mode().Perm()&0o022 != 0 && pinfo.Mode()&fs.ModeSticky == 0 {
		return fmt.Errorf("%w: parent %s has mode %04o, which lets other accounts replace %s; run: chmod go-w %s", ErrUnsafeFolder, up, pinfo.Mode().Perm(), filepath.Base(dir), up)
	}
	return nil
}

func ownerOf(info fs.FileInfo) (int, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("the file system reports no owner")
	}
	return int(stat.Uid), nil
}

// removeStaleSocket removes a socket file left at path by a process that
// crashed: one whose dial is refused. A socket that answers is another gc's
// (one that predates the lock), and anything at path that is not a socket is
// left alone; both are refused.
func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspecting gc API socket path %s: %w", path, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s exists and is not a socket (mode %s); move it away so gc can serve its API there", path, info.Mode())
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	switch {
	case err == nil:
		_ = conn.Close()
		return socketInUse(path)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case !errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("checking whether gc API socket %s is served: %w", path, err)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("removing stale gc API socket %s: %w", path, err)
	}
	return nil
}

// peerCheckedListener closes every accepted connection whose caller is not
// the account that owns the listener, root included. It holds the socket's
// lock until Close.
type peerCheckedListener struct {
	net.Listener
	uid       int
	onRefused func(error)
	lock      *os.File
	release   sync.Once
}

// Close stops listening, which removes the socket, then releases its lock.
func (l *peerCheckedListener) Close() error {
	err := l.Listener.Close()
	l.release.Do(func() { _ = l.lock.Close() })
	return err
}

// Accept returns the next connection from this account, closing and reporting
// any connection from another account or of unknown origin.
func (l *peerCheckedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if refusal := l.check(conn); refusal != nil {
			_ = conn.Close()
			if l.onRefused != nil {
				l.onRefused(refusal)
			}
			continue
		}
		return conn, nil
	}
}

func (l *peerCheckedListener) check(conn net.Conn) error {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("gc API socket: refused a %T connection", conn)
	}
	uid, err := peerUIDOf(uc)
	if err != nil {
		return fmt.Errorf("gc API socket: refused a caller whose account could not be read: %w", err)
	}
	if uid != l.uid {
		return fmt.Errorf("gc API socket: refused a caller of uid %d; only uid %d may use it", uid, l.uid)
	}
	return nil
}
