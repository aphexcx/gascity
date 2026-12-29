//go:build integration && unix

package extmsg

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/gastownhall/gascity/internal/testutil"
)

func TestInboundReceiptAfterProcessDeath(t *testing.T) {
	for _, stage := range []string{"admitted", "routed", "waiting", "held-and-waiting"} {
		t.Run(stage, func(t *testing.T) {
			root := t.TempDir()
			run := func(action, id string) ([]byte, error) {
				ctx, cancel := context.WithTimeout(t.Context(), testutil.ExecRaceTimeout)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInboundReceiptProcess$", "--", root, stage, action, id)
				out, err := cmd.CombinedOutput()
				if ctx.Err() != nil {
					t.Fatalf("%s child: %v: %s", action, ctx.Err(), out)
				}
				return out, err
			}

			out, err := run("admit", "")
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("want SIGKILL after %s, got %v: %s", stage, err, out)
			}
			id := strings.TrimSpace(string(out))
			if id == "" {
				t.Fatal("child died before publishing the receipt id")
			}
			// Start the reader only after the writer has died and been reaped.
			if out, err := run("read", id); err != nil {
				t.Fatalf("restart: %v: %s", err, out)
			}
		})
	}
}

func TestInboundReceiptProcess(t *testing.T) {
	if flag.NArg() != 4 {
		t.Skip("subprocess helper")
	}
	root, stage, action, id := flag.Arg(0), flag.Arg(1), flag.Arg(2), flag.Arg(3)
	store := NewInboundReceiptStore()
	msg := ExternalInboundMessage{Conversation: testConversationRef(), ProviderMessageID: "restart"}
	if action == "admit" {
		st, turn, err := store.Admit(root, "city", msg, nil)
		if err != nil || turn == nil || st.ReceiptID == "" {
			t.Fatalf("admit: %+v, %v", st, err)
		}
		if stage != "admitted" {
			ids := []string{"s1"}
			if stage == "held-and-waiting" {
				ids = append(ids, "s2")
			}
			if err := turn.Route(ids); err != nil {
				t.Fatal(err)
			}
		}
		if stage == "waiting" || stage == "held-and-waiting" {
			if err := turn.Refused("s1"); err != nil {
				t.Fatal(err)
			}
		}
		if stage == "held-and-waiting" {
			if err := turn.Settle(InboundDeliveryMember{SessionID: "s2", Status: InboundDeliveryHeld}); err != nil {
				t.Fatal(err)
			}
		}
		fmt.Println(st.ReceiptID)
		if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		select {} // Wait for signal delivery under the parent's watchdog.
	}

	key := InboundMessageKey(msg.Conversation, msg.ProviderMessageID)
	byID, err := store.ReadReceipt(root, "city", "", id)
	if err != nil {
		t.Fatal(err)
	}
	byKey, err := store.ReadReceipt(root, "city", key, "")
	if err != nil {
		t.Fatal(err)
	}
	if byID.State != InboundReceiptUnknown || byKey.State != InboundReceiptUnknown || byID.ReceiptID != id || byKey.ReceiptID != id {
		t.Fatalf("want unknown with id %q, got by id %s (%q), by key %s (%q)", id, byID.State, byID.ReceiptID, byKey.State, byKey.ReceiptID)
	}
	// The sender posts again. Only a line that a pane may have is refused.
	_, turn, err := store.Admit(root, "city", msg, nil)
	if err != nil || (turn != nil) != (stage != "routed") {
		t.Fatalf("second post of a line that was %s: taken = %t, %v", stage, turn != nil, err)
	}
	if turn != nil {
		turn.Finish()
	}
}
