//go:build !((linux && !android) || (darwin && !ios))

package apisocket

import (
	"fmt"
	"net"
	"runtime"
)

// Listen reports that this platform has no owner-only API socket.
func Listen(folder string, _ func(error)) (net.Listener, string, error) {
	return nil, "", fmt.Errorf("gc API socket for %s: not supported on %s", folder, runtime.GOOS)
}

func checkFolder(dir string, _ bool) error {
	return fmt.Errorf("%w: %s: owner checks are not supported on %s", ErrUnsafeFolder, dir, runtime.GOOS)
}
