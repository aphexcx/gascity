package api

import (
	"context"
	"net"
	"net/http"

	"github.com/gastownhall/gascity/internal/apisocket"
)

// localSocketPeerKey marks a request that arrived on the owner-only API
// socket (internal/apisocket). Its peer has no IP address, but the socket's
// folder and its account check admit only the server's own account, so where
// the API asks whether a caller is on this machine, a socket caller is.
type localSocketPeerKey struct{}

// markLocalSocketConn is the http.Server ConnContext hook that marks every
// connection accepted on a Unix socket.
func markLocalSocketConn(ctx context.Context, conn net.Conn) context.Context {
	if _, ok := conn.(*net.UnixConn); ok {
		return context.WithValue(ctx, localSocketPeerKey{}, true)
	}
	return ctx
}

// fromLocalSocket reports whether ctx belongs to a request that arrived on
// the owner-only API socket.
func fromLocalSocket(ctx context.Context) bool {
	marked, _ := ctx.Value(localSocketPeerKey{}).(bool)
	return marked
}

// requestFromLocalPeer reports whether r came from this machine: over the
// owner-only API socket, or from a loopback TCP address.
func requestFromLocalPeer(r *http.Request) bool {
	return fromLocalSocket(r.Context()) || isLoopbackRemoteAddr(r.RemoteAddr)
}

// requestRemoteAddrClass is the audit record's network class for r. A socket
// caller is on this machine, so it is recorded as loopback.
func requestRemoteAddrClass(r *http.Request) string {
	if fromLocalSocket(r.Context()) {
		return "loopback"
	}
	return remoteAddrClass(r.RemoteAddr)
}

// NewSocketClient creates a supervisor-scope API client that reaches the API
// through the owner-only Unix socket at socketPath.
func NewSocketClient(socketPath string) *Client {
	return newClientVia(apisocket.BaseURL, "", apisocket.Transport(socketPath))
}

// NewCityScopedSocketClient creates a per-city API client that reaches the
// API through the owner-only Unix socket at socketPath.
func NewCityScopedSocketClient(socketPath, cityName string) *Client {
	return newClientVia(apisocket.BaseURL, cityName, apisocket.Transport(socketPath))
}
