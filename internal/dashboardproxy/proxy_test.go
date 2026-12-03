//go:build (linux && !android) || (darwin && !ios)

package dashboardproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/testutil"
)

// seenRequest is what the API behind the socket received.
type seenRequest struct {
	Method, Path, RawQuery, Host, Origin, Cookie, Referer, SecFetchSite string
}

// countingUpstream stands in for gc's API behind its socket: it records every
// request that reaches it, then answers through handler (or a plain 200).
type countingUpstream struct {
	mu      sync.Mutex
	seen    []seenRequest
	handler http.Handler
}

func (u *countingUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	u.seen = append(u.seen, seenRequest{
		Method:       r.Method,
		Path:         r.URL.Path,
		RawQuery:     r.URL.RawQuery,
		Host:         r.Host,
		Origin:       r.Header.Get("Origin"),
		Cookie:       r.Header.Get("Cookie"),
		Referer:      r.Header.Get("Referer"),
		SecFetchSite: r.Header.Get("Sec-Fetch-Site"),
	})
	u.mu.Unlock()
	if u.handler != nil {
		u.handler.ServeHTTP(w, r)
		return
	}
	_, _ = io.WriteString(w, "upstream "+r.URL.Path)
}

func (u *countingUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.seen)
}

func (u *countingUpstream) last() seenRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.seen) == 0 {
		return seenRequest{}
	}
	return u.seen[len(u.seen)-1]
}

// serveUpstream serves h on a test API socket and returns the socket's path.
func serveUpstream(t *testing.T, h http.Handler) string {
	t.Helper()
	lis, path, err := apisocket.Listen(filepath.Join(testutil.ShortTempDir(t, "gfdp-"), "api"), nil)
	if err != nil {
		t.Fatalf("apisocket.Listen: %v", err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(lis) //nolint:errcheck // ends with Close
	t.Cleanup(func() { _ = srv.Close() })
	return path
}

// logLines collects the proxy's own log lines.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logLines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func startProxy(t *testing.T, socketPath string) (*Server, *logLines) {
	t.Helper()
	logs := &logLines{}
	s, err := Start(Config{
		Upstream:     apisocket.Transport(socketPath),
		UpstreamBase: apisocket.BaseURL,
		Logf:         logs.logf,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, logs
}

// browser returns a client that keeps cookies as a browser does and reaches
// the proxy's port on 127.0.0.1 whatever host name a URL carries, the way a
// browser resolves a *.localhost name to loopback itself.
func browser(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Jar:     jar,
		Timeout: 10 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			return dialer.DialContext(ctx, "tcp4", net.JoinHostPort("127.0.0.1", port))
		}},
	}
}

func do(t *testing.T, c *http.Client, method, rawURL string, edit func(*http.Request)) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(req)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// enter uses the server's token with c, as the browser does with the address
// gc dashboard opens.
func enter(t *testing.T, c *http.Client, s *Server) *http.Response {
	t.Helper()
	resp, body := do(t, c, http.MethodGet, s.EntryURL(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("entry status = %d, body %q; want 200", resp.StatusCode, body)
	}
	return resp
}

func entryToken(t *testing.T, s *Server) string {
	t.Helper()
	u, err := url.Parse(s.EntryURL())
	if err != nil {
		t.Fatal(err)
	}
	tok := u.Query().Get(tokenParam)
	if tok == "" {
		t.Fatalf("entry URL %q carries no token", s.EntryURL())
	}
	return tok
}

func runName(t *testing.T, s *Server) (name string, port int) {
	t.Helper()
	u, err := url.Parse(s.Origin())
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return u.Hostname(), p
}

func sessionValue(t *testing.T, c *http.Client, s *Server) string {
	t.Helper()
	u, _ := url.Parse(s.Origin() + "/")
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == sessionCookieName {
			return ck.Value
		}
	}
	t.Fatalf("no %s cookie in the jar for %s", sessionCookieName, s.Origin())
	return ""
}

func TestTheTokenGivesASessionAndSendsTheBrowserOnWithoutIt(t *testing.T) {
	up := &countingUpstream{}
	s, _ := startProxy(t, serveUpstream(t, up))
	name, _ := runName(t, s)
	if !strings.HasSuffix(name, ".localhost") || !strings.HasPrefix(name, "gc-") {
		t.Fatalf("run host name = %q, want gc-<random>.localhost", name)
	}
	c := browser(t)

	resp := enter(t, c, s)
	var session *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == sessionCookieName {
			session = ck
		}
	}
	if session == nil {
		t.Fatalf("entry response set no %s cookie; Set-Cookie = %q", sessionCookieName, resp.Header.Values("Set-Cookie"))
	}
	if !session.HttpOnly || session.SameSite != http.SameSiteStrictMode || session.Path != "/" || session.Domain != "" {
		t.Fatalf("session cookie = %+v, want HttpOnly, SameSite=Strict, Path=/ and no Domain", session)
	}
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") || resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("entry headers Cache-Control=%q Referrer-Policy=%q, want no-store and no-referrer",
			resp.Header.Get("Cache-Control"), resp.Header.Get("Referrer-Policy"))
	}
	select {
	case <-s.Entered():
	default:
		t.Fatal("Entered() not closed after the token was used")
	}
	if up.count() != 0 {
		t.Fatalf("the entry request reached the API (%d requests), want none", up.count())
	}

	// The entry page sends the browser on to "/" from the page itself, so the
	// next request is a same-origin navigation that carries the cookie and no
	// token.
	resp2, body2 := do(t, c, http.MethodGet, s.Origin()+"/", func(r *http.Request) {
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	})
	if resp2.StatusCode != http.StatusOK || body2 != "upstream /" {
		t.Fatalf("GET / with the session = %d %q, want 200 from the API", resp2.StatusCode, body2)
	}
	got := up.last()
	if got.Path != "/" || got.RawQuery != "" {
		t.Fatalf("the API saw %q?%q, want / with no query", got.Path, got.RawQuery)
	}
	if got.SecFetchSite != "same-origin" {
		t.Fatalf("the API saw Sec-Fetch-Site %q, want same-origin passed through", got.SecFetchSite)
	}
	if got.Cookie != "" || got.Referer != "" {
		t.Fatalf("the API saw Cookie %q Referer %q, want neither", got.Cookie, got.Referer)
	}
	if got.Host != "localhost" {
		t.Fatalf("the API saw Host %q, want the socket's own base host localhost", got.Host)
	}
}

func TestTheEntryPageNavigatesToTheRootWithoutTheToken(t *testing.T) {
	up := &countingUpstream{}
	s, _ := startProxy(t, serveUpstream(t, up))
	resp, body := do(t, browser(t), http.MethodGet, s.EntryURL(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("entry status = %d", resp.StatusCode)
	}
	if !strings.Contains(body, `content="0;url=/"`) || !strings.Contains(body, `location.replace("/")`) {
		t.Fatalf("entry page = %q, want a meta refresh and location.replace to /", body)
	}
	if strings.Contains(body, entryToken(t, s)) {
		t.Fatal("the entry page carries the token")
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("entry Content-Type = %q, want text/html", ct)
	}
}

func TestTheTokenWorksOnce(t *testing.T) {
	up := &countingUpstream{}
	s, _ := startProxy(t, serveUpstream(t, up))

	wrong := strings.Replace(s.EntryURL(), tokenParam+"=", tokenParam+"=x", 1)
	if resp, _ := do(t, browser(t), http.MethodGet, wrong, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a wrong token = %d, want 403", resp.StatusCode)
	}
	first := browser(t)
	enter(t, first, s) // a wrong token does not use up the real one

	if resp, _ := do(t, browser(t), http.MethodGet, s.EntryURL(), nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a second use from another browser = %d, want 403", resp.StatusCode)
	}
	if resp, _ := do(t, first, http.MethodGet, s.EntryURL(), nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a second use from the same browser = %d, want 403", resp.StatusCode)
	}
	if resp, _ := do(t, browser(t), http.MethodPost, s.EntryURL(), nil); resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("a POST to the entry address = %d, want a refusal", resp.StatusCode)
	}
	if up.count() != 0 {
		t.Fatalf("entry requests reached the API (%d), want none", up.count())
	}
}

func TestARequestWithoutTheSessionIsRefusedAndNothingReachesTheSocket(t *testing.T) {
	up := &countingUpstream{}
	s, _ := startProxy(t, serveUpstream(t, up))
	enter(t, browser(t), s) // another browser holds the session

	forged := browser(t)
	u, _ := url.Parse(s.Origin() + "/")
	forged.Jar.SetCookies(u, []*http.Cookie{{Name: sessionCookieName, Value: "not-the-session"}})

	for _, c := range []*http.Client{browser(t), forged} {
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/"},
			{http.MethodGet, "/v0/cities"},
			{http.MethodPost, "/v0/city"},
			{http.MethodGet, "/api/health"},
			{http.MethodPost, "/api/client-errors"},
			{http.MethodGet, "/v0/events/stream"},
			{http.MethodOptions, "/v0/cities"},
		} {
			resp, _ := do(t, c, tc.method, s.Origin()+tc.path, func(r *http.Request) {
				r.Header.Set("X-GC-Request", "true")
			})
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s without the session = %d, want 403", tc.method, tc.path, resp.StatusCode)
			}
		}
	}
	if up.count() != 0 {
		t.Fatalf("%d requests without the session reached the API, want none", up.count())
	}
}

func TestARequestForAnotherHostIsRefused(t *testing.T) {
	up := &countingUpstream{}
	s, _ := startProxy(t, serveUpstream(t, up))
	c := browser(t)
	enter(t, c, s)
	name, port := runName(t, s)
	other := strconv.Itoa(port + 1)
	for _, host := range []string{
		"127.0.0.1:" + strconv.Itoa(port),
		"localhost:" + strconv.Itoa(port),
		"[::1]:" + strconv.Itoa(port),
		name + ":" + other,
		name,
		"gc-another.localhost:" + strconv.Itoa(port),
		strings.ToUpper(name) + ":" + strconv.Itoa(port),
	} {
		resp, _ := do(t, c, http.MethodGet, s.Origin()+"/v0/cities", func(r *http.Request) {
			r.Host = host
			r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionValue(t, c, s)})
		})
		if resp.StatusCode != http.StatusMisdirectedRequest {
			t.Errorf("Host %q = %d, want 421", host, resp.StatusCode)
		}
	}
	if up.count() != 0 {
		t.Fatalf("%d requests for another host reached the API, want none", up.count())
	}
}

func TestARequestFromAnotherOriginIsRefused(t *testing.T) {
	up := &countingUpstream{}
	s, _ := startProxy(t, serveUpstream(t, up))
	c := browser(t)
	enter(t, c, s)
	name, port := runName(t, s)
	other := strconv.Itoa(port + 1)
	for _, origin := range []string{
		"http://127.0.0.1:" + other,
		"http://localhost:" + other,
		"http://[::1]:" + other,
		"http://127.0.0.1:" + strconv.Itoa(port),
		"http://" + name + ":" + other,
		"https://" + name + ":" + strconv.Itoa(port),
		"http://gc-another.localhost:" + strconv.Itoa(port),
		"null",
		"",
	} {
		resp, _ := do(t, c, http.MethodPost, s.Origin()+"/v0/city", func(r *http.Request) {
			r.Header.Set("Origin", origin)
			r.Header.Set("X-GC-Request", "true")
		})
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("Origin %q = %d, want 403", origin, resp.StatusCode)
		}
	}
	if up.count() != 0 {
		t.Fatalf("%d requests from another origin reached the API, want none", up.count())
	}

	resp, _ := do(t, c, http.MethodPost, s.Origin()+"/v0/city", func(r *http.Request) {
		r.Header.Set("Origin", s.Origin())
		r.Header.Set("X-GC-Request", "true")
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a POST from the dashboard's own origin = %d, want it passed to the API", resp.StatusCode)
	}
	if got := up.last(); got.Method != http.MethodPost || got.Origin != apisocket.BaseURL {
		t.Fatalf("the API saw %s with Origin %q, want POST with the socket's own origin %q", got.Method, got.Origin, apisocket.BaseURL)
	}
}

// TestEveryRefusalIsReleasedWithinABoundWhateverTheClientStillSends pins
// order 3 of the first review's fix round: whichever check refuses a request,
// a client that goes on sending a body that never ends does not hold the
// connection open; the proxy closes it within the bound.
func TestEveryRefusalIsReleasedWithinABoundWhateverTheClientStillSends(t *testing.T) {
	const bound = 5 * time.Second
	up := &countingUpstream{}
	s, _ := startProxy(t, serveUpstream(t, up))
	name, port := runName(t, s)
	hostPort := net.JoinHostPort(name, strconv.Itoa(port))
	for _, tc := range []struct {
		name, method, target, host, header string
		want                               int
	}{
		{"another host", http.MethodPost, "/v0/city", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), "", http.StatusMisdirectedRequest},
		{"another origin", http.MethodPost, "/v0/city", hostPort, "Origin: http://elsewhere.example\r\n", http.StatusForbidden},
		{"no session", http.MethodPost, "/v0/city", hostPort, "", http.StatusForbidden},
		{"the entry address not with GET", http.MethodPost, entryPath + "?" + tokenParam + "=" + entryToken(t, s), hostPort, "", http.StatusMethodNotAllowed},
		{"the entry address with a wrong token", http.MethodGet, entryPath + "?" + tokenParam + "=not-the-token", hostPort, "", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close() //nolint:errcheck
			if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\n%sTransfer-Encoding: chunked\r\n\r\n", tc.method, tc.target, tc.host, tc.header); err != nil {
				t.Fatal(err)
			}
			// The body never ends: one chunk now and another every 50ms
			// until the connection is closed or the test is over.
			stopSending := make(chan struct{})
			sending := make(chan struct{})
			go func() {
				defer close(sending)
				for {
					if _, err := io.WriteString(conn, "5\r\nchunk\r\n"); err != nil {
						return
					}
					select {
					case <-stopSending:
						return
					case <-time.After(50 * time.Millisecond):
					}
				}
			}()
			defer func() { close(stopSending); <-sending }()

			if err := conn.SetReadDeadline(time.Now().Add(bound)); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(conn)
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatalf("the connection of a refused request whose body never ends was still open %s later; it had answered %q", bound, got)
			}
			// A reset may cut the answer off; when it arrived it is the refusal.
			if len(got) > 0 {
				resp, err := http.ReadResponse(bufio.NewReader(strings.NewReader(string(got))), nil)
				if err != nil {
					t.Fatalf("the answer %q is not an HTTP response: %v", got, err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != tc.want {
					t.Fatalf("the refusal = %d, want %d", resp.StatusCode, tc.want)
				}
			}
		})
	}
	if up.count() != 0 {
		t.Fatalf("%d refused requests reached the API, want none", up.count())
	}
}

func TestStreamsPassThroughAsTheyAreWrittenAndEndWithEitherSide(t *testing.T) {
	release := make(chan struct{})
	upstreamDone := make(chan struct{}, 4)
	up := &countingUpstream{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { upstreamDone <- struct{}{} }()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: tagged_event\ndata: {\"n\":1}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})}
	s, _ := startProxy(t, serveUpstream(t, up))
	c := browser(t)
	enter(t, c, s)
	c.Timeout = 0

	readFirstEvent := func() (*http.Response, *bufio.Reader) {
		t.Helper()
		resp, err := c.Get(s.Origin() + "/v0/events/stream")
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream status = %d", resp.StatusCode)
		}
		br := bufio.NewReader(resp.Body)
		got := make(chan string, 1)
		go func() {
			line, _ := br.ReadString('\n')
			got <- line
		}()
		select {
		case line := <-got:
			if line != "event: tagged_event\n" {
				t.Fatalf("first stream line = %q", line)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the stream's first event did not pass through while the stream stayed open")
		}
		return resp, br
	}

	// The browser ends the stream: the API's side ends too.
	resp, _ := readFirstEvent()
	_ = resp.Body.Close()
	select {
	case <-upstreamDone:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the browser's side did not end the API's side of the stream")
	}

	// The API ends the stream: the browser's side ends too.
	resp, br := readFirstEvent()
	defer resp.Body.Close() //nolint:errcheck
	close(release)
	ended := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, br)
		ended <- err
	}()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the API ending the stream did not end the browser's side")
	}
}

func TestItListensOnTheTwoLoopbackAddressesAndNothingElse(t *testing.T) {
	s, _ := startProxy(t, serveUpstream(t, &countingUpstream{}))
	_, port := runName(t, s)

	ips := map[string]bool{}
	for _, a := range s.Addrs() {
		tcp, ok := a.(*net.TCPAddr)
		if !ok {
			t.Fatalf("listener address %v is not TCP", a)
		}
		if tcp.Port != port {
			t.Fatalf("listener %v is not on the run's port %d", tcp, port)
		}
		if !tcp.IP.IsLoopback() || tcp.IP.IsUnspecified() {
			t.Fatalf("listener %v is not on a loopback address", tcp)
		}
		ips[tcp.IP.String()] = true
	}
	if !ips["127.0.0.1"] {
		t.Fatalf("listeners %v, want 127.0.0.1", s.Addrs())
	}
	if s.Notice() == "" && (!ips["::1"] || len(ips) != 2) {
		t.Fatalf("listeners %v with no notice, want exactly 127.0.0.1 and ::1", s.Addrs())
	}
	if s.Notice() != "" && len(ips) != 1 {
		t.Fatalf("listeners %v with notice %q, want 127.0.0.1 alone", s.Addrs(), s.Notice())
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() || ipnet.IP.IsLinkLocalUnicast() || ipnet.IP.IsMulticast() {
			continue
		}
		target := net.JoinHostPort(ipnet.IP.String(), strconv.Itoa(port))
		conn, err := net.DialTimeout("tcp", target, time.Second)
		if err == nil {
			_ = conn.Close()
			t.Errorf("a connection to %s, a non-loopback address of this machine, was answered", target)
		}
		checked++
	}
	t.Logf("checked %d non-loopback addresses of this machine at port %d", checked, port)
}

// fakeListen routes listen through the real one but fails the ::1 bind with errFor
// the first times calls.
func fakeListen(t *testing.T, errFor error, times int) *int {
	t.Helper()
	realListen := listen
	v4Binds := 0
	failed := 0
	listen = func(network, address string) (net.Listener, error) {
		if network == "tcp4" {
			v4Binds++
		}
		if network == "tcp6" && failed < times {
			failed++
			return nil, &net.OpError{Op: "listen", Net: network, Err: os.NewSyscallError("bind", errFor)}
		}
		return realListen(network, address)
	}
	t.Cleanup(func() { listen = realListen })
	return &v4Binds
}

func TestABusyPortOnIPv6PicksAnotherPortForBoth(t *testing.T) {
	v4Binds := fakeListen(t, syscall.EADDRINUSE, 2)
	s, _ := startProxy(t, serveUpstream(t, &countingUpstream{}))
	if *v4Binds != 3 {
		t.Fatalf("127.0.0.1 was bound %d times, want 3 (two ports given back, the third kept)", *v4Binds)
	}
	if s.Notice() != "" || len(s.Addrs()) != 2 {
		t.Fatalf("listeners %v notice %q, want both loopback addresses and no notice", s.Addrs(), s.Notice())
	}
}

// TestAMachineWithNoIPv6LoopbackServes127001AloneAtAnAddressThatCannotResolveToIPv6
// pins order 1 of the first review's fix round: when the ::1 bind fails with
// an error that means this machine has no IPv6 loopback at all, the proxy
// serves 127.0.0.1 alone, says so, and its address names 127.0.0.1 itself, not
// a .localhost name a browser may send to ::1.
func TestAMachineWithNoIPv6LoopbackServes127001AloneAtAnAddressThatCannotResolveToIPv6(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EADDRNOTAVAIL, syscall.EAFNOSUPPORT} {
		t.Run(errno.Error(), func(t *testing.T) {
			fakeListen(t, errno, 1)
			up := &countingUpstream{}
			s, _ := startProxy(t, serveUpstream(t, up))
			addrs := s.Addrs()
			if len(addrs) != 1 || !addrs[0].(*net.TCPAddr).IP.Equal(net.IPv4(127, 0, 0, 1)) {
				t.Fatalf("listeners %v, want 127.0.0.1 alone", addrs)
			}
			n := s.Notice()
			if n == "" || strings.Contains(n, "\n") || !strings.Contains(n, "127.0.0.1") || !strings.Contains(n, "::1") {
				t.Fatalf("notice = %q, want one line naming 127.0.0.1 and ::1", n)
			}

			for what, raw := range map[string]string{"entry address": s.EntryURL(), "origin": s.Origin()} {
				u, err := url.Parse(raw)
				if err != nil {
					t.Fatal(err)
				}
				ip := net.ParseIP(u.Hostname())
				if ip == nil || ip.To4() == nil || !ip.IsLoopback() {
					t.Fatalf("the %s %q names %q, which may resolve to ::1; want an IPv4 loopback address", what, raw, u.Hostname())
				}
				if u.Port() != strconv.Itoa(addrs[0].(*net.TCPAddr).Port) {
					t.Fatalf("the %s %q is not at the port served, %v", what, raw, addrs[0])
				}
			}

			c := browser(t)
			enter(t, c, s)
			if resp, body := do(t, c, http.MethodGet, s.Origin()+"/v0/cities", nil); resp.StatusCode != http.StatusOK || up.count() != 1 {
				t.Fatalf("a request with the session at %s = %d %q, %d reached the API; want 200 and one", s.Origin(), resp.StatusCode, body, up.count())
			}
		})
	}
}

// failIPv6Bind routes listen through the real one but fails every ::1 bind
// with errno, and returns the 127.0.0.1 listeners it handed out.
func failIPv6Bind(t *testing.T, errno syscall.Errno) *[]net.Listener {
	t.Helper()
	realListen := listen
	var v4 []net.Listener
	listen = func(network, address string) (net.Listener, error) {
		if network == "tcp6" {
			return nil, &net.OpError{Op: "listen", Net: network, Err: os.NewSyscallError("bind", errno)}
		}
		l, err := realListen(network, address)
		if err == nil {
			v4 = append(v4, l)
		}
		return l, err
	}
	t.Cleanup(func() { listen = realListen })
	return &v4
}

// TestAnIPv6BindErrorThatIsNotAMissingLoopbackFailsTheStart pins order 1 of
// the first review's fix round: a ::1 bind error other than a taken port or a
// machine with no IPv6 loopback fails the start with that error, gives
// 127.0.0.1 back, and hands out no address (so no token is printed).
func TestAnIPv6BindErrorThatIsNotAMissingLoopbackFailsTheStart(t *testing.T) {
	path := serveUpstream(t, &countingUpstream{})
	for _, errno := range []syscall.Errno{syscall.EMFILE, syscall.EACCES, syscall.EPERM, syscall.ENOBUFS} {
		t.Run(errno.Error(), func(t *testing.T) {
			v4 := failIPv6Bind(t, errno)
			s, err := Start(Config{Upstream: apisocket.Transport(path), UpstreamBase: apisocket.BaseURL})
			if err == nil {
				defer s.Close() //nolint:errcheck
				t.Fatalf("Start with ::1 failing on %q = nil error, serving %v at %s with notice %q; want the start to fail", errno, s.Addrs(), s.Origin(), s.Notice())
			}
			if !errors.Is(err, errno) {
				t.Fatalf("Start error %q does not carry the ::1 bind error %q", err, errno)
			}
			if s != nil {
				t.Fatalf("Start failed but returned a server with address %q", s.EntryURL())
			}
			if len(*v4) == 0 {
				t.Fatal("127.0.0.1 was never bound")
			}
			for _, l := range *v4 {
				if conn, derr := net.DialTimeout("tcp", l.Addr().String(), time.Second); derr == nil {
					_ = conn.Close()
					t.Fatalf("127.0.0.1 still answers at %s after the start failed", l.Addr())
				}
			}
		})
	}
}

// errPlantedAccept is the error a stoppingListener's Accept returns once
// failed: not a net.Error, so http.Server.Serve ends on it.
var errPlantedAccept = errors.New("planted accept failure")

// stoppingListener is a real listener whose Accept the test can make fail for
// good, ending the serving loop that owns it.
type stoppingListener struct {
	net.Listener
	failed atomic.Bool
}

func (l *stoppingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil && l.failed.Load() {
		return nil, errPlantedAccept
	}
	return c, err
}

func (l *stoppingListener) fail() {
	l.failed.Store(true)
	_ = l.Close()
}

// TestOneServingLoopEndingStopsTheOther pins order 1 of the first review's fix
// round: when the serving loop of either loopback address ends, the proxy
// stops serving the other one too and says so.
func TestOneServingLoopEndingStopsTheOther(t *testing.T) {
	for _, failing := range []string{"tcp4", "tcp6"} {
		t.Run(failing, func(t *testing.T) {
			realListen := listen
			var mu sync.Mutex
			planted := map[string]*stoppingListener{}
			listen = func(network, address string) (net.Listener, error) {
				l, err := realListen(network, address)
				if err != nil {
					return nil, err
				}
				sl := &stoppingListener{Listener: l}
				mu.Lock()
				planted[network] = sl
				mu.Unlock()
				return sl, nil
			}
			t.Cleanup(func() { listen = realListen })

			s, logs := startProxy(t, serveUpstream(t, &countingUpstream{}))
			if len(s.Addrs()) != 2 {
				t.Skipf("this machine serves %v alone (%s); the test needs both loopback addresses", s.Addrs(), s.Notice())
			}
			mu.Lock()
			dead := planted[failing]
			var other net.Addr
			for network, l := range planted {
				if network != failing {
					other = l.Addr()
				}
			}
			mu.Unlock()
			if conn, err := net.DialTimeout("tcp", other.String(), time.Second); err != nil {
				t.Fatalf("%s does not answer before the other loop ends: %v", other, err)
			} else {
				_ = conn.Close()
			}

			dead.fail()

			deadline := time.After(5 * time.Second)
			for {
				conn, err := net.DialTimeout("tcp", other.String(), time.Second)
				if err != nil {
					break
				}
				_ = conn.Close()
				select {
				case <-deadline:
					t.Fatalf("%s still answers 5s after the serving loop of %s ended", other, dead.Addr())
				case <-time.After(20 * time.Millisecond):
				}
			}

			var said bool
			for _, line := range logs.all() {
				if strings.Contains(line, dead.Addr().String()) && strings.Contains(line, errPlantedAccept.Error()) && strings.Contains(line, "every address") {
					said = true
				}
			}
			if !said {
				t.Fatalf("log lines %q, want one naming %s, why it stopped, and that the dashboard stopped serving on every address", logs.all(), dead.Addr())
			}
		})
	}
}

// TestWaitEndsWithItsContextOrWithWhyTheProxyStoppedOnItsOwn pins what gc
// dashboard waits on: Wait returns nil once its context ends, and returns why
// once the proxy has stopped serving on its own.
func TestWaitEndsWithItsContextOrWithWhyTheProxyStoppedOnItsOwn(t *testing.T) {
	path := serveUpstream(t, &countingUpstream{})

	s, _ := startProxy(t, path)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Wait(ended); err != nil {
		t.Fatalf("Wait with its context ended = %v, want nil", err)
	}

	realListen := listen
	var planted *stoppingListener
	listen = func(network, address string) (net.Listener, error) {
		l, err := realListen(network, address)
		if err != nil || network != "tcp4" {
			return l, err
		}
		planted = &stoppingListener{Listener: l}
		return planted, nil
	}
	t.Cleanup(func() { listen = realListen })
	s, _ = startProxy(t, path)
	planted.fail()
	done := make(chan error, 1)
	go func() { done <- s.Wait(context.Background()) }()
	select {
	case err := <-done:
		if !errors.Is(err, errPlantedAccept) {
			t.Fatalf("Wait after the 127.0.0.1 serving loop ended = %v, want that loop's error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return within 5s of a serving loop ending")
	}
}

func TestClosingEndsTheListenersAndANewStartGetsANewNameAndToken(t *testing.T) {
	path := serveUpstream(t, &countingUpstream{})
	first, _ := startProxy(t, path)
	name1, _ := runName(t, first)
	tok1 := entryToken(t, first)
	addrs := first.Addrs()
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, a := range addrs {
		if conn, err := net.DialTimeout("tcp", a.String(), time.Second); err == nil {
			_ = conn.Close()
			t.Fatalf("%s still answers after Close", a)
		}
	}

	second, _ := startProxy(t, path)
	name2, _ := runName(t, second)
	if name2 == name1 || entryToken(t, second) == tok1 {
		t.Fatalf("a new start kept the name or the token: %s, %s", name1, name2)
	}
}

func TestNoLogLineCarriesTheNameTheTokenOrTheSession(t *testing.T) {
	// The API's socket folder is there but nothing listens: every forwarded
	// request fails and the proxy logs it.
	folder := filepath.Join(testutil.ShortTempDir(t, "gfdp-"), "api")
	lis, path, err := apisocket.Listen(folder, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = lis.Close()

	s, logs := startProxy(t, path)
	c := browser(t)
	enter(t, c, s)
	for i := 0; i < 3; i++ {
		if resp, _ := do(t, c, http.MethodGet, s.Origin()+"/v0/cities", nil); resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("a request with the API down = %d, want 502", resp.StatusCode)
		}
	}
	do(t, browser(t), http.MethodGet, s.EntryURL(), nil)
	do(t, browser(t), http.MethodGet, s.Origin()+"/", nil)

	lines := logs.all()
	if len(lines) != 1 {
		t.Fatalf("log lines = %q, want exactly one for the API not answering", lines)
	}
	name, _ := runName(t, s)
	secrets := map[string]string{"name": name, "token": entryToken(t, s), "session": sessionValue(t, c, s)}
	for _, line := range lines {
		for what, v := range secrets {
			if strings.Contains(line, v) {
				t.Fatalf("log line %q carries the %s", line, what)
			}
		}
	}
}

func TestStartRefusesAnIncompleteConfig(t *testing.T) {
	for _, cfg := range []Config{
		{UpstreamBase: apisocket.BaseURL},
		{Upstream: http.DefaultTransport},
		{Upstream: http.DefaultTransport, UpstreamBase: "localhost:8372"},
	} {
		if s, err := Start(cfg); err == nil {
			_ = s.Close()
			t.Errorf("Start(%+v) = nil error, want a refusal", cfg)
		}
	}
}

func TestAddrInUseRecognizesTheWrappedError(t *testing.T) {
	err := &net.OpError{Op: "listen", Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}
	if !addrInUse(err) || addrInUse(errors.New("other")) {
		t.Fatal("addrInUse does not tell a taken port from another error")
	}
}
