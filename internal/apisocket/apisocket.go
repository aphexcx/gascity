// Package apisocket serves and dials gc's own HTTP API over a Unix socket that
// lives in a folder only the owning account can open.
//
// The folder is the fence: it is created 0700, and a start refuses a folder
// that is a symlink, belongs to another account, or lets any other account in,
// and a parent folder another account could write unless that parent is sticky.
// The socket file is set 0600 before the first accept. As a second fence, each
// accepted connection is checked for the caller's account and closed unless it
// is the server's own. Clients check the folder's owner before every dial.
package apisocket

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	// FolderName is the folder, inside the gc home or a city's .gc folder,
	// that holds the socket.
	FolderName = "api"
	// SocketName is the socket's file name inside its folder.
	SocketName = "api.sock"
	// PathLimit caps a socket path below the platform's sockaddr_un limit
	// (104 bytes on macOS, 108 on Linux), the same limit the supervisor and
	// controller control sockets use. A longer path moves to a per-account
	// temp folder instead of being truncated.
	PathLimit = 100
	// BaseURL is the base URL for requests carried over the socket. The host
	// is a loopback name, so the API's Host check accepts it unchanged.
	BaseURL = "http://localhost"
	// EnvVar names the environment variable through which gc hands the
	// socket's path to the scripts, services and sessions it starts.
	EnvVar = "GC_API_SOCKET"
)

// ErrUnsafeFolder reports a socket folder, or its parent, that another
// account could open or replace.
var ErrUnsafeFolder = errors.New("gc API socket folder is not private to this account")

// fallbackRoot is where a too-long socket path moves; tests point it at a
// private folder.
var fallbackRoot = "/tmp"

// effectiveUID returns the account the folder must belong to; tests replace it.
var effectiveUID = os.Geteuid

// SupervisorFolder returns the folder for the supervisor's API socket.
func SupervisorFolder(gcHome string) string {
	return filepath.Join(gcHome, FolderName)
}

// CityFolder returns the folder for a standalone controller's API socket.
func CityFolder(cityPath string) string {
	return filepath.Join(cityPath, ".gc", FolderName)
}

// Path returns the socket path for folder: folder/api.sock when that fits
// within PathLimit, otherwise a stable per-folder name inside a per-account
// temp folder (fallbackRoot/gascity-api-<uid>), which Listen checks like any
// other socket folder.
func Path(folder string) string {
	canonical := filepath.Join(folder, SocketName)
	if len(canonical) <= PathLimit {
		return canonical
	}
	sum := sha256.Sum256([]byte(filepath.Clean(folder)))
	return filepath.Join(fallbackRoot, fmt.Sprintf("gascity-api-%d", effectiveUID()), fmt.Sprintf("%x.sock", sum[:16]))
}

// Present reports whether a socket file exists at path. It does not dial.
func Present(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

// Transport returns an HTTP transport that carries every request over the
// socket at path, whatever the request URL's host. Before each dial it checks
// that the socket's folder belongs to this account and admits no other, so a
// client never talks to a socket another account put in its place.
func Transport(path string) *http.Transport {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if err := checkFolder(filepath.Dir(path), false); err != nil {
				return nil, err
			}
			return dialer.DialContext(ctx, "unix", path)
		},
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 0,
	}
}
