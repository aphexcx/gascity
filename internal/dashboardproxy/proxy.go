// Package dashboardproxy serves gc's dashboard to a browser on this machine
// through a local port of its own, entered by a one-time token, and passes
// every admitted request on to gc's API.
//
// Each run gets a host name of its own under .localhost, so the session
// cookie, which carries no Domain, goes only to this run. On a machine with no
// IPv6 loopback the run is served at 127.0.0.1 itself instead, since a
// .localhost name may still send the browser to ::1. The proxy answers only
// requests whose Host is exactly that name and port, whose Origin, when
// present, is exactly this run's origin, and that carry the session the token
// gave. Anything else is refused before it reaches the API.
package dashboardproxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// Config says where admitted requests go and where the proxy's own error
// lines are written.
type Config struct {
	// Upstream carries each admitted request to gc's API.
	Upstream http.RoundTripper
	// UpstreamBase is the scheme and host requests are addressed to over
	// Upstream, such as apisocket.BaseURL for the API socket.
	UpstreamBase string
	// Logf receives the proxy's own error lines. It is never handed the
	// token, the session value or the run's host name. Nil discards them.
	Logf func(format string, args ...any)
}

// Server is one run of the dashboard's local port.
type Server struct {
	srv      *http.Server
	gate     *gate
	lns      []net.Listener
	notice   string
	entryURL string
	origin   string
	wg       sync.WaitGroup
	once     sync.Once

	// stopped is closed once serving has stopped on its own; stopErr says
	// why and is set before stopped is closed.
	stopped  chan struct{}
	stopErr  error
	stopOnce sync.Once
}

// Start picks this run's host name, token and port, listens on 127.0.0.1 and
// ::1 at that port, and serves until Close or until either address stops
// being served, which stops both.
func Start(cfg Config) (*Server, error) {
	if cfg.Upstream == nil {
		return nil, errors.New("dashboard proxy: no upstream transport")
	}
	target, err := url.Parse(cfg.UpstreamBase)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return nil, fmt.Errorf("dashboard proxy: upstream base %q is not an http(s) URL with a host", cfg.UpstreamBase)
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	name, err := newRunHostName()
	if err != nil {
		return nil, err
	}
	token, err := newSecret()
	if err != nil {
		return nil, err
	}
	lns, notice, err := listenLoopbackPair()
	if err != nil {
		return nil, fmt.Errorf("dashboard proxy: %w", err)
	}
	addr := lns[0].Addr().(*net.TCPAddr)
	host := name
	if len(lns) == 1 {
		// No IPv6 loopback: the address names the one address served.
		host = addr.IP.String()
	}
	hostPort := net.JoinHostPort(host, strconv.Itoa(addr.Port))
	origin := "http://" + hostPort

	g := newGate(hostPort, origin, token, newForwarder(target, cfg.Upstream, logf))
	s := &Server{
		srv: &http.Server{
			Handler:           g,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       2 * time.Minute,
			ErrorLog:          log.New(logfWriter(logf), "gc dashboard: ", 0),
		},
		gate:     g,
		lns:      lns,
		notice:   notice,
		entryURL: origin + entryPath + "?" + url.Values{tokenParam: {token}}.Encode(),
		origin:   origin,
		stopped:  make(chan struct{}),
	}
	for _, l := range lns {
		s.wg.Add(1)
		go func(l net.Listener) {
			defer s.wg.Done()
			err := s.srv.Serve(l)
			if errors.Is(err, http.ErrServerClosed) {
				return
			}
			// One address is no longer served: stop the other as well, so
			// the run never serves one loopback address of the pair alone.
			s.stopOnce.Do(func() {
				s.stopErr = fmt.Errorf("serving on %s stopped: %w", l.Addr(), err)
				logf("gc dashboard: %v; the dashboard stopped serving on every address", s.stopErr)
				_ = s.srv.Close()
				close(s.stopped)
			})
		}(l)
	}
	return s, nil
}

// EntryURL is the address that carries this run's one-time token.
func (s *Server) EntryURL() string { return s.entryURL }

// Origin is this run's origin: http://<run host name>:<port>.
func (s *Server) Origin() string { return s.origin }

// Addrs are the addresses the proxy listens on.
func (s *Server) Addrs() []net.Addr {
	out := make([]net.Addr, 0, len(s.lns))
	for _, l := range s.lns {
		out = append(out, l.Addr())
	}
	return out
}

// Notice is one line saying the proxy serves 127.0.0.1 alone because ::1
// could not be bound, or "" when it serves both.
func (s *Server) Notice() string { return s.notice }

// Entered is closed once the token has been used.
func (s *Server) Entered() <-chan struct{} { return s.gate.entered }

// Wait blocks until ctx ends, and returns nil, or until the proxy has stopped
// serving on its own, and returns why.
func (s *Server) Wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case <-s.stopped:
		return s.stopErr
	}
}

// Close stops listening and ends every open connection, streams included.
func (s *Server) Close() error {
	var err error
	s.once.Do(func() {
		err = s.srv.Close()
		s.wg.Wait()
	})
	return err
}

// logfWriter adapts Logf to the io.Writer the HTTP server's own error log
// needs.
type logfWriter func(format string, args ...any)

func (f logfWriter) Write(p []byte) (int, error) {
	line := string(p)
	if n := len(line); n > 0 && line[n-1] == '\n' {
		line = line[:n-1]
	}
	f("%s", line)
	return len(p), nil
}
