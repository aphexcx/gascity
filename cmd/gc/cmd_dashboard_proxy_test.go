//go:build (linux && !android) || (darwin && !ios)

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/cityinit"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/supervisor"
)

var dashboardAddressRE = regexp.MustCompile(`http://gc-[a-z2-7]+\.localhost:[0-9]+/\S*token=[A-Za-z0-9_-]+`)

// dashboardRun is gc dashboard running in the background until stop.
type dashboardRun struct {
	stdout, stderr *syncBuffer
	cancel         context.CancelFunc
	done           chan struct{}
	err            error
}

func startDashboard(t *testing.T, args ...string) *dashboardRun {
	t.Helper()
	r := &dashboardRun{stdout: newSyncBuffer(), stderr: newSyncBuffer(), done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	cmd := newDashboardCmd(r.stdout, r.stderr)
	cmd.SetArgs(args)
	cmd.SetOut(r.stdout)
	cmd.SetErr(r.stderr)
	go func() {
		r.err = cmd.ExecuteContext(ctx)
		close(r.done)
	}()
	t.Cleanup(func() { _ = r.stop(t) })
	return r
}

// address waits for the address gc dashboard prints.
func (r *dashboardRun) address(t *testing.T) string {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		if m := dashboardAddressRE.FindString(r.stdout.String()); m != "" {
			return m
		}
		select {
		case <-r.done:
			t.Fatalf("gc dashboard ended before printing an address: %v; stdout %q stderr %q", r.err, r.stdout.String(), r.stderr.String())
		case <-deadline:
			t.Fatalf("gc dashboard printed no address; stdout %q stderr %q", r.stdout.String(), r.stderr.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// stop ends the command, as Ctrl-C does, and waits for it.
func (r *dashboardRun) stop(t *testing.T) error {
	t.Helper()
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
		t.Fatal("gc dashboard did not end after its context was canceled")
	}
	return r.err
}

// dashboardBrowser returns a client that keeps cookies as a browser does and
// reaches the dashboard's port on 127.0.0.1 whatever host name a URL carries,
// the way a browser resolves a *.localhost name to loopback itself.
func dashboardBrowser(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{Jar: jar, Transport: &http.Transport{DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		return dialer.DialContext(ctx, "tcp4", net.JoinHostPort("127.0.0.1", port))
	}}}
}

func originOf(t *testing.T, entry string) string {
	t.Helper()
	u, err := url.Parse(entry)
	if err != nil {
		t.Fatal(err)
	}
	return u.Scheme + "://" + u.Host
}

func dashboardGet(t *testing.T, c *http.Client, rawURL string) (*http.Response, string) {
	t.Helper()
	resp, err := c.Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// dashProxyResolver is a supervisor's city registry whose supervisor-scope
// event recorder the test can read.
type dashProxyResolver struct {
	fakeDashResolver
	rec *events.Fake
}

func (r dashProxyResolver) SupervisorEventRecorder() events.Recorder { return r.rec }

// recordingInitializer records each city the API is asked to create.
type recordingInitializer struct {
	mu   sync.Mutex
	dirs []string
}

func (i *recordingInitializer) Scaffold(_ context.Context, req cityinit.InitRequest) (*cityinit.InitResult, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.dirs = append(i.dirs, req.Dir)
	return &cityinit.InitResult{CityName: filepath.Base(req.Dir), CityPath: req.Dir, ProviderUsed: req.Provider}, nil
}

func (i *recordingInitializer) Unregister(context.Context, cityinit.UnregisterRequest) (*cityinit.UnregisterResult, error) {
	return &cityinit.UnregisterResult{}, nil
}

func (i *recordingInitializer) created() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.dirs...)
}

// supervisorWithDashboardOnSocket serves a supervisor mux with the dashboard
// attached on the gc home's API socket alone (legacy_tcp_listener = false),
// and marks the supervisor running.
func supervisorWithDashboardOnSocket(t *testing.T, legacyTCP bool) (dashProxyResolver, *recordingInitializer) {
	t.Helper()
	gcHome := shortTempDir(t, "gc-home-")
	t.Setenv("GC_HOME", gcHome)
	t.Setenv("XDG_RUNTIME_DIR", shortTempDir(t, "gc-run-"))
	t.Setenv(apisocket.EnvVar, "")
	t.Setenv("GC_API_BASE_URL", "")
	t.Setenv("GC_NO_API", "")
	t.Setenv("GC_SUPERVISOR_DASHBOARD", "")
	t.Setenv("TMPDIR", shortTempDir(t, "gc-tmp-"))
	// Port 1: nothing listens there, so a TCP dial fails at once.
	conf := fmt.Sprintf("[supervisor]\nport = 1\nlegacy_tcp_listener = %t\n", legacyTCP)
	if err := os.WriteFile(supervisor.ConfigPath(), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	oldCityFlag, oldRigFlag := cityFlag, rigFlag
	cityFlag, rigFlag = "", ""
	t.Cleanup(func() { cityFlag, rigFlag = oldCityFlag, oldRigFlag })

	resolver := dashProxyResolver{
		fakeDashResolver: fakeDashResolver{cities: []api.CityInfo{{Name: "bright-lights", Path: "/cities/bright-lights", Running: true, Status: "running"}}},
		rec:              events.NewFake(),
	}
	initializer := &recordingInitializer{}
	mux := api.NewSupervisorMux(resolver, initializer, false, "test", "", time.Now())
	if _, err := attachDashboard(mux, resolver, false, "127.0.0.1", 0); err != nil {
		t.Fatalf("attachDashboard: %v", err)
	}
	lis, _, err := apisocket.Listen(apisocket.SupervisorFolder(gcHome), nil)
	if err != nil {
		t.Fatalf("apisocket.Listen: %v", err)
	}
	go mux.Serve(lis) //nolint:errcheck // ends with Shutdown
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mux.Shutdown(ctx)
	})

	oldAlive := supervisorAliveHook
	supervisorAliveHook = func() int { return 4242 }
	t.Cleanup(func() { supervisorAliveHook = oldAlive })
	return resolver, initializer
}

// captureServerLog sends the standard logger, which the API's request log uses,
// to a buffer the servers' goroutines can write while the test reads it.
func captureServerLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := newSyncBuffer()
	old := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return buf
}

// TestDashboardServesThePageTheAPIAndAStreamThroughItsOwnPort is test 1: with
// legacy_tcp_listener false, through gc dashboard's own port, the page loads,
// a /v0 read answers, a /v0 write lands, a route under /api answers and a
// stream delivers an event. No log line and no event carries the run's host
// name, the token or the session value.
func TestDashboardServesThePageTheAPIAndAStreamThroughItsOwnPort(t *testing.T) {
	resolver, initializer := supervisorWithDashboardOnSocket(t, false)
	stubDashboardTerminal(t, true)
	logs := captureServerLog(t)

	run := startDashboard(t, "--no-open")
	entry := run.address(t)
	origin := originOf(t, entry)
	c := dashboardBrowser(t)

	if resp, body := dashboardGet(t, c, entry); resp.StatusCode != http.StatusOK {
		t.Fatalf("entry = %d %q", resp.StatusCode, body)
	}
	if resp, body := dashboardGet(t, c, origin+"/"); resp.StatusCode != http.StatusOK || !strings.Contains(body, "favicon-calm.svg") {
		t.Fatalf("the page = %d, want 200 with the dashboard's index; body starts %.200q", resp.StatusCode, body)
	}
	if resp, body := dashboardGet(t, c, origin+"/v0/cities"); resp.StatusCode != http.StatusOK || !strings.Contains(body, "bright-lights") {
		t.Fatalf("GET /v0/cities = %d %q, want the city", resp.StatusCode, body)
	}
	if resp, body := dashboardGet(t, c, origin+"/api/health"); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("GET /api/health = %d %q", resp.StatusCode, body)
	}

	// Open the supervisor's event stream, then create a city: the write lands
	// behind the socket and its result arrives on the stream.
	streamCtx, cancelStream := context.WithCancel(context.Background())
	defer cancelStream()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, origin+"/v0/events/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET /v0/events/stream: %v", err)
	}
	defer stream.Body.Close() //nolint:errcheck
	if stream.StatusCode != http.StatusOK || !strings.HasPrefix(stream.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream = %d %q", stream.StatusCode, stream.Header.Get("Content-Type"))
	}
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stream.Body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "data:") && strings.Contains(sc.Text(), "request.result.city.create") {
				found <- sc.Text()
				return
			}
		}
	}()

	newCity := filepath.Join(t.TempDir(), "new-town")
	payload, _ := json.Marshal(map[string]string{"dir": newCity, "provider": "claude"})
	post, err := http.NewRequest(http.MethodPost, origin+"/v0/city", strings.NewReader(string(payload)))
	if err != nil {
		t.Fatal(err)
	}
	post.Header.Set("Content-Type", "application/json")
	post.Header.Set("X-GC-Request", "true")
	post.Header.Set("Origin", origin)
	resp, err := c.Do(post)
	if err != nil {
		t.Fatalf("POST /v0/city: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /v0/city = %d %q, want 202", resp.StatusCode, body)
	}
	if got := initializer.created(); len(got) != 1 || got[0] != newCity {
		t.Fatalf("cities created behind the socket = %v, want [%s]", got, newCity)
	}
	select {
	case <-found:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream delivered no request.result.city.create event")
	}
	cancelStream()

	if err := run.stop(t); err != nil {
		t.Fatalf("gc dashboard: %v", err)
	}

	u, _ := url.Parse(entry)
	secrets := map[string]string{"host name": u.Hostname(), "token": u.Query().Get("token")}
	for _, ck := range c.Jar.Cookies(&url.URL{Scheme: "http", Host: u.Host, Path: "/"}) {
		secrets["session "+ck.Name] = ck.Value
	}
	if len(secrets) != 3 {
		t.Fatalf("secrets to look for = %v, want the name, the token and one session value", secrets)
	}
	recorded, err := resolver.rec.List(events.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded) == 0 {
		t.Fatal("no events were recorded; the check below would prove nothing")
	}
	eventText, _ := json.Marshal(recorded)
	for what, v := range secrets {
		if strings.Contains(logs.String(), v) {
			t.Errorf("a log line carries the %s", what)
		}
		if strings.Contains(run.stderr.String(), v) {
			t.Errorf("gc dashboard's stderr carries the %s", what)
		}
		if strings.Contains(string(eventText), v) {
			t.Errorf("a recorded event carries the %s", what)
		}
	}
}

// TestDashboardEndsWithNothingListeningAndANewRunGetsANewToken is test 5.
func TestDashboardEndsWithNothingListeningAndANewRunGetsANewToken(t *testing.T) {
	supervisorWithDashboardOnSocket(t, false)
	stubDashboardTerminal(t, true)

	first := startDashboard(t, "--no-open")
	entry1 := first.address(t)
	u, _ := url.Parse(entry1)
	port := u.Port()
	for _, host := range []string{"127.0.0.1", "::1"} {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), time.Second)
		if err != nil {
			if host == "::1" && strings.Contains(first.stderr.String(), "127.0.0.1") {
				continue // this machine serves 127.0.0.1 alone and said so
			}
			t.Fatalf("dial %s:%s while gc dashboard runs: %v", host, port, err)
		}
		_ = conn.Close()
	}
	if err := first.stop(t); err != nil {
		t.Fatalf("gc dashboard: %v", err)
	}
	for _, host := range []string{"127.0.0.1", "::1"} {
		if conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), time.Second); err == nil {
			_ = conn.Close()
			t.Fatalf("%s:%s still answers after gc dashboard ended", host, port)
		}
	}

	second := startDashboard(t, "--no-open")
	entry2 := second.address(t)
	u2, _ := url.Parse(entry2)
	if u2.Query().Get("token") == u.Query().Get("token") || u2.Hostname() == u.Hostname() {
		t.Fatalf("a new run kept the token or the host name: %s then %s", entry1, entry2)
	}
	if resp, _ := dashboardGet(t, dashboardBrowser(t), entry2); resp.StatusCode != http.StatusOK {
		t.Fatalf("the new run's token = %d, want 200", resp.StatusCode)
	}
}

// TestDashboardOpensTheBrowserThroughAnOwnerOnlyPage pins mark D4: the
// browser is opened on a page in a folder only this account can open, so the
// token is not in the opener's arguments; the page goes once the token is used
// and its folder goes when the command ends.
func TestDashboardOpensTheBrowserThroughAnOwnerOnlyPage(t *testing.T) {
	supervisorWithDashboardOnSocket(t, false)
	stubDashboardTerminal(t, true)
	opened := stubDashboardOpen(t)

	run := startDashboard(t)
	entry := run.address(t)
	token := regexp.MustCompile(`token=([A-Za-z0-9_-]+)`).FindStringSubmatch(entry)[1]

	var page string
	deadline := time.After(10 * time.Second)
	for page == "" {
		select {
		case <-deadline:
			t.Fatal("gc dashboard opened nothing")
		case <-time.After(10 * time.Millisecond):
			page = opened()
		}
	}
	if strings.Contains(page, token) {
		t.Fatalf("the browser was opened with %q, which carries the token", page)
	}
	info, err := os.Lstat(page)
	if err != nil {
		t.Fatalf("the opened page: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("the opened page's mode = %v, want 0600", info.Mode())
	}
	dirInfo, err := os.Lstat(filepath.Dir(page))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("the opened page's folder mode = %v, want 0700", dirInfo.Mode())
	}
	data, err := os.ReadFile(page)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), strings.ReplaceAll(entry, "&", "&amp;")) {
		t.Fatalf("the opened page does not forward to the printed address; page %q", data)
	}

	if resp, _ := dashboardGet(t, dashboardBrowser(t), entry); resp.StatusCode != http.StatusOK {
		t.Fatalf("entry = %d", resp.StatusCode)
	}
	for {
		if _, err := os.Lstat(page); errors.Is(err, os.ErrNotExist) {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the opened page is still there after the token was used")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := run.stop(t); err != nil {
		t.Fatalf("gc dashboard: %v", err)
	}
	if _, err := os.Lstat(filepath.Dir(page)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the page's folder after gc dashboard ended: %v, want it gone", err)
	}
}

// TestDashboardRemovesAnUnusedPageWhenItEnds pins that a page the browser
// never loaded is removed with its folder when the command ends.
func TestDashboardRemovesAnUnusedPageWhenItEnds(t *testing.T) {
	supervisorWithDashboardOnSocket(t, false)
	stubDashboardTerminal(t, true)
	opened := stubDashboardOpen(t)

	run := startDashboard(t)
	run.address(t)
	deadline := time.After(10 * time.Second)
	for opened() == "" {
		select {
		case <-deadline:
			t.Fatal("gc dashboard opened nothing")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := run.stop(t); err != nil {
		t.Fatalf("gc dashboard: %v", err)
	}
	if _, err := os.Lstat(filepath.Dir(opened())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the unused page's folder after gc dashboard ended: %v, want it gone", err)
	}
}

// TestDashboardNoOpenServesAndPrintsTheAddress pins mark D2 as ruled for
// --no-open, and that "serve" is a second name for the same command.
func TestDashboardNoOpenServesAndPrintsTheAddress(t *testing.T) {
	supervisorWithDashboardOnSocket(t, false)
	stubDashboardTerminal(t, true)
	opened := stubDashboardOpen(t)

	for _, args := range [][]string{{"--no-open"}, {"serve", "--no-open"}} {
		run := startDashboard(t, args...)
		entry := run.address(t)
		if !strings.Contains(run.stdout.String(), "Ctrl-C") {
			t.Fatalf("gc dashboard %v printed %q, want it to say it serves until Ctrl-C", args, run.stdout.String())
		}
		c := dashboardBrowser(t)
		if resp, _ := dashboardGet(t, c, entry); resp.StatusCode != http.StatusOK {
			t.Fatalf("gc dashboard %v: entry = %d", args, resp.StatusCode)
		}
		if resp, body := dashboardGet(t, c, originOf(t, entry)+"/v0/cities"); resp.StatusCode != http.StatusOK || !strings.Contains(body, "bright-lights") {
			t.Fatalf("gc dashboard %v: GET /v0/cities = %d %q", args, resp.StatusCode, body)
		}
		if err := run.stop(t); err != nil {
			t.Fatalf("gc dashboard %v: %v", args, err)
		}
	}
	if got := opened(); got != "" {
		t.Fatalf("gc dashboard --no-open opened %q, want nothing", got)
	}
}

// TestDashboardUsesTheSocketWhileTheTCPListenerIsStillOn pins mark D3: the
// proxy forwards to the socket whatever legacy_tcp_listener says.
func TestDashboardUsesTheSocketWhileTheTCPListenerIsStillOn(t *testing.T) {
	supervisorWithDashboardOnSocket(t, true)
	up, err := resolveDashboardUpstream("")
	if err != nil {
		t.Fatalf("resolveDashboardUpstream: %v", err)
	}
	if up.base != apisocket.BaseURL {
		t.Fatalf("upstream base = %q with legacy_tcp_listener on, want the socket's %q", up.base, apisocket.BaseURL)
	}

	stubDashboardTerminal(t, true)
	run := startDashboard(t, "--no-open")
	entry := run.address(t)
	c := dashboardBrowser(t)
	dashboardGet(t, c, entry)
	// The configured TCP port (1) has nothing behind it, so an answer can
	// only have come over the socket.
	if resp, body := dashboardGet(t, c, originOf(t, entry)+"/v0/cities"); resp.StatusCode != http.StatusOK || !strings.Contains(body, "bright-lights") {
		t.Fatalf("GET /v0/cities = %d %q, want the city over the socket", resp.StatusCode, body)
	}
}
