package main

// The token fence refuses to stop a runtime that holds another instance token
// than the session's row: the row's session may have been replaced, and an old
// drain must not end the new one. For the row that asked for the stop there is
// then no way out. Every pass asks again and is refused again, and a reminder to
// the agent changes nothing, since no acknowledgement can count.
//
// So a fenced drain is reported to a person instead: one log line for each
// change of the two tokens, and one mail to the city's recipient ([session]
// park_alert_to). What was reported is kept on the row, so a controller restart
// does not report it again.

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

const (
	// drainFencedKey names the pair of tokens the log line was written for.
	drainFencedKey = "drain_fenced"
	// drainFencedToldKey names the pair of tokens the mail was sent for.
	drainFencedToldKey = "drain_fenced_told"
	// drainFencedTriedAtKey is when the mail was last tried.
	drainFencedTriedAtKey = "drain_fenced_tried_at"
	// drainFencedMailRetry paces the tries of a mail that could not be sent.
	drainFencedMailRetry = time.Hour
)

// cityAlert sends the controller's mail to the city's recipient. The zero value
// has nobody to send to.
type cityAlert struct {
	mail mail.Provider
	to   string
}

func (a cityAlert) reachable() bool { return a.mail != nil && strings.TrimSpace(a.to) != "" }

// send mails once per key: a try whose answer was lost finds the stored mail.
func (a cityAlert) send(subject, body, key string) error {
	to := strings.TrimSpace(a.to)
	if sender, ok := a.mail.(mail.DedupSender); ok {
		_, _, err := sender.SendDedupedIncludingArchived(workStartMailSender, to, subject, body, key)
		return err
	}
	_, err := a.mail.Send(workStartMailSender, to, subject, body)
	return err
}

// cityAlert is the alert road of the tick that built the policy.
func (p *workStartFailurePolicy) cityAlert() cityAlert {
	if p == nil {
		return cityAlert{}
	}
	return cityAlert{mail: p.mail, to: p.alertTo}
}

// runtimeHoldsOtherToken reports whether the runtime under name holds a
// different instance token than rowToken, and which. An unreadable or missing
// token on either side cannot be compared and is no difference, as in the stop
// fences.
func runtimeHoldsOtherToken(sp runtime.Provider, name, rowToken string) (string, bool) {
	rowToken = strings.TrimSpace(rowToken)
	if sp == nil || rowToken == "" {
		return "", false
	}
	live, err := sp.GetMeta(name, "GC_INSTANCE_TOKEN")
	live = strings.TrimSpace(live)
	if err != nil || live == "" || live == rowToken {
		return "", false
	}
	return live, true
}

// cancelDrainAckAtMinFloor keeps the floor's warm seat, as
// cancelSelfInitiatedDrainAckAtMinFloor does, and first reports a seat that no
// drain can end. Its acknowledgement is taken back here, so it never becomes
// stop-pending, where such a session is reported otherwise. While a start of the
// seat runs, the row's token can still change, so nothing is reported yet.
func cancelDrainAckAtMinFloor(
	infoByID map[string]sessionpkg.Info,
	cfg *config.City,
	dops drainOps,
	sp runtime.Provider,
	store beads.Store,
	dt *drainTracker,
	opts startExecutionOptions,
	clk clock.Clock,
	template, name, id string,
	stderr io.Writer,
) bool {
	if selfInitiatedDrainAckAtMinFloor(infoByID, cfg, dops, sp, dt, template, name, id) &&
		!opts.asyncTracker.startActiveSince(id, opts.rowsReadAt) {
		seat := infoByID[id]
		seat.DrainAt = "" // nobody asked this seat to drain; the row can date an earlier one
		drainStopFenced(sp, store, seat, name, opts.workStartFailures.cityAlert(), clk, stderr)
	}
	return cancelSelfInitiatedDrainAckAtMinFloor(infoByID, cfg, dops, sp, dt, template, name, id, stderr)
}

// drainStopFenced reports whether the token fence refuses every stop of this
// row, and reports such a row to the city once for each pair of tokens.
func drainStopFenced(sp runtime.Provider, store beads.Store, info sessionpkg.Info, name string, alert cityAlert, clk clock.Clock, stderr io.Writer) bool {
	live, fenced := runtimeHoldsOtherToken(sp, name, info.InstanceToken)
	if !fenced {
		return false
	}
	if stderr == nil {
		stderr = io.Discard
	}
	now := time.Now()
	if clk != nil {
		now = clk.Now()
	}
	if err := reportFencedDrain(sp, store, info, name, live, alert, now, stderr); err != nil {
		fmt.Fprintf(stderr, "session reconciler: reporting the fenced drain of %s: %v\n", name, err) //nolint:errcheck
	}
	return true
}

func reportFencedDrain(sp runtime.Provider, store beads.Store, info sessionpkg.Info, name, live string, alert cityAlert, now time.Time, stderr io.Writer) error {
	if store == nil || strings.TrimSpace(info.ID) == "" {
		return errors.New("the session has no row to keep the report on")
	}
	row, err := store.Get(info.ID)
	if err != nil {
		return fmt.Errorf("reading the row: %w", err)
	}
	pair := shortTokenDigest(info.InstanceToken) + "/" + shortTokenDigest(live)
	told := row.Metadata[drainFencedToldKey] == pair
	tried := parseRFC3339OrZero(row.Metadata[drainFencedTriedAtKey])
	if row.Metadata[drainFencedKey] != pair {
		// Kept before it is said: without the record every pass would say it.
		if err := store.SetMetadataBatch(info.ID, map[string]string{
			drainFencedKey: pair, drainFencedToldKey: "", drainFencedTriedAtKey: "",
		}); err != nil {
			return fmt.Errorf("recording it on the row: %w", err)
		}
		told, tried = false, time.Time{}
		nobody := ""
		if !alert.reachable() {
			nobody = " (nobody is told: [session] park_alert_to is unset or there is no mail provider)"
		}
		cause, advice := explainFencedDrain(sp, info, name, pair)
		fmt.Fprintf(stderr, "session reconciler: the drain of %s cannot end it: %s. %s%s\n", name, cause, advice, nobody) //nolint:errcheck
	}
	if told || !alert.reachable() || (!tried.IsZero() && now.Sub(tried) < drainFencedMailRetry) {
		return nil
	}
	if err := store.SetMetadataBatch(info.ID, map[string]string{drainFencedTriedAtKey: now.UTC().Format(time.RFC3339)}); err != nil {
		return fmt.Errorf("recording the mail's try on the row: %w", err)
	}
	cause, advice := explainFencedDrain(sp, info, name, pair)
	subject := fmt.Sprintf("Session %s cannot be ended by its drain", info.ID)
	body := fmt.Sprintf("The drain of session %s (%s) cannot end it: %s.\n\n"+
		"The controller stops a session only when both tokens agree, so that an old drain never ends a new session. "+
		"It asks nobody again and leaves this one running, with its place in the pool.\n\n"+
		"Acknowledged by an agent: %s\nDraining since: %s\n\n"+
		"%s\n",
		info.ID, name, cause,
		agentAcknowledgedWord(sp, name), firstNonEmpty(strings.TrimSpace(info.DrainAt), "not recorded"),
		advice)
	if err := alert.send(subject, body, "drain-fenced:"+info.ID+":"+pair); err != nil {
		return fmt.Errorf("mailing %q, not tried again for %s: %w", alert.to, drainFencedMailRetry, err)
	}
	if err := store.SetMetadataBatch(info.ID, map[string]string{drainFencedToldKey: pair}); err != nil {
		return fmt.Errorf("recording the sent mail on the row: %w", err)
	}
	return nil
}

// explainFencedDrain says what was read and what a person can do. The tokens are
// capabilities, so only digests leave the process. gc session close stops
// whatever runs under the session's name, so it is advised only when the runtime
// says whose it is, and never before the advice to look. Where the runtime names
// another session, that one's fate decides. The other one can be long gone: a
// pane the adoption barrier took in names the row it was launched for.
func explainFencedDrain(sp runtime.Provider, info sessionpkg.Info, name, pair string) (cause, advice string) {
	look := fmt.Sprintf("First look at what runs there (gc session peek %s). ", info.ID)
	differ := fmt.Sprintf("its row and its runtime hold different instance tokens (digests %s)", pair)
	owner, err := sp.GetMeta(name, "GC_SESSION_ID")
	owner = strings.TrimSpace(owner)
	switch {
	case err != nil || owner == "":
		return differ + ", and it is not known whose runtime it is",
			look + "Do not close this session by hand while that is not known: a close stops whatever runs under its name, and that can be another session."
	case owner != info.ID:
		return fmt.Sprintf("the runtime under its name names session %s as its own", owner),
			look + fmt.Sprintf("While session %s is open, do not close this one by hand: that would stop session %s. If it is closed or gone and the work here is done, end this one: gc session close %s", owner, owner, info.ID)
	default:
		return differ, look + fmt.Sprintf("If its work is done, end it: gc session close %s", info.ID)
	}
}

func agentAcknowledgedWord(sp runtime.Provider, name string) string {
	source, err := sp.GetMeta(name, reconcilerDrainAckSourceKey)
	switch {
	case err != nil:
		return "could not be read"
	case strings.TrimSpace(source) == drainAckSourceAgentValue:
		return "yes"
	default:
		return "no"
	}
}

func shortTokenDigest(token string) string {
	const digits = 12
	return drainAckInstanceTokenDigest(token)[:digits]
}
