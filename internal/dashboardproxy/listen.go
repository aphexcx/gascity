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
// name to both and may try ::1 first, so the run holds both. When ::1 has that
// port taken it gives the port back and picks again. When ::1 cannot be bound
// for any other reason it serves 127.0.0.1 alone and returns a one-line notice
// saying so.
func listenLoopbackPair() (lns []net.Listener, notice string, err error) {
	for attempt := 0; attempt < bindAttempts; attempt++ {
		v4, err := listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, "", fmt.Errorf("listening on 127.0.0.1: %w", err)
		}
		port := v4.Addr().(*net.TCPAddr).Port
		v6, err := listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
		if err == nil {
			return []net.Listener{v4, v6}, "", nil
		}
		if addrInUse(err) {
			_ = v4.Close()
			continue
		}
		return []net.Listener{v4}, fmt.Sprintf("gc dashboard: serving on 127.0.0.1 alone; ::1 could not be bound: %v", err), nil
	}
	return nil, "", fmt.Errorf("no port was free on both 127.0.0.1 and ::1 after %d tries", bindAttempts)
}

// addrInUse reports whether err says the address and port are taken.
func addrInUse(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE)
}
