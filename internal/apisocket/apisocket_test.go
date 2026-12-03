//go:build (linux && !android) || (darwin && !ios)

package apisocket

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/testutil"
)

// useFallbackRoot points the long-path fallback at a private test folder so a
// test never touches the host's /tmp/gascity-api-<uid>.
func useFallbackRoot(t *testing.T) string {
	t.Helper()
	root := testutil.ShortTempDir(t, "gfapi-fb-")
	old := fallbackRoot
	fallbackRoot = root
	t.Cleanup(func() { fallbackRoot = old })
	return root
}

func listenOrFatal(t *testing.T, folder string) (net.Listener, string) {
	t.Helper()
	lis, path, err := Listen(folder, nil)
	if err != nil {
		t.Fatalf("Listen(%q): %v", folder, err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	return lis, path
}

func serveOK(t *testing.T, lis net.Listener) {
	t.Helper()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "host=%s path=%s", r.Host, r.URL.Path) //nolint:errcheck
	}), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(lis) //nolint:errcheck
	t.Cleanup(func() { _ = srv.Close() })
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat(%q): %v", path, err)
	}
	return info.Mode()
}

func TestPathKeepsAShortPathInsideTheFolder(t *testing.T) {
	folder := "/home/city/.gc/api"
	if got, want := Path(folder), "/home/city/.gc/api/api.sock"; got != want {
		t.Fatalf("Path(%q) = %q, want %q", folder, got, want)
	}
}

func TestPathMovesALongPathToAPerAccountTempFolder(t *testing.T) {
	folder := "/" + strings.Repeat("deep/", 30) + "api"
	got := Path(folder)
	if len(got) > PathLimit {
		t.Fatalf("Path(long) = %q (%d bytes), want at most %d", got, len(got), PathLimit)
	}
	wantDir := filepath.Join(fallbackRoot, fmt.Sprintf("gascity-api-%d", os.Geteuid()))
	if filepath.Dir(got) != wantDir {
		t.Fatalf("Path(long) = %q, want it inside %q", got, wantDir)
	}
	if again := Path(folder); again != got {
		t.Fatalf("Path(long) is not stable: %q then %q", got, again)
	}
	if other := Path(folder + "2"); other == got {
		t.Fatalf("two long folders share the socket path %q", got)
	}
}

func TestListenMakesAnOwnerOnlyFolderAndSocket(t *testing.T) {
	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api")
	lis, path := listenOrFatal(t, folder)
	serveOK(t, lis)

	if path != filepath.Join(folder, SocketName) {
		t.Fatalf("socket path = %q, want %q", path, filepath.Join(folder, SocketName))
	}
	if got := mode(t, folder).Perm(); got != 0o700 {
		t.Fatalf("folder mode = %o, want 700", got)
	}
	m := mode(t, path)
	if m&os.ModeSocket == 0 {
		t.Fatalf("%q mode = %s, want a socket", path, m)
	}
	if got := m.Perm(); got != 0o600 {
		t.Fatalf("socket mode = %o, want 600", got)
	}
}

func TestListenRefusesAFolderOtherAccountsCanOpen(t *testing.T) {
	for _, perm := range []os.FileMode{0o750, 0o705, 0o755, 0o770} {
		t.Run(fmt.Sprintf("%o", perm), func(t *testing.T) {
			folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api")
			if err := os.Mkdir(folder, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(folder, perm); err != nil {
				t.Fatal(err)
			}
			lis, _, err := Listen(folder, nil)
			if err == nil {
				_ = lis.Close()
				t.Fatalf("Listen on a %o folder succeeded, want a refusal", perm)
			}
			if !errors.Is(err, ErrUnsafeFolder) {
				t.Fatalf("error = %v, want ErrUnsafeFolder", err)
			}
			if !strings.Contains(err.Error(), folder) || !strings.Contains(err.Error(), "chmod 700") {
				t.Fatalf("error %q should name the folder and the fix", err)
			}
			if _, statErr := os.Lstat(filepath.Join(folder, SocketName)); !os.IsNotExist(statErr) {
				t.Fatalf("a refused start left a socket file behind (lstat err %v)", statErr)
			}
			if got := mode(t, folder).Perm(); got != perm {
				t.Fatalf("a refused start changed the folder mode to %o, want it left at %o", got, perm)
			}
		})
	}
}

func TestListenRefusesAFolderOwnedByAnotherAccount(t *testing.T) {
	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	old := effectiveUID
	effectiveUID = func() int { return os.Geteuid() + 1 }
	t.Cleanup(func() { effectiveUID = old })

	lis, _, err := Listen(folder, nil)
	if err == nil {
		_ = lis.Close()
		t.Fatal("Listen on a folder owned by another account succeeded, want a refusal")
	}
	if !errors.Is(err, ErrUnsafeFolder) || !strings.Contains(err.Error(), folder+" is owned by uid") {
		t.Fatalf("error = %v, want ErrUnsafeFolder naming the folder's owner", err)
	}
}

func TestListenRefusesASymlinkedFolder(t *testing.T) {
	base := testutil.ShortTempDir(t, "gfapi-")
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(base, "api")
	if err := os.Symlink(target, folder); err != nil {
		t.Fatal(err)
	}
	lis, _, err := Listen(folder, nil)
	if err == nil {
		_ = lis.Close()
		t.Fatal("Listen on a symlinked folder succeeded, want a refusal")
	}
	if !errors.Is(err, ErrUnsafeFolder) || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("error = %v, want ErrUnsafeFolder naming the symlink", err)
	}
}

func TestListenRefusesAParentOtherAccountsCanWrite(t *testing.T) {
	parent := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "home")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o777); err != nil {
		t.Fatal(err)
	}
	lis, _, err := Listen(filepath.Join(parent, "api"), nil)
	if err == nil {
		_ = lis.Close()
		t.Fatal("Listen under a parent any account can write succeeded, want a refusal")
	}
	if !errors.Is(err, ErrUnsafeFolder) || !strings.Contains(err.Error(), parent) {
		t.Fatalf("error = %v, want ErrUnsafeFolder naming the parent", err)
	}
}

func TestListenAcceptsAStickyParent(t *testing.T) {
	parent := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "shared")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	listenOrFatal(t, filepath.Join(parent, "api"))
}

func TestListenReplacesAStaleSocket(t *testing.T) {
	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api")
	first, path := listenOrFatal(t, folder)
	// A crash leaves the socket file behind: close without unlinking.
	first.(*peerCheckedListener).Listener.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("stale socket not left behind: %v", err)
	}
	second, again := listenOrFatal(t, folder)
	if again != path {
		t.Fatalf("second Listen path = %q, want %q", again, path)
	}
	serveOK(t, second)
	if body := getOverSocket(t, path, "/health"); !strings.Contains(body, "path=/health") {
		t.Fatalf("body = %q, want the served path", body)
	}
}

func TestListenRefusesToReplaceSomethingThatIsNotASocket(t *testing.T) {
	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, SocketName)
	if err := os.WriteFile(path, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	lis, _, err := Listen(folder, nil)
	if err == nil {
		_ = lis.Close()
		t.Fatal("Listen over a regular file succeeded, want a refusal")
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil || string(data) != "not a socket" {
		t.Fatalf("the regular file was changed or removed (data %q, err %v)", data, readErr)
	}
}

func TestListenUsesThePerAccountTempFolderForALongPath(t *testing.T) {
	useFallbackRoot(t)
	base := testutil.ShortTempDir(t, "gfapi-")
	folder := filepath.Join(base, strings.Repeat("x", 60), strings.Repeat("y", 60), "api")
	lis, path := listenOrFatal(t, folder)
	serveOK(t, lis)

	if path != Path(folder) {
		t.Fatalf("socket path = %q, want Path(folder) %q", path, Path(folder))
	}
	if len(path) > PathLimit {
		t.Fatalf("socket path %q is %d bytes, want at most %d", path, len(path), PathLimit)
	}
	if got := mode(t, filepath.Dir(path)).Perm(); got != 0o700 {
		t.Fatalf("temp folder mode = %o, want 700", got)
	}
	if body := getOverSocket(t, path, "/v0/cities"); !strings.Contains(body, "path=/v0/cities") {
		t.Fatalf("body = %q, want the served path", body)
	}
}

func TestListenRefusesAPerAccountTempFolderOthersCanOpen(t *testing.T) {
	root := useFallbackRoot(t)
	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), strings.Repeat("z", 120), "api")
	tempFolder := filepath.Join(root, fmt.Sprintf("gascity-api-%d", os.Geteuid()))
	if err := os.Mkdir(tempFolder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tempFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	lis, _, err := Listen(folder, nil)
	if err == nil {
		_ = lis.Close()
		t.Fatal("Listen into a 755 temp folder succeeded, want a refusal")
	}
	if !errors.Is(err, ErrUnsafeFolder) || !strings.Contains(err.Error(), tempFolder) {
		t.Fatalf("error = %v, want ErrUnsafeFolder naming %q", err, tempFolder)
	}
}

func TestAcceptServesAPeerOfThisAccount(t *testing.T) {
	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api")
	lis, path := listenOrFatal(t, folder)
	serveOK(t, lis)
	if body := getOverSocket(t, path, "/v0/cities"); !strings.Contains(body, "host=localhost") {
		t.Fatalf("body = %q, want a loopback Host", body)
	}
}

func TestAcceptRefusesAPeerOfAnotherAccount(t *testing.T) {
	old := peerUIDOf
	peerUIDOf = func(*net.UnixConn) (int, error) { return os.Geteuid() + 1, nil }
	t.Cleanup(func() { peerUIDOf = old })

	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api")
	refusals := make(chan error, 8)
	lis, path, err := Listen(folder, func(err error) { refusals <- err })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	serveOK(t, lis)

	client := &http.Client{Transport: Transport(path), Timeout: 5 * time.Second}
	resp, err := client.Get(BaseURL + "/v0/cities")
	if err == nil {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("request from another account was served: %d %q", resp.StatusCode, body)
	}
	select {
	case refusal := <-refusals:
		if !strings.Contains(refusal.Error(), fmt.Sprint(os.Geteuid()+1)) {
			t.Fatalf("refusal %q should name the caller's account", refusal)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refused connection was not reported")
	}
}

func TestTransportRefusesAFolderOwnedByAnotherAccount(t *testing.T) {
	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api")
	lis, path := listenOrFatal(t, folder)
	serveOK(t, lis)

	old := effectiveUID
	effectiveUID = func() int { return os.Geteuid() + 1 }
	t.Cleanup(func() { effectiveUID = old })

	client := &http.Client{Transport: Transport(path), Timeout: 5 * time.Second}
	_, err := client.Get(BaseURL + "/v0/cities")
	if err == nil || !errors.Is(err, ErrUnsafeFolder) {
		t.Fatalf("GET through a folder of another account: err = %v, want ErrUnsafeFolder", err)
	}
}

func TestPresentReportsOnlyASocket(t *testing.T) {
	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api")
	if Present(Path(folder)) {
		t.Fatal("Present before Listen = true, want false")
	}
	_, path := listenOrFatal(t, folder)
	if !Present(path) {
		t.Fatal("Present after Listen = false, want true")
	}
	plain := filepath.Join(folder, "plain")
	if err := os.WriteFile(plain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if Present(plain) {
		t.Fatal("Present on a regular file = true, want false")
	}
}

func getOverSocket(t *testing.T, path, urlPath string) string {
	t.Helper()
	client := &http.Client{Transport: Transport(path), Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, BaseURL+urlPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s over %s: %v", urlPath, path, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestListenLeavesALiveSocketToItsServer(t *testing.T) {
	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api")
	first, path := listenOrFatal(t, folder)
	serveOK(t, first)

	lis, _, err := Listen(folder, nil)
	if err == nil {
		_ = lis.Close()
		t.Fatal("a second Listen on a folder whose socket is served succeeded, want a refusal")
	}
	if want := "another gc is serving the API socket at " + path; !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if body := getOverSocket(t, path, "/health"); !strings.Contains(body, "path=/health") {
		t.Fatalf("the live socket stopped answering: body = %q", body)
	}
}

func TestListenLeavesASocketThatAnswersWithoutItsLock(t *testing.T) {
	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	path := Path(folder)
	raw, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	serveOK(t, raw)

	lis, _, err := Listen(folder, nil)
	if err == nil {
		_ = lis.Close()
		t.Fatal("Listen over a socket that answers succeeded, want a refusal")
	}
	if want := "another gc is serving the API socket at " + path; !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if body := getOverSocket(t, path, "/health"); !strings.Contains(body, "path=/health") {
		t.Fatalf("the answering socket stopped answering: body = %q", body)
	}
}

func TestListenRefusingAnotherAccountsTempFolderNamesItsOwner(t *testing.T) {
	root := useFallbackRoot(t)
	owner := os.Geteuid()
	old := effectiveUID
	effectiveUID = func() int { return owner + 1 }
	t.Cleanup(func() { effectiveUID = old })
	folder := filepath.Join(testutil.ShortTempDir(t, "gfapi-"), strings.Repeat("w", 120), "api")
	tempFolder := filepath.Join(root, fmt.Sprintf("gascity-api-%d", owner+1))
	if err := os.Mkdir(tempFolder, 0o700); err != nil {
		t.Fatal(err)
	}

	lis, _, err := Listen(folder, nil)
	if err == nil {
		_ = lis.Close()
		t.Fatal("Listen into a temp folder another account owns succeeded, want a refusal")
	}
	msg := err.Error()
	if !strings.Contains(msg, fmt.Sprintf("owned by uid %d", owner)) || !strings.Contains(msg, "administrator") {
		t.Fatalf("error = %v, want the owning uid named and that account or an administrator asked to remove it", err)
	}
	if strings.Contains(msg, "remove it so gc can make its own") {
		t.Fatalf("error = %v, want no advice this account cannot follow", err)
	}
}
