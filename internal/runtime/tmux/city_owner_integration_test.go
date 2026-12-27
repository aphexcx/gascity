//go:build integration

package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/test/tmuxtest"
)

// scratchCityServer names one made-up tmux socket under the test binary's
// private TMUX_TMPDIR and refuses any other. The returned function binds a
// provider to a city on it.
func scratchCityServer(t *testing.T) (*Tmux, func(city string) *seamBackedProvider) {
	t.Helper()
	socket, root := tmuxtest.NewGuard(t).SocketName(), os.Getenv("TMUX_TMPDIR")
	if !strings.HasPrefix(socket, "gctest-") || root == "" || filepath.Clean(root) == "/tmp" {
		t.Fatalf("refusing to run on tmux socket %q under TMUX_TMPDIR %q: not a scratch socket", socket, root)
	}
	t.Logf("tmux socket used: %s", namedSocketPath(socket))
	cfg := DefaultConfig()
	cfg.SocketName = socket
	return NewTmuxWithConfig(cfg), func(city string) *seamBackedProvider {
		return NewSeamBackedWithConfigForCity(cfg, city).(*seamBackedProvider)
	}
}

func startScratchSession(t *testing.T, tm *Tmux, name string, env map[string]string) {
	t.Helper()
	if err := tm.NewSessionWithCommandAndEnv(name, t.TempDir(), "exec sleep 300", env); err != nil {
		t.Fatalf("starting %s: %v", name, err)
	}
}

func requireListed(t *testing.T, p runtime.Provider, want ...string) {
	t.Helper()
	got, err := p.ListRunning("")
	slices.Sort(got)
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("ListRunning = %v (error %v), want %v", got, err, want)
	}
}

// requireServerGone asks until the server's socket refuses: a client that
// connects while the server is exiting gets another error first.
func requireServerGone(t *testing.T, tm *Tmux) {
	t.Helper()
	var err error
	for range 50 {
		if _, err = tm.listSessionNames(); errors.Is(err, ErrNoServer) {
			return
		}
	}
	t.Errorf("the city's empty server survived its teardown: %v", err)
}

func requireRefusal(t *testing.T, err error, wants ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("start on a server another city uses was not refused")
	}
	if strings.Contains(err.Error(), "\n") {
		t.Errorf("refusal %q is more than one line", err)
	}
	for _, want := range append(wants, "[session] socket") {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %q", err, want)
		}
	}
}

// A tmux format falls through to the server's global environment, which holds
// whatever the server was started with. A session that carries no city itself
// must not pass for one of that city's.
func TestCityOwnerIgnoresTheServersInheritedCity(t *testing.T) {
	tm, provider := scratchCityServer(t)
	city := t.TempDir()
	t.Setenv(cityPathEnv, city)
	startScratchSession(t, tm, "unmarked", map[string]string{"GC_INSTANCE_TOKEN": "secret"})
	// A server this gc starts inherits no city; an older gc's did.
	if out, err := tm.run("show-environment", "-g"); err != nil || strings.Contains(out, cityPathEnv+"=") {
		t.Errorf("the server inherited its starter's city (error %v)", err)
	}
	if _, err := tm.run("set-environment", "-g", cityPathEnv, city); err != nil {
		t.Fatal(err)
	}
	startScratchSession(t, tm, "own", map[string]string{cityPathEnv: city})
	p := provider(city)

	requireListed(t, p, "own")
	if !p.IsRunning("own") || p.IsRunning("unmarked") {
		t.Errorf("IsRunning(own)=%v IsRunning(unmarked)=%v, want true and false", p.IsRunning("own"), p.IsRunning("unmarked"))
	}
	unowned, err := p.UnownedSessions()
	if err != nil || !slices.Equal(unowned, []runtime.UnownedSession{{Name: "unmarked"}}) {
		t.Errorf("UnownedSessions = %v (error %v), want the unmarked one without a city", unowned, err)
	}

	// Without a readable owner a stop is refused aloud, never reported done.
	if err := p.Stop("unmarked"); !errors.Is(err, runtime.ErrSessionNotOwned) || runtime.IsSessionNotFound(err) {
		t.Errorf("Stop(unmarked) = %v, want ErrSessionNotOwned", err)
	}
	// The city's claim takes the inherited value off the server for everyone.
	claim, err := p.ClaimCityServer()
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Close() //nolint:errcheck // releasing the claim cannot fail meaningfully
	if out, err := tm.run("show-environment", "-g"); err != nil || strings.Contains(out, cityPathEnv+"=") {
		t.Errorf("the server still lends its city to every session (error %v)", err)
	}
	requireListed(t, p, "own")
	// Only the token this city recorded makes the session its own again.
	if marked, err := p.ReclaimSession("unmarked", "wrong"); marked || err != nil {
		t.Errorf("ReclaimSession with a wrong token = %v, %v", marked, err)
	}
	if marked, err := p.ReclaimSession("unmarked", "secret"); !marked || err != nil {
		t.Errorf("ReclaimSession with its token = %v, %v", marked, err)
	}
	requireListed(t, p, "own", "unmarked")
	if !p.IsRunning("unmarked") {
		t.Error("a reclaimed session is not seen running")
	}
}

func TestCityOwnerKnowsACityByEitherSpelling(t *testing.T) {
	tm, provider := scratchCityServer(t)
	city := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(city, link); err != nil {
		t.Fatal(err)
	}
	startScratchSession(t, tm, "by-link", map[string]string{cityPathEnv: link, "GC_SESSION_ID": "gc-1"})
	p := provider(city)
	requireListed(t, p, "by-link")
	if owner, id, err := p.SessionOwnership("by-link"); owner != city || id != "gc-1" || err != nil {
		t.Errorf("SessionOwnership = %q, %q, %v, want the provider's own spelling", owner, id, err)
	}
	if err := p.Stop("by-link"); err != nil {
		t.Fatal(err)
	}
	if alive, err := tm.HasSession("by-link"); alive || err != nil {
		t.Errorf("own session survived Stop: alive=%v error=%v", alive, err)
	}
}

// A session whose environment must not name this city (it targets a remote one)
// still records its owner.
func TestCityOwnerMarksASessionThatTargetsARemoteCity(t *testing.T) {
	_, provider := scratchCityServer(t)
	p := provider(t.TempDir())
	env := map[string]string{cityPathEnv: "", "GC_CITY_URL": "https://city.example.invalid"}
	if err := p.Start(context.Background(), "remote", runtime.Config{WorkDir: t.TempDir(), Command: "sleep 300", Env: env}); err != nil {
		t.Fatal(err)
	}
	requireListed(t, p, "remote")
	requireListed(t, provider(t.TempDir()))
	if got, err := p.GetMeta("remote", ownerCityEnv); got != p.tm.owner.city || err != nil {
		t.Errorf("recorded owner = %q (error %v), want this city", got, err)
	}
	if got, err := p.GetMeta("remote", cityPathEnv); got != "" || err != nil {
		t.Errorf("GC_CITY_PATH = %q (error %v), want it withheld", got, err)
	}
}

// The claim: one city at a time on a socket, before any session exists, in
// this process and against another one.
func TestCityServerClaimIsExclusive(t *testing.T) {
	tm, provider := scratchCityServer(t)
	socket, alpha, beta := tm.cfg.SocketName, t.TempDir(), t.TempDir()
	first, second := provider(alpha), provider(beta)

	if err := second.CheckCityServer(); err != nil {
		t.Fatalf("a free socket is refused: %v", err)
	}
	claim, err := first.ClaimCityServer()
	if err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, second.CheckCityServer(), socket, alpha)
	_, err = second.ClaimCityServer()
	requireRefusal(t, err, socket, alpha)
	// Nor does a single session of the second city (gc session new) get on it.
	requireRefusal(t, second.Start(context.Background(), "stray", runtime.Config{WorkDir: beta, Command: "exec sleep 300"}), socket, alpha)
	if _, err := tm.listSessionNames(); !errors.Is(err, ErrNoServer) {
		t.Errorf("the refused session started a server: %v", err)
	}
	if err := first.CheckCityServer(); err != nil {
		t.Errorf("the holder is refused its own socket: %v", err)
	}
	again, err := first.ClaimCityServer()
	if err != nil {
		t.Fatalf("the holder cannot claim again: %v", err)
	}
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, second.CheckCityServer(), socket, alpha)
	if err := again.Close(); err != nil {
		t.Fatal(err)
	}

	// Another process holds the lock: flock conflicts between two open files
	// whoever opened them, so a second descriptor stands in for it.
	path := first.tm.owner.claimPath()
	other, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := other.WriteString(alpha); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, second.CheckCityServer(), socket, alpha)
	_, err = second.ClaimCityServer()
	requireRefusal(t, err, socket, alpha)
	// The process dies: the kernel drops the lock and nothing is left to clean.
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	last, err := second.ClaimCityServer()
	if err != nil {
		t.Fatalf("a dead holder still blocks the socket: %v", err)
	}
	if err := last.Close(); err != nil {
		t.Fatal(err)
	}
}

// After a crash the claim is gone but the server is not. The city that was on
// it comes back; a newcomer is refused, by the sessions and by the mark alone.
func TestCityServerAfterACrashBelongsToItsCity(t *testing.T) {
	tm, provider := scratchCityServer(t)
	alpha, beta := t.TempDir(), t.TempDir()
	startScratchSession(t, tm, "old-gc", map[string]string{cityPathEnv: alpha})
	startScratchSession(t, tm, "leftover", map[string]string{cityPathEnv: beta})
	home, newcomer := provider(alpha), provider(t.TempDir())

	// While an older gc serves alpha, which holds alpha's controller lock and
	// marks nothing, beta's leftover session does not make beta at home here.
	if err := os.Mkdir(filepath.Join(alpha, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	served, err := os.Create(filepath.Join(alpha, ".gc", "controller.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(served.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, provider(beta).CheckCityServer(), tm.cfg.SocketName, alpha)
	if err := served.Close(); err != nil {
		t.Fatal(err)
	}

	// Another city's leftover session does not hold the city out.
	claim, err := home.ClaimCityServer()
	if err != nil {
		t.Fatalf("a city is held out of its own socket: %v", err)
	}
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, newcomer.CheckCityServer(), tm.cfg.SocketName)

	// With only its own sessions on it, the server takes the city's mark.
	if err := tm.KillSession("leftover"); err != nil {
		t.Fatal(err)
	}
	if claim, err = home.ClaimCityServer(); err != nil {
		t.Fatal(err)
	}
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tm.KillSession("old-gc"); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, newcomer.CheckCityServer(), tm.cfg.SocketName, alpha)
	// The mark of a city whose folder is gone holds nothing for anyone.
	moved := alpha + "-moved"
	if err := os.Rename(alpha, moved); err != nil {
		t.Fatal(err)
	}
	if err := newcomer.CheckCityServer(); err != nil {
		t.Errorf("a deleted city's mark still blocks the socket: %v", err)
	}
	if err := os.Rename(moved, alpha); err != nil {
		t.Fatal(err)
	}
	// Nor does a single session of the newcomer (gc session new) get on it while
	// the city's supervisor is down: it would make the newcomer at home there.
	requireRefusal(t, newcomer.Start(context.Background(), "stray", runtime.Config{WorkDir: beta, Command: "exec sleep 300"}), tm.cfg.SocketName, alpha)
	if claim, err = home.ClaimCityServer(); err != nil {
		t.Fatalf("a city is held out of its own server: %v", err)
	}
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
}

// A city that stops fully beside another city's leftover session keeps its
// socket: the server stays up for the leftover, and the city starts on it again.
func TestCityServerStaysItsCitysAfterAFullStop(t *testing.T) {
	tm, provider := scratchCityServer(t)
	alpha := t.TempDir()
	startScratchSession(t, tm, "own", map[string]string{cityPathEnv: alpha})
	startScratchSession(t, tm, "leftover", map[string]string{cityPathEnv: "/made-up/gone"})
	home := provider(alpha)
	claim, err := home.ClaimCityServer()
	if err != nil {
		t.Fatal(err)
	}
	if err := home.Stop("own"); err != nil {
		t.Fatal(err)
	}
	if err := home.TeardownServer(); err == nil {
		t.Fatal("the server was torn down under another city's session")
	}
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}

	if err := home.CheckCityServer(); err != nil {
		t.Errorf("the city is held out of its own socket: %v", err)
	}
	if claim, err = home.ClaimCityServer(); err != nil {
		t.Fatalf("the city cannot take its own socket again: %v", err)
	}
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, provider(t.TempDir()).CheckCityServer(), tm.cfg.SocketName, alpha)
	// The leftover does not make its own city at home here: the server is
	// marked, and alpha must find its socket when it comes back.
	requireRefusal(t, provider("/made-up/gone").CheckCityServer(), tm.cfg.SocketName, alpha)
}

func TestCityServerTeardownKeepsWhatIsNotItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		other map[string]string
	}{
		{"another city's session", map[string]string{cityPathEnv: "/made-up/other"}},
		{"a session without an owner", map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tm, provider := scratchCityServer(t)
			p := provider(t.TempDir())
			if err := p.Start(context.Background(), "own", runtime.Config{WorkDir: t.TempDir(), Command: "exec sleep 300"}); err != nil {
				t.Fatal(err)
			}
			startScratchSession(t, tm, "other", tc.other)
			if err := p.Stop("own"); err != nil {
				t.Fatal(err)
			}
			if err := p.TeardownServer(); err == nil || !strings.Contains(err.Error(), "other") {
				t.Errorf("TeardownServer = %v, want an error that names the session it kept", err)
			}
			if alive, err := tm.HasSession("other"); !alive || err != nil {
				t.Fatalf("teardown killed a session that is not the city's: alive=%v error=%v", alive, err)
			}
			if err := tm.KillSession("other"); err != nil {
				t.Fatal(err)
			}
			if err := p.TeardownServer(); err != nil {
				t.Errorf("TeardownServer on an empty server = %v", err)
			}
			requireServerGone(t, tm)
		})
	}
	t.Run("another city's empty server", func(t *testing.T) {
		tm, provider := scratchCityServer(t)
		owner := t.TempDir()
		first := provider(owner)
		if err := first.Start(context.Background(), "own", runtime.Config{WorkDir: t.TempDir(), Command: "exec sleep 300"}); err != nil {
			t.Fatal(err)
		}
		if err := first.Stop("own"); err != nil {
			t.Fatal(err)
		}
		if err := provider(t.TempDir()).TeardownServer(); err == nil || !strings.Contains(err.Error(), owner) {
			t.Errorf("TeardownServer = %v, want a refusal that names the server's city", err)
		}
		if _, err := tm.listSessionNames(); err != nil {
			t.Errorf("another city's server is gone: %v", err)
		}
	})
}
