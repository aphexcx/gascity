package main

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/spf13/cobra"
)

type mailDeliveryState string

const (
	mailStatePending  mailDeliveryState = "pending"
	mailStateInFlight mailDeliveryState = "in_flight"
	mailStateAcked    mailDeliveryState = "acked"
	mailStateOverdue  mailDeliveryState = "overdue"
	mailStateReturned mailDeliveryState = "returned"
)

type mailStatusResult struct {
	SchemaVersion  string            `json:"schema_version"`
	ID             string            `json:"id"`
	From           string            `json:"from"`
	To             string            `json:"to"`
	Notify         bool              `json:"notify"`
	State          mailDeliveryState `json:"state"`
	Detail         string            `json:"detail,omitempty"`
	ReaderSession  string            `json:"reader_session,omitempty"`
	ReaderTicket   string            `json:"reader_ticket,omitempty"`
	AckAt          string            `json:"ack_at,omitempty"`
	AckSession     string            `json:"ack_session,omitempty"`
	AckIncarnation string            `json:"ack_incarnation,omitempty"`
	AckKind        string            `json:"ack_kind,omitempty"`
	ReturnedAt     string            `json:"returned_at,omitempty"`
	ReturnedReason string            `json:"returned_reason,omitempty"`
	ReturnedTo     string            `json:"returned_to,omitempty"`
	Attempts       []mailAttempt     `json:"attempts,omitempty"`
	AgeSeconds     int64             `json:"age_seconds"`
	Line           string            `json:"line"`
}

func newMailStatusCmd(stdout, stderr io.Writer) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "status <id>",
		Short: "Show delivery and acknowledgement status of a message",
		Long: `Show the current delivery state of a message bead (pending, in_flight,
acked, overdue, or returned) without mutating store state.

Read-only. Works whether [dispatch] confirm is enabled or absent.`,
		Example: `  gc mail status gc-42
  gc mail status gc-42 --json`,
		Args: cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			return exitForCode(cmdMailStatusWithJSON(args, jsonOut, stdout, stderr))
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON result")
	return cmd
}

func newMailSentCmd(stdout, stderr io.Writer) *cobra.Command {
	var unacked bool
	var from string
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "sent",
		Short: "List messages sent by the current identity and their delivery states",
		Long: `List messages sent by the current identity (or --from) with their
delivery and acknowledgement state. Use --unacked to show only messages still
waiting for acknowledgement. In an order's script the current identity is the
order, "order:<name>".

Read-only. Changes no store state.`,
		Example: `  gc mail sent --unacked
  gc mail sent --from mayor --unacked --json`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return exitForCode(cmdMailSentWithJSON(unacked, from, jsonOut, stdout, stderr))
		},
	}
	cmd.Flags().BoolVar(&unacked, "unacked", false, "show only messages waiting for acknowledgement")
	cmd.Flags().StringVar(&from, "from", "", "sender identity to filter by (default: current identity)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit JSON result")
	return cmd
}

func cmdMailStatusWithJSON(args []string, jsonOut bool, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gc mail status: missing message ID") //nolint:errcheck
		return 1
	}
	opts, cleanup, code := loadDispatchCLIOptions("gc mail status", false, stderr)
	if code != 0 {
		return code
	}
	defer cleanup()
	return runMailStatus(opts, args[0], jsonOut, stdout, stderr)
}

func runMailStatus(opts dispatchScanOptions, msgID string, jsonOut bool, stdout, stderr io.Writer) int {
	if opts.MailStore == nil {
		fmt.Fprintln(stderr, "gc mail status: mail store unavailable") //nolint:errcheck
		return 1
	}
	b, err := opts.MailStore.Get(msgID)
	if err != nil {
		fmt.Fprintf(stderr, "gc mail status: %v\n", err) //nolint:errcheck
		return 1
	}
	if b.Type != "message" {
		fmt.Fprintf(stderr, "gc mail status: %s is no mail (its type is %s)\n", b.ID, b.Type) //nolint:errcheck
		return 1
	}
	sessions, err := listMailStatusSessions(opts)
	if err != nil {
		fmt.Fprintf(stderr, "gc mail status: %v\n", err) //nolint:errcheck
		return 1
	}
	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	res := computeMailDeliveryStatus(b, sessions, opts.Cfg, opts.SessionIdleProbe, now)
	if jsonOut {
		if err := writeCLIJSONLine(stdout, res); err != nil {
			fmt.Fprintf(stderr, "gc mail status: %v\n", err) //nolint:errcheck
			return 1
		}
		return 0
	}
	fmt.Fprintln(stdout, res.Line) //nolint:errcheck
	return 0
}

// listMailStatusSessions reads the sessions a mail's delivery state is judged by.
// Without them an acknowledged mail would read as overdue, so a failure ends the
// command.
func listMailStatusSessions(opts dispatchScanOptions) ([]sessionpkg.Info, error) {
	if opts.SessionStore == nil {
		return nil, nil
	}
	sessions, err := sessionFrontDoor(opts.SessionStore).List("all", "")
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}
	return sessions, nil
}

func cmdMailSentWithJSON(unacked bool, from string, jsonOut bool, stdout, stderr io.Writer) int {
	opts, cleanup, code := loadDispatchCLIOptions("gc mail sent", false, stderr)
	if code != 0 {
		return code
	}
	defer cleanup()
	return runMailSent(opts, unacked, from, jsonOut, stdout, stderr)
}

func runMailSent(opts dispatchScanOptions, unacked bool, from string, jsonOut bool, stdout, stderr io.Writer) int {
	if opts.MailStore == nil {
		fmt.Fprintln(stderr, "gc mail sent: mail store unavailable") //nolint:errcheck
		return 1
	}
	sessions, err := listMailStatusSessions(opts)
	if err != nil {
		fmt.Fprintf(stderr, "gc mail sent: %v\n", err) //nolint:errcheck
		return 1
	}
	senderAddrs := resolveSentSenderFilter(opts, from, stderr)

	// Mail is stored in the ephemeral tier, which a query has to name: only the
	// city's own store widens one that does not.
	msgs, err := opts.MailStore.List(beads.ListQuery{
		Type:          "message",
		IncludeClosed: !unacked,
		TierMode:      beads.TierBoth,
	})
	if err != nil {
		fmt.Fprintf(stderr, "gc mail sent: listing messages: %v\n", err) //nolint:errcheck
		return 1
	}
	sort.Slice(msgs, func(i, j int) bool {
		if !msgs[i].CreatedAt.Equal(msgs[j].CreatedAt) {
			return msgs[i].CreatedAt.Before(msgs[j].CreatedAt)
		}
		return msgs[i].ID < msgs[j].ID
	})

	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var results []mailStatusResult
	for _, m := range msgs {
		if !mailMatchesSenderFilter(m, senderAddrs) {
			continue
		}
		res := computeMailDeliveryStatus(m, sessions, opts.Cfg, opts.SessionIdleProbe, now)
		if unacked {
			if res.State == mailStateAcked || res.State == mailStateReturned {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(m.Status), "closed") {
				continue
			}
		}
		results = append(results, res)
	}

	if jsonOut {
		payload := struct {
			SchemaVersion string             `json:"schema_version"`
			Messages      []mailStatusResult `json:"messages"`
		}{
			SchemaVersion: "1",
			Messages:      results,
		}
		if payload.Messages == nil {
			payload.Messages = []mailStatusResult{}
		}
		if err := writeCLIJSONLine(stdout, payload); err != nil {
			fmt.Fprintf(stderr, "gc mail sent: %v\n", err) //nolint:errcheck
			return 1
		}
		return 0
	}
	if len(results) == 0 {
		fmt.Fprintln(stdout, "No matching messages") //nolint:errcheck
		return 0
	}
	for _, res := range results {
		fmt.Fprintln(stdout, res.Line) //nolint:errcheck
	}
	return 0
}

// resolveSentSenderFilter returns the addresses whose mail `gc mail sent` lists:
// those of explicitFrom, else the name an unaddressed `gc mail send` would send
// as here, which inside an exec order is the order's.
func resolveSentSenderFilter(opts dispatchScanOptions, explicitFrom string, stderr io.Writer) map[string]bool {
	filter := make(map[string]bool)
	add := func(s string) {
		s = normalizeNamedSessionTarget(s)
		if s != "" {
			filter[s] = true
		}
	}
	if strings.TrimSpace(explicitFrom) != "" {
		add(explicitFrom)
		if opts.SessionStore != nil {
			if info, ok := resolveSessionInfoForMailTarget(opts.SessionStore, explicitFrom); ok {
				add(info.ID)
				for _, addr := range sessionpkg.MailboxAddressesFromInfo(info) {
					add(addr)
				}
			}
		}
		return filter
	}
	if order := orderMailSender(opts.CityPath, opts.Cfg, stderr); order != "" {
		add(order)
		return filter
	}
	if opts.SessionStore != nil {
		if caller, ok := resolveCallerSessionForMail(opts.CityPath, opts.Cfg, opts.SessionStore); ok {
			add(caller.ID)
			for _, addr := range sessionpkg.MailboxAddressesFromInfo(caller) {
				add(addr)
			}
		}
	}
	for _, c := range defaultMailIdentityCandidates() {
		add(c)
	}
	return filter
}

func mailMatchesSenderFilter(b beads.Bead, filter map[string]bool) bool {
	if len(filter) == 0 {
		return true
	}
	if filter[normalizeNamedSessionTarget(b.From)] {
		return true
	}
	if ss := strings.TrimSpace(b.Metadata[mailSenderSessionMetadataKey]); ss != "" && filter[normalizeNamedSessionTarget(ss)] {
		return true
	}
	return false
}

// computeMailDeliveryStatus derives the canonical delivery state (pending,
// in_flight, acked, overdue, returned) and human-readable status line for a
// message bead. Read-only.
func computeMailDeliveryStatus(
	b beads.Bead,
	sessions []sessionpkg.Info,
	cfg *config.City,
	idleProbe func(sessionpkg.Info) (bool, bool),
	now time.Time,
) mailStatusResult {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	claimBound := config.DefaultDispatchClaimBound
	queueBound := config.DefaultDispatchQueueBound
	if cfg != nil {
		claimBound = cfg.Dispatch.ClaimBoundDuration()
		queueBound = cfg.Dispatch.QueueBoundDuration()
	}

	sentAt := mailSentTime(b)
	ageSeconds := dispatchAgeSeconds(now, sentAt)
	age := time.Duration(ageSeconds) * time.Second

	readerKey := strings.TrimSpace(b.Metadata[mailReaderSessionMetadataKey])
	if readerKey == "" {
		readerKey = strings.TrimSpace(b.Assignee)
	}
	readerSess, readerFound := findDispatchSession(sessions, readerKey)

	attempts := parseMailAttempts(b.Metadata[mailAttemptsMetadataKey])
	res := mailStatusResult{
		SchemaVersion:  "1",
		ID:             b.ID,
		From:           b.From,
		To:             b.Assignee,
		Notify:         strings.TrimSpace(b.Metadata[mailNotifyMetadataKey]) == "true",
		ReaderSession:  strings.TrimSpace(b.Metadata[mailReaderSessionMetadataKey]),
		ReaderTicket:   strings.TrimSpace(b.Metadata[mailReaderTicketMetadataKey]),
		AckAt:          strings.TrimSpace(b.Metadata[mailAckAtMetadataKey]),
		AckSession:     strings.TrimSpace(b.Metadata[mailAckSessionMetadataKey]),
		AckIncarnation: strings.TrimSpace(b.Metadata[mailAckIncarnationMetadataKey]),
		AckKind:        strings.TrimSpace(b.Metadata[mailAckKindMetadataKey]),
		ReturnedAt:     strings.TrimSpace(b.Metadata[mailReturnedAtMetadataKey]),
		ReturnedReason: strings.TrimSpace(b.Metadata[mailReturnedReasonMetadataKey]),
		ReturnedTo:     strings.TrimSpace(b.Metadata[mailReturnedToMetadataKey]),
		Attempts:       attempts,
		AgeSeconds:     ageSeconds,
	}

	// 1. Returned (highest precedence: mail went back or was forwarded & archived).
	if res.ReturnedAt != "" {
		res.State = mailStateReturned
		reason := res.ReturnedReason
		if reason == "" {
			reason = "reader_ended"
		}
		res.Detail = reason
		if res.ReturnedTo != "" {
			res.Line = fmt.Sprintf("%s to %s: returned %s (%s -> %s)", b.ID, b.Assignee, res.ReturnedAt, reason, res.ReturnedTo)
		} else {
			res.Line = fmt.Sprintf("%s to %s: returned %s (%s)", b.ID, b.Assignee, res.ReturnedAt, reason)
		}
		return res
	}

	// 2. Acked: either final "read", or shown to the reader's live matching
	// incarnation. A read that left only its mark comes first: an acknowledgement
	// beside it is an earlier one, of the mail being shown.
	if mailIsRead(b) && !mailIsAckedRead(b) {
		res.State = mailStateAcked
		res.Detail = "read; no acknowledgement was recorded"
		res.Line = fmt.Sprintf("%s to %s: acked (%s)", b.ID, b.Assignee, res.Detail)
		return res
	}
	if mailIsCurrentlyAcked(b, readerSess, readerFound) {
		res.State = mailStateAcked
		ackBy := res.AckSession
		if ackBy == "" {
			ackBy = b.Assignee
		}
		switch res.AckKind {
		case mailAckKindRead:
			res.Detail = "read"
			res.Line = fmt.Sprintf("%s to %s: acked %s by %s (read)", b.ID, b.Assignee, res.AckAt, ackBy)
		case mailAckKindRenderedTranscript:
			res.Detail = fmt.Sprintf("shown in its prompt, incarnation %s, not read", res.AckIncarnation)
			res.Line = fmt.Sprintf("%s to %s: acked %s by %s (%s)", b.ID, b.Assignee, res.AckAt, ackBy, res.Detail)
		default:
			res.Detail = fmt.Sprintf("shown to incarnation %s, not read", res.AckIncarnation)
			res.Line = fmt.Sprintf("%s to %s: acked %s by %s (%s)", b.ID, b.Assignee, res.AckAt, ackBy, res.Detail)
		}
		return res
	}

	// A person's mail waits until the person reads it. No turn brings that on, so
	// no bound applies.
	if isPersonMailAddress(b.Assignee) {
		res.State = mailStatePending
		res.Detail = "waiting for a person to read it"
		res.Line = fmt.Sprintf("%s to %s: pending (%s)", b.ID, b.Assignee, res.Detail)
		return res
	}

	// 3. Overdue: past bound without current ack. A live Claude session observed
	// in a turn gets queue_bound (30m); everyone else gets claim_bound (3m).
	inClaudeTurn := false
	if readerFound && dispatchSessionIsLive(readerSess) && dispatchSessionIsClaude(readerSess, cfg) && idleProbe != nil {
		if idle, known := idleProbe(readerSess); known && !idle {
			inClaudeTurn = true
		}
	}
	bound := claimBound
	if inClaudeTurn {
		bound = queueBound
	}
	if age >= bound {
		res.State = mailStateOverdue
		switch {
		case inClaudeTurn:
			res.Detail = fmt.Sprintf("in turn past %ds", int64(bound.Seconds()))
		case !readerFound || !dispatchSessionIsLive(readerSess):
			res.Detail = "reader_not_live"
		default:
			res.Detail = fmt.Sprintf("unacked for %ds", ageSeconds)
		}
		res.Line = fmt.Sprintf("%s to %s: overdue (%s)", b.ID, b.Assignee, res.Detail)
		return res
	}

	// 4. In-flight: a reminder/paste attempt was recorded, or a prior incarnation
	// saw the mail before handing off/restarting with it still unread. A turn that
	// could not be requested delivered nothing.
	made := slices.DeleteFunc(slices.Clone(attempts), func(a mailAttempt) bool { return a.How == mailAttemptNotifyFailed })
	if len(made) > 0 || res.AckAt != "" {
		res.State = mailStateInFlight
		switch {
		case res.AckAt != "" && res.AckIncarnation != "":
			res.Detail = fmt.Sprintf("previously shown to incarnation %s; awaiting current incarnation", res.AckIncarnation)
		case len(made) > 0:
			last := made[len(made)-1]
			res.Detail = fmt.Sprintf("last %s at %s", last.How, last.At)
		default:
			res.Detail = "previously shown at " + res.AckAt
		}
		res.Line = fmt.Sprintf("%s to %s: in_flight (%s)", b.ID, b.Assignee, res.Detail)
		return res
	}

	// 5. Pending: stored, waiting for wake or first reminder.
	res.State = mailStatePending
	switch {
	case readerFound && !dispatchSessionIsLive(readerSess):
		res.Detail = fmt.Sprintf("session %s is %s", readerSess.ID, readerSess.State)
	case len(attempts) > 0:
		res.Detail = "stored; no turn could be requested at " + attempts[len(attempts)-1].At
	default:
		res.Detail = "stored"
	}
	res.Line = fmt.Sprintf("%s to %s: pending (%s)", b.ID, b.Assignee, res.Detail)
	return res
}
