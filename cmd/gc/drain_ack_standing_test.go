package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
)

const (
	ackSessionName = "test-city--frontend--worker"
	ackOwnToken    = "tok-of-this-process"
)

// ackCommand runs doRuntimeDrainAck inside a pane, against a real city store
// whose row holds rowToken and a running session that holds paneToken.
type ackCommand struct {
	sp                *runtime.Fake
	sessionID         string
	released, poked   int
	stdout, stderrOut string
	code              int
}

func runAckCommand(t *testing.T, rowToken, paneToken, caller, ownToken string, jsonOutput bool) *ackCommand {
	t.Helper()
	cityPath, sessionID := writeE2b2ProviderFailureCity(t)
	store, err := openScopeLocalFileStore(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadata(sessionID, "instance_token", rowToken); err != nil {
		t.Fatal(err)
	}
	cmd := &ackCommand{sp: runtime.NewFake(), sessionID: sessionID}
	if paneToken != "" {
		mustSetMeta(t, cmd.sp, ackSessionName, "GC_INSTANCE_TOKEN", paneToken)
	}
	t.Setenv("GC_TMUX_SESSION", caller)
	t.Setenv("GC_SESSION_ID", sessionID)
	t.Setenv("GC_INSTANCE_TOKEN", ownToken)
	oldRelease, oldPoke := drainAckReleaseHeldClaims, drainAckPokeController
	t.Cleanup(func() { drainAckReleaseHeldClaims, drainAckPokeController = oldRelease, oldPoke })
	drainAckReleaseHeldClaims = func(string, string, io.Writer) { cmd.released++ }
	drainAckPokeController = func(string) error { cmd.poked++; return nil }

	var stdout, stderr bytes.Buffer
	cmd.code = doRuntimeDrainAck(newDrainOps(cmd.sp), cityPath, "worker", ackSessionName, jsonOutput, &stdout, &stderr)
	cmd.stdout, cmd.stderrOut = stdout.String(), stderr.String()
	return cmd
}

func (c *ackCommand) ackOnPane(t *testing.T) string {
	t.Helper()
	ack, err := c.sp.GetMeta(ackSessionName, "GC_DRAIN_ACK")
	if err != nil {
		t.Fatal(err)
	}
	return ack
}

func TestDrainAckAnswersAcknowledgedOnlyWhenItCanCount(t *testing.T) {
	for _, tc := range []struct {
		name, row, pane, caller, own string
		counts                       bool
	}{
		{name: "all three agree", row: ackOwnToken, pane: ackOwnToken, own: ackOwnToken, counts: true},
		{name: "the row holds another token", row: "tok-of-a-later-wake", pane: ackOwnToken, own: ackOwnToken},
		{name: "the caller's environment lost its token", row: "tok-of-a-later-wake", pane: ackOwnToken, own: ""},
		{name: "the row holds none", row: "", pane: ackOwnToken, own: ackOwnToken, counts: true},
		{name: "the pane holds none", row: ackOwnToken, pane: "", own: ackOwnToken, counts: true},
		{name: "asked for by another session", row: "tok-of-the-target", pane: "tok-of-the-target", caller: "another-session", own: ackOwnToken, counts: true},
		{name: "asked for by another session, and the row holds another token", row: "tok-of-a-later-wake", pane: "tok-of-the-target", caller: "another-session", own: ackOwnToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runAckCommand(t, tc.row, tc.pane, firstNonEmpty(tc.caller, ackSessionName), tc.own, false)

			// The agent did acknowledge: that is recorded either way.
			if got.ackOnPane(t) != "1" || got.released != 1 || got.poked != 1 {
				t.Errorf("ack = %q, releases = %d, pokes = %d; want it recorded, 1 and 1", got.ackOnPane(t), got.released, got.poked)
			}
			if tc.counts {
				if got.code != 0 || !strings.Contains(got.stdout, "Drain acknowledged") || got.stderrOut != "" {
					t.Errorf("code = %d, stdout = %q, stderr = %q; want it acknowledged", got.code, got.stdout, got.stderrOut)
				}
				return
			}
			if got.code == 0 || got.stdout != "" {
				t.Errorf("code = %d, stdout = %q; want a refusal", got.code, got.stdout)
			}
			if !strings.Contains(got.stderrOut, got.sessionID) || !strings.Contains(got.stderrOut, "different instance tokens") {
				t.Errorf("stderr = %q; want the session's id and the reason", got.stderrOut)
			}
			for _, token := range []string{tc.row, tc.pane} {
				if strings.Contains(got.stderrOut, token) {
					t.Errorf("stderr carries the token %q", token)
				}
			}
		})
	}
}

// A process that outlived its session's restart acknowledges for a session that
// is no longer its own. Nothing of the running session is touched.
func TestDrainAckOfAnEarlierStartTouchesNothing(t *testing.T) {
	got := runAckCommand(t, "tok-of-the-new-start", "tok-of-the-new-start", ackSessionName, ackOwnToken, false)

	if got.code == 0 || !strings.Contains(got.stderrOut, "earlier start of session "+got.sessionID) {
		t.Errorf("code = %d, stderr = %q; want a refusal that names the session", got.code, got.stderrOut)
	}
	if got.ackOnPane(t) != "" || got.released != 0 || got.poked != 0 {
		t.Errorf("ack = %q, releases = %d, pokes = %d; want the running session untouched", got.ackOnPane(t), got.released, got.poked)
	}
}

func TestDrainAckRefusalIsStructuredForJSON(t *testing.T) {
	got := runAckCommand(t, "tok-of-a-later-wake", ackOwnToken, ackSessionName, ackOwnToken, true)

	var output cliJSONErrorOutput
	if err := json.Unmarshal([]byte(got.stdout), &output); err != nil {
		t.Fatalf("stdout is no JSON failure: %v; %q", err, got.stdout)
	}
	if got.code != 1 || output.OK || output.Error.Code != "drain_ack_cannot_count" || !strings.Contains(output.Error.Message, got.sessionID) {
		t.Errorf("code = %d, output = %+v", got.code, output)
	}
}
