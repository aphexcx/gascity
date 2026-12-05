package dashboardproxy

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// entryPath is the address the token is used at. The proxy answers it
	// itself; it never reaches the API.
	entryPath = "/__gc_dashboard/enter"
	// tokenParam is the entry address's query parameter for the token.
	tokenParam = "token"
	// sessionCookieName names the cookie the token is exchanged for.
	sessionCookieName = "gc_dashboard_session"
	// runHostSuffix makes each run's host name a loopback name that browsers
	// resolve themselves.
	runHostSuffix = ".localhost"
)

// enterScript sends the browser on from the entry page to "/", replacing the
// entry address in its history.
const enterScript = `location.replace("/")`

// enteredPage is served once, in answer to the token. The navigation it starts
// comes from the dashboard's own page, so the browser sends the SameSite=Strict
// cookie with it however the entry address was opened.
const enteredPage = `<!doctype html><html><head><meta charset="utf-8">` +
	`<meta name="referrer" content="no-referrer">` +
	`<meta http-equiv="refresh" content="0;url=/">` +
	`<title>gc dashboard</title></head><body>` +
	`<script>` + enterScript + `</script>` +
	`<p><a href="/">Open the dashboard</a></p></body></html>`

// enteredPageCSP lets the entry page run only its own script.
var enteredPageCSP = func() string {
	sum := sha256.Sum256([]byte(enterScript))
	return "default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}()

// gate makes the proxy's own request checks before anything is forwarded.
type gate struct {
	hostPort string
	origin   string
	next     http.Handler
	entered  chan struct{}

	mu      sync.Mutex
	token   string // "" once used
	session string // "" until the token is used
}

func newGate(hostPort, origin, token string, next http.Handler) *gate {
	return &gate{hostPort: hostPort, origin: origin, token: token, next: next, entered: make(chan struct{})}
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != g.hostPort {
		refuse(w, http.StatusMisdirectedRequest, "this request is not addressed to this dashboard")
		return
	}
	if origins, ok := r.Header["Origin"]; ok && (len(origins) != 1 || origins[0] != g.origin) {
		refuse(w, http.StatusForbidden, "this request did not come from this dashboard's page")
		return
	}
	if r.URL.Path == entryPath {
		g.enter(w, r)
		return
	}
	if !g.hasSession(r) {
		refuse(w, http.StatusForbidden, `no dashboard session: open the address "gc dashboard" printed, or run "gc dashboard" again for a new one`)
		return
	}
	g.next.ServeHTTP(w, r)
}

// enter exchanges the one-time token for the session cookie.
func (g *gate) enter(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		refuse(w, http.StatusMethodNotAllowed, "the dashboard's address is opened with GET")
		return
	}
	session, ok := g.useToken(r.URL.Query().Get(tokenParam))
	if !ok {
		refuse(w, http.StatusForbidden, `this address was already used or is not this dashboard's: run "gc dashboard" again for a new one`)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    session,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", enteredPageCSP)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(enteredPage))
}

// useToken spends the token: it returns a new session value the first time
// the right token is given, and false every other time.
func (g *gate) useToken(given string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token == "" || subtle.ConstantTimeCompare([]byte(given), []byte(g.token)) != 1 {
		return "", false
	}
	session, err := newSecret()
	if err != nil {
		return "", false
	}
	g.token = ""
	g.session = session
	close(g.entered)
	return session, true
}

func (g *gate) hasSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.session != "" && subtle.ConstantTimeCompare([]byte(c.Value), []byte(g.session)) == 1
}

// refuse answers a request the gate turns away, and its connection with it.
// The read deadline of now ends at once whatever the client still sends of the
// request's body, which the server would otherwise read on with no deadline
// before it lets the connection go. "Connection: close" ends the connection
// after the refusal: a read cut by that deadline can cancel the connection's
// context, which the next request on it would inherit.
func refuse(w http.ResponseWriter, status int, msg string) {
	// The proxy serves HTTP/1 alone, where this fails only on a connection
	// that is already closed.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	h := w.Header()
	h.Set("Connection", "close")
	h.Set("Cache-Control", "no-store")
	http.Error(w, "gc dashboard: "+msg, status)
}

// newSecret returns 256 random bits, URL-safe.
func newSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("dashboard proxy: reading random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// newRunHostName returns a host name of this run's own: gc-<128 random bits,
// base32>.localhost.
func newRunHostName() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("dashboard proxy: reading random bytes: %w", err)
	}
	label := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:]))
	return "gc-" + label + runHostSuffix, nil
}
