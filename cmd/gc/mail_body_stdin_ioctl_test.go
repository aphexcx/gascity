//go:build linux || darwin

package main

import (
	"os"
	"syscall"
	"testing"
)

// socketpairStdin is the stdin a Node-hosted harness (libuv) gives a child: one
// end of a Unix socketpair. text, when non-empty, is already written; the
// other end stays open until cleanup, as the harness keeps it.
func socketpairStdin(t *testing.T, text string) *os.File {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	r := os.NewFile(uintptr(fds[0]), "stdin-socket")
	w := os.NewFile(uintptr(fds[1]), "harness-socket")
	t.Cleanup(func() {
		_ = w.Close()
		_ = r.Close()
	})
	if text != "" {
		if _, err := w.WriteString(text); err != nil {
			t.Fatalf("writing to socketpair: %v", err)
		}
	}
	return r
}

func TestMailStdinHoldsBytesOnSocketpair(t *testing.T) {
	for name, tc := range map[string]struct {
		text string
		want bool
	}{
		"socket holding a body": {text: mailStdinHeredocBody, want: true},
		"idle open socket":      {text: "", want: false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := mailStdinHoldsBytes(socketpairStdin(t, tc.text))
			if err != nil {
				t.Fatalf("mailStdinHoldsBytes: %v", err)
			}
			if got != tc.want {
				t.Fatalf("mailStdinHoldsBytes = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMailReplyRefusesBodyWaitingOnSocketpair(t *testing.T) {
	cityPath, originalID := setupMailStdinCity(t)

	run := runMailVerb(t, newMailReplyCmd, socketpairStdin(t, mailStdinHeredocBody), originalID)

	assertMailVerbRefused(t, run, "standard input", "-m -", "nothing sent")
	if replies := mailReplies(t, cityPath, originalID); len(replies) != 0 {
		t.Fatalf("stored %d replies, want none", len(replies))
	}
}
