//go:build (linux && !android) || (darwin && !ios)

package apisocket

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// peerUIDOf reads the account of the process on the other end of conn; tests
// replace it.
var peerUIDOf = peerUID

// Listen serves on the API socket for folder and returns the listener and the
// socket's path. It creates the socket's folder 0700 when missing, refuses a
// folder or parent another account could open or replace (ErrUnsafeFolder),
// removes a stale socket left by a crash but nothing else, listens, and sets
// the socket 0600 before returning, so before the first accept. The returned
// listener closes every connection from another account; onRefused, when not
// nil, is told about each one.
func Listen(folder string, onRefused func(error)) (net.Listener, string, error) {
	path := Path(folder)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", fmt.Errorf("creating gc API socket folder %s: %w", dir, err)
	}
	if err := checkFolder(dir, true); err != nil {
		return nil, "", err
	}
	if err := removeStaleSocket(path); err != nil {
		return nil, "", err
	}
	lis, err := net.Listen("unix", path)
	if err != nil {
		return nil, "", fmt.Errorf("listening on gc API socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = lis.Close()
		return nil, "", fmt.Errorf("restricting gc API socket %s to its owner: %w", path, err)
	}
	return &peerCheckedListener{Listener: lis, uid: effectiveUID(), onRefused: onRefused}, path, nil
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
		return fmt.Errorf("%w: %s is owned by uid %d, not by this account (uid %d); remove it so gc can make its own", ErrUnsafeFolder, dir, owner, uid)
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
// crashed. The caller holds the supervisor or controller lock, so no live
// server owns it. Anything at path that is not a socket is left alone and
// refused.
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
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("removing stale gc API socket %s: %w", path, err)
	}
	return nil
}

// peerCheckedListener closes every accepted connection whose caller is not
// the account that owns the listener, root included.
type peerCheckedListener struct {
	net.Listener
	uid       int
	onRefused func(error)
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
