package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/worker"
	"github.com/spf13/cobra"
)

func newSessionHoldCmd(stdout, stderr io.Writer) *cobra.Command {
	var reason string
	var release bool
	cmd := &cobra.Command{
		Use:   "hold <id-or-alias> [--reason text | --release]",
		Short: "Hold, inspect, or replay a session's incoming deliveries",
		Long: `With --reason, keep nudges, routed orders and incoming chat in the
durable queue without waking or suspending the session. With no flag, show
the reason, start time and pending count. Repeating --reason keeps the queue.

--release waits for an idle session and an answered summary turn, then sends
one message at a time in arrival order, waiting for idle between turns.
The 50-turn limit includes the summary. It lists older (over 48h), superseded
and excess items by source and count. Their payloads stay in the queue record.
On failure the remaining messages stay held. Arrivals during replay wait for
the next --release. Releasing an unheld session has no effect.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeSessionIDs,
		RunE: func(cmd *cobra.Command, args []string) error {
			target, info, err := resolveNudgeTargetAndSession(args[0], stderr)
			if err == nil {
				switch {
				case release:
					err = releaseSessionHold(cmd.Context(), target)
				case cmd.Flags().Changed("reason"):
					paths := worker.MergeSearchPaths(target.cfg.Daemon.ObservePaths)
					cutoff, readErr := worker.HoldRecoveryCutoff(info, paths)
					if readErr != nil {
						fmt.Fprintf(stderr, "gc session hold: transcript unavailable, skipping recovery: %v\n", readErr) //nolint:errcheck
					}
					err = nudgequeue.SetSessionHoldWithRecovery(target.cityPath, target.sessionID, reason, time.Now(), cutoff)
				}
			}
			if err == nil {
				var state nudgequeue.State
				state, err = nudgequeue.LoadState(target.cityPath)
				if err == nil {
					_, err = fmt.Fprintf(stdout, "%s: %s\n", target.sessionID, holdDescription(state.SessionHolds[target.sessionID]))
				}
			}
			if err != nil {
				fmt.Fprintf(stderr, "gc session hold: %v\n", err) //nolint:errcheck
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Set a delivery hold with this reason")
	cmd.Flags().BoolVar(&release, "release", false, "Replay the held snapshot and resume live delivery if empty")
	cmd.MarkFlagsMutuallyExclusive("reason", "release")
	return cmd
}

func holdDescription(h *nudgequeue.SessionHold) string {
	if h == nil {
		return "not held"
	}
	return fmt.Sprintf("held since %s (%d pending) %q", h.Since.Format(time.RFC3339), len(h.Pending), h.Reason)
}

func withSessionHoldReason(reason, hold string) string {
	if hold == "" {
		return reason
	}
	if reason == "" || reason == "-" {
		return hold
	}
	return reason + ", " + hold
}

func sessionHoldReasons(cityPath string, stderr io.Writer) map[string]string {
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc session list: delivery holds unavailable: %v\n", err) //nolint:errcheck
		return nil
	}
	reasons := make(map[string]string, len(state.SessionHolds))
	for id, h := range state.SessionHolds {
		reasons[id] = holdDescription(h)
	}
	return reasons
}

func releaseSessionHold(ctx context.Context, target nudgeTarget) error {
	sp, err := newSessionProvider()
	if err != nil {
		return err
	}
	waiter, ok := sp.(runtime.IdleWaitProvider)
	if !ok {
		return errors.New("runtime cannot verify an idle boundary")
	}
	store, err := openNudgeBeadStoreErr(target.cityPath)
	if err != nil {
		return err
	}
	sessions := cliSessionStore(store.Store, target.cfg, target.cityPath)
	handle, err := workerHandleForSessionWithConfig(target.cityPath, sessions, sp, target.cfg, target.sessionID)
	if err != nil {
		return err
	}
	if err := holdWaitingRoomLines(target); err != nil {
		return err
	}
	return nudgequeue.ReleaseSessionHold(target.cityPath, target.sessionID, time.Now(), func(turn nudgequeue.ReplayTurn) error {
		err := sendHoldTurn(ctx, target.sessionName, waiter, handle, turn)
		if err == nil && turn.Header {
			// A hook or the sweep that had a line in its hands at the first look can
			// have given it back since.
			err = holdWaitingRoomLines(target)
		}
		return err
	})
}

// holdWaitingRoomLines gives the session's hold the room lines that still wait for a
// tool hook. A release gives them in their place: they were sent before the hold.
func holdWaitingRoomLines(target nudgeTarget) error {
	held, err := nudgequeue.SessionHeld(target.cityPath, target.sessionID)
	if err != nil || !held {
		return err
	}
	waiting := toolContextHook{city: target.cityPath, id: target.sessionID, lockBy: time.Now().Add(nudgequeue.DefaultLockWait)}
	if err := waiting.holdRoomLines(); err != nil && !errors.Is(err, errToolHookReleased) {
		return fmt.Errorf("moving waiting lines into the hold: %w", err)
	}
	return nil
}

func sendHoldTurn(ctx context.Context, name string, waiter runtime.IdleWaitProvider, handle worker.Handle, turn nudgequeue.ReplayTurn) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := waiter.WaitForIdle(ctx, name, time.Minute); err != nil {
		return fmt.Errorf("waiting to replay: %w", err)
	}
	marker := "[session release " + turn.ID + "]"
	if turn.Header {
		turn.Message += " Reply briefly to confirm receipt. " + marker
	}
	result, err := handle.Nudge(ctx, worker.NudgeRequest{
		Text: turn.Message, DeliveryID: turn.ID, Wake: worker.NudgeWakeLiveOnly, Source: "session-hold",
	})
	landed := result.Landed() && !result.Queued && (result.Bytes == 0 || result.Bytes >= len(turn.Message))
	turnError := func(err error) error {
		if landed && !turn.Header {
			return fmt.Errorf("%w: %w", nudgequeue.ErrReplayLanded, err)
		}
		return err
	}
	if err != nil {
		return turnError(fmt.Errorf("sending replay turn: %w", err))
	}
	if err := result.UnconfirmedSubmitError(name); err != nil {
		return turnError(err)
	}
	if !landed {
		return errors.New("replay turn was not fully delivered")
	}
	if err := waiter.WaitForIdle(ctx, name, 10*time.Minute); err != nil {
		return turnError(fmt.Errorf("waiting for replay turn to finish: %w", err))
	}
	if turn.Header {
		transcript, err := handle.Transcript(ctx, worker.TranscriptRequest{})
		if err != nil {
			return fmt.Errorf("checking release header answer: %w", err)
		}
		if transcript == nil || !transcript.Session.AnsweredPrompt(marker) {
			return errors.New("release header was not answered, session remains held")
		}
	}
	return nil
}
