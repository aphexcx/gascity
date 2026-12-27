package tmux

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// nudgeLockPoll is how often a waiting delivery tries the shared nudge lock
// again.
const nudgeLockPoll = 50 * time.Millisecond

// errNudgeLockHeld says that another process holds the shared nudge lock.
var errNudgeLockHeld = errors.New("another process holds the nudge lock")

// lockNudges takes the nudge lock of session: the lock in this process's
// memory, then one the kernel holds for every gc process on the machine. Each
// `gc mail send --notify`, nudge poller and supervisor types from a process of
// its own, and two deliveries in one input line leave both texts there, with
// neither process able to tell the line for its own.
//
// ok is false when the two locks were not free within wait. A shared lock that
// cannot be made (a full disk, no rights, no flock on this platform) is logged
// and does not stop the delivery: the session would hear nothing at all.
func (t *Tmux) lockNudges(session string, wait time.Duration) (unlock func(), ok bool) {
	deadline := time.Now().Add(wait)
	key := session
	if t.cfg.SocketName != "" {
		// One process can serve several tmux servers with equal session names.
		key = t.cfg.SocketName + ":" + session
	}
	if !acquireNudgeLock(key, wait) {
		return nil, false
	}
	path := t.nudgeLockPath(session)
	file, err := lockNudgeFile(path, deadline)
	if errors.Is(err, errNudgeLockHeld) {
		releaseNudgeLock(key)
		return nil, false
	}
	if err != nil {
		log.Printf("tmux nudge: target=%q is typed into without the lock shared with other gc processes: %v", session, err)
	}
	return func() {
		if file != nil {
			unlockNudgeFile(file, path)
		}
		releaseNudgeLock(key)
	}, true
}

// lockNudgeFile tries the lock at path until it has it or deadline has passed.
// It polls: a blocking flock knows no time limit.
func lockNudgeFile(path string, deadline time.Time) (*os.File, error) {
	for {
		file, err := tryLockNudgeFile(path)
		remaining := time.Until(deadline)
		if !errors.Is(err, errNudgeLockHeld) || remaining <= 0 {
			return file, err
		}
		time.Sleep(min(nudgeLockPoll, remaining))
	}
}

// nudgeLockPath names the shared lock of session on this tmux server. It lies
// in the directory of the server's socket: every process that reaches the
// server finds that directory, whatever its TMPDIR or city, and tmux keeps it
// private to the user.
func (t *Tmux) nudgeLockPath(session string) string {
	socket := t.serverSocketPath()
	name := sha256.Sum256([]byte(filepath.Base(socket) + ":" + session))
	return filepath.Join(filepath.Dir(socket), fmt.Sprintf("gc-nudge-%x.lock", name[:16]))
}

// serverSocketPath is the socket tmux itself picks for this wrapper's
// commands: the named one, else the server of the surrounding pane, else the
// default.
func (t *Tmux) serverSocketPath() string {
	if t.cfg.SocketName != "" {
		return namedSocketPath(t.cfg.SocketName)
	}
	if socket, _, _ := strings.Cut(os.Getenv("TMUX"), ","); socket != "" {
		return socket
	}
	return namedSocketPath("default")
}

// paneSession names the session pane belongs to, so that a delivery to a pane
// and one to its session take the same lock. A pane tmux cannot place is its
// own name.
func (t *Tmux) paneSession(pane string) string {
	session, err := t.run("display-message", "-t", exactPaneTarget(pane), "-p", "#{session_name}")
	if err != nil || session == "" {
		return pane
	}
	return session
}
