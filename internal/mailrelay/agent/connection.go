package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"
)

// All requests to the relay share one HTTP/2 connection. A connection can go
// dead without closing: a request that runs into its limit then ends its own
// stream only, the next one takes the same connection, and the system needs
// about a quarter of an hour to give it up. So the client gives it up itself,
// in two ways, because neither sees every dead connection in good time. A ping
// finds one on which nothing comes back, well before a request's limit. A
// request that got no answer within its limit finds one that still answers
// pings, as from a proxy that has lost its way to the relay.
const (
	// pingAfter is how long the connection may bring nothing before a ping
	// asks whether it still lives. A held read is silent for longer than that
	// by design; the answer to the ping keeps its connection.
	pingAfter = 10 * time.Second
	// pingLimit is how long the answer may take before the connection is
	// closed. Both together leave a send through the door time for a second
	// attempt inside doorSendLimit.
	pingLimit = 5 * time.Second
	// maxFrame is the least that HTTP/2 allows. Only a whole frame counts as a
	// sign of life, so a large one on a slow link would pass for silence.
	maxFrame = 16 << 10
)

// lostPing is what net/http counts when it closes a connection for a ping
// without an answer, and also when a connection closes for want of requests
// while a ping is under way. It serves the log line only.
const lostPing = "conn_close_lost_ping"

// newRelayTransport is the default transport with a health check on its
// HTTP/2 connections.
func newRelayTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: pingAfter, PingTimeout: pingLimit, MaxReadFrameSize: maxFrame}
	return t
}

// relayLink carries the requests to the relay, and never leaves one to a
// connection on which an earlier one got no answer.
type relayLink struct {
	fresh func() *http.Transport
	log   eventLog

	mu       sync.Mutex
	current  *http.Transport
	pingLost bool // on current's connection
	gaveUp   bool // and no connection has opened since
}

func newRelayLink(fresh func() *http.Transport, log eventLog) *relayLink {
	l := &relayLink{fresh: fresh, log: log}
	l.current = l.newTransport()
	return l
}

func (l *relayLink) newTransport() *http.Transport {
	t := l.fresh()
	t.HTTP2.CountError = func(kind string) {
		if kind == lostPing {
			l.mu.Lock()
			l.pingLost = l.pingLost || l.current == t
			l.mu.Unlock()
		}
	}
	return t
}

// RoundTrip implements http.RoundTripper.
func (l *relayLink) RoundTrip(req *http.Request) (*http.Response, error) {
	l.mu.Lock()
	t := l.current
	l.mu.Unlock()
	ctx := req.Context()
	var connected atomic.Bool
	resp, err := t.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			connected.Store(true)
			if !info.Reused {
				l.opened(t)
			}
		},
	})))
	if err != nil {
		// Without a connection there is none to give up.
		if connected.Load() {
			l.failed(ctx, t)
		}
		return nil, err
	}
	resp.Body = &linkBody{ReadCloser: resp.Body, failed: func() { l.failed(ctx, t) }}
	return resp, nil
}

// opened says that a new connection, t's, has taken the place of one given up.
func (l *relayLink) opened(t *http.Transport) {
	l.mu.Lock()
	again := l.gaveUp && l.current == t
	if l.current == t {
		l.gaveUp, l.pingLost = false, false
	}
	l.mu.Unlock()
	if again {
		l.log.printf("relay-connection opened")
	}
}

// failed is told of each request that failed on t's connection. When the
// request ran out of time, by the client's limit or by a shorter one of its
// caller, it gives the connection up: the next request gets a new transport.
// Requests still under way keep the old one to their end, and it closes when
// it has had none for its IdleConnTimeout. When a ping was lost, the transport
// has closed the connection itself. Of several requests that fail together,
// the first speaks for all.
func (l *relayLink) failed(ctx context.Context, t *http.Transport) {
	reason := ""
	l.mu.Lock()
	switch {
	case l.current != t:
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		l.current, reason = l.newTransport(), "timeout"
	case ctx.Err() == nil && l.pingLost:
		reason = "no-answer-to-ping"
	}
	if reason != "" {
		l.gaveUp, l.pingLost = true, false
	}
	l.mu.Unlock()
	if reason != "" {
		l.log.printf("relay-connection given-up reason=%s", reason)
	}
}

// linkBody watches the rest of an answer.
type linkBody struct {
	io.ReadCloser
	failed func()
}

func (b *linkBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.failed()
	}
	return n, err
}
