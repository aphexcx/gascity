package dashboardproxy

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"syscall"
)

// listen is net.Listen; tests replace it.
var listen = net.Listen

// bindAttempts bounds how many ports are tried before giving up when the
// port the system picks on 127.0.0.1 is taken on ::1.
const bindAttempts = 16

// listenLoopbackPair listens on a port the system picks on 127.0.0.1 and on
// the same port on ::1, and on no other address. Browsers resolve a .localhost
// name to both and may try ::1 first, so the run holds both or does not start.
// When ::1 has that port taken it gives the port back and picks again. Any
// other error binding ::1 gives 127.0.0.1 back and fails; when the error means
// this machine has no IPv6 loopback, the failure says so.
func listenLoopbackPair() ([]net.Listener, error) {
	for attempt := 0; attempt < bindAttempts; attempt++ {
		v4, err := listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("listening on 127.0.0.1: %w", err)
		}
		port := v4.Addr().(*net.TCPAddr).Port
		v6, err := listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
		if err == nil {
			return []net.Listener{v4, v6}, nil
		}
		_ = v4.Close()
		switch {
		case addrInUse(err):
			continue
		case noIPv6Loopback(err):
			return nil, fmt.Errorf("the dashboard needs both loopback addresses, 127.0.0.1 and ::1, and this machine has no IPv6 loopback (%w)", err)
		default:
			return nil, fmt.Errorf("listening on ::1: %w", err)
		}
	}
	return nil, fmt.Errorf("no port was free on both 127.0.0.1 and ::1 after %d tries", bindAttempts)
}

// addrInUse reports whether err says the address and port are taken.
func addrInUse(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE)
}

// noIPv6Loopback reports whether err, from binding ::1, says this machine has
// no IPv6 loopback at all: the kernel has no IPv6 (EAFNOSUPPORT, from the
// socket call, on linux booted with ipv6.disable=1) or ::1 is on no interface
// (EADDRNOTAVAIL, from bind, on linux with disable_ipv6 set on lo and on darwin
// with ::1 removed from lo0).
func noIPv6Loopback(err error) bool {
	return errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EADDRNOTAVAIL)
}
