//go:build unix

package agent

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A named pipe is not a regular file: the send refuses it before it opens
// it, so a pipe with no writer cannot hang the send.
func TestSendRefusesAPipeAsAFile(t *testing.T) {
	hub, _ := pair(t)
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := refusedSend(t, hub, bodySentinel, []string{pipe}); !strings.Contains(err.Error(), "is not a regular file") {
		t.Fatalf("refusal %q", err)
	}
}
