//go:build !linux && !darwin

package main

import "os"

// mailPipeBytesBuffered reports no buffered bytes where gc is not released
// (it ships for linux and darwin): a pipe there is not inspected, so only a
// redirected file on stdin is caught. -m - reads either.
func mailPipeBytesBuffered(_ *os.File) (int, error) {
	return 0, nil
}
