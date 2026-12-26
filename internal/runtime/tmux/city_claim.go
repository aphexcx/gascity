package tmux

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// A city claims its tmux socket with a kernel lock on a file beside the
// socket, held for as long as a supervisor serves the city. The lock is the
// whole claim: it ends with the process, however the process ends, so there is
// nothing to go stale. The file's text only names the holder for the refusal.

const (
	serverClaimWait = time.Second
	serverClaimPoll = 25 * time.Millisecond
	// claimHolderReads bounds the re-reads of a held lock without a name.
	claimHolderReads = 8
)

// heldServerClaim is a claim this process holds. The same city can take it
// again (a provider swap on one socket); another city cannot.
type heldServerClaim struct {
	file *os.File
	city string
	refs int
}

var (
	serverClaimsMu sync.Mutex
	serverClaims   = make(map[string]*heldServerClaim)
)

// serverClaim is one release of a held claim.
type serverClaim struct {
	path string
	once sync.Once
}

// Close releases the claim. The file stays: removing it would let a second
// claimant lock a new file while a third still waits on the old one.
func (c *serverClaim) Close() error {
	var err error
	c.once.Do(func() {
		serverClaimsMu.Lock()
		defer serverClaimsMu.Unlock()
		held := serverClaims[c.path]
		if held == nil {
			return
		}
		if held.refs--; held.refs == 0 {
			delete(serverClaims, c.path)
			// No later holder is mistaken for this city while it writes its own.
			err = errors.Join(held.file.Truncate(0), held.file.Close())
		}
	})
	return err
}

func (o *cityOwner) claimPath() string {
	socket := namedSocketPath(o.socket())
	return filepath.Join(filepath.Dir(socket), ".gc-city-"+url.PathEscape(o.socket())+".lock")
}

// ClaimCityServer implements [runtime.CityServerProvider].
func (p *Provider) ClaimCityServer() (io.Closer, error) {
	o := p.tm.owner
	if o == nil {
		return io.NopCloser(nil), nil
	}
	claim, err := o.takeServerClaim()
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if err := o.checkServer(ctx); err != nil {
		return nil, errors.Join(err, claim.Close())
	}
	if err := o.markServer(ctx, true); err == nil {
		err = o.dropInheritedCity(ctx)
		if err != nil && !noServer(err) {
			log.Printf("tmux socket %q: clearing the city the server inherited: %v", o.socket(), err)
		}
	} else if !noServer(err) {
		log.Printf("tmux socket %q: marking the server as this city's: %v", o.socket(), err)
	}
	return claim, nil
}

func (o *cityOwner) takeServerClaim() (*serverClaim, error) {
	path := o.claimPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("claiming tmux socket %q: %w", o.socket(), err)
	}
	// A check holds the lock for an instant, and a supervisor being replaced
	// may still be on its way out, so a held lock is waited on briefly.
	deadline := time.Now().Add(serverClaimWait)
	for {
		claim, err := o.tryServerClaim(path)
		if err == nil || !errors.Is(err, syscall.EWOULDBLOCK) {
			return claim, err
		}
		if !time.Now().Before(deadline) {
			holder, held, probeErr := serverClaimHolder(path)
			switch {
			case probeErr != nil:
				return nil, fmt.Errorf("claiming tmux socket %q: %w", o.socket(), probeErr)
			case !held && time.Since(deadline) < serverClaimWait:
				// Only another check was in the way.
				time.Sleep(serverClaimPoll)
				continue
			case !held:
				return nil, err
			case o.isOwn(holder):
				return nil, fmt.Errorf("tmux socket %q: %w (%s)", o.socket(), runtime.ErrCityServedElsewhere, o.city)
			}
			return nil, o.inUse(holder)
		}
		time.Sleep(serverClaimPoll)
	}
}

// tryServerClaim takes the claim at path without waiting. A lock another
// process holds is syscall.EWOULDBLOCK.
func (o *cityOwner) tryServerClaim(path string) (*serverClaim, error) {
	serverClaimsMu.Lock()
	defer serverClaimsMu.Unlock()
	if held := serverClaims[path]; held != nil {
		if !o.isOwn(held.city) {
			return nil, o.inUse(held.city)
		}
		held.refs++
		return &serverClaim{path: path}, nil
	}
	file, err := lockServerClaim(path, syscall.LOCK_EX, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, fmt.Errorf("claiming tmux socket %q: %w", o.socket(), err)
	}
	if err := errors.Join(file.Truncate(0), writeClaimHolder(file, o.city)); err != nil {
		return nil, errors.Join(fmt.Errorf("claiming tmux socket %q: %w", o.socket(), err), file.Close())
	}
	serverClaims[path] = &heldServerClaim{file: file, city: o.city, refs: 1}
	return &serverClaim{path: path}, nil
}

// serverClaimHolder reports whether a live process holds the claim at path and
// for which city. It creates nothing. A holder writes its name just after it
// takes the lock and clears it just before it lets go, so a held lock without
// a name is asked again.
func serverClaimHolder(path string) (city string, held bool, err error) {
	for try := 0; ; try++ {
		city, held, err = askServerClaim(path)
		if !held || city != "" || err != nil || try == claimHolderReads {
			return city, held, err
		}
		time.Sleep(serverClaimPoll)
	}
}

func askServerClaim(path string) (city string, held bool, err error) {
	serverClaimsMu.Lock()
	defer serverClaimsMu.Unlock()
	if held := serverClaims[path]; held != nil {
		return held.city, true, nil
	}
	file, err := lockServerClaim(path, syscall.LOCK_SH, os.O_RDONLY)
	switch {
	case err == nil:
		return "", false, file.Close()
	case errors.Is(err, os.ErrNotExist):
		return "", false, nil
	case errors.Is(err, syscall.EWOULDBLOCK):
		city, err := readClaimHolder(path)
		return city, true, err
	}
	return "", false, err
}

// cityIsServed reports whether a controller serves the city now. Each gc, also
// one that knows no claim, holds the city's controller lock while it does.
func cityIsServed(city string) bool {
	file, err := lockServerClaim(filepath.Join(city, ".gc", "controller.lock"), syscall.LOCK_SH, os.O_RDONLY)
	if err == nil {
		_ = file.Close()
		return false
	}
	return errors.Is(err, syscall.EWOULDBLOCK)
}

// lockServerClaim opens path and locks it without waiting. A file replaced
// between the open and the lock (a temp-folder sweep) is opened again.
func lockServerClaim(path string, how, flags int) (*os.File, error) {
	for {
		file, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(file.Fd()), how|syscall.LOCK_NB); err != nil {
			return nil, errors.Join(err, file.Close())
		}
		opened, err := file.Stat()
		if err != nil {
			return nil, errors.Join(err, file.Close())
		}
		if current, err := os.Stat(path); err == nil && os.SameFile(opened, current) {
			return file, nil
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
	}
}

func writeClaimHolder(file *os.File, city string) error {
	_, err := file.WriteAt([]byte(city+"\n"), 0)
	return err
}

func readClaimHolder(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}
