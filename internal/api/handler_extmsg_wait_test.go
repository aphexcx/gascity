package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// refusingProvider types nothing while refuse returns an error, as tmux does
// during a prompt's hooks and at a permission prompt.
type refusingProvider struct {
	*runtime.Fake
	mu     sync.Mutex
	refuse func() error
	tries  []time.Time
	typed  []string
}

func (p *refusingProvider) NudgeDelivered(_ string, content []runtime.ContentBlock) (runtime.NudgeDelivery, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tries = append(p.tries, time.Now())
	if err := p.refuse(); err != nil {
		return runtime.NudgeDelivery{}, err
	}
	text := runtime.FlattenText(content)
	p.typed = append(p.typed, text)
	return runtime.NudgeDelivery{Delivered: true, Bytes: len(text), Submit: runtime.NudgeSubmitConfirmed}, nil
}

// typedIDs names the messages in the order in which they were typed.
func (p *refusingProvider) typedIDs(ids ...string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, text := range p.typed {
		for _, id := range ids {
			if strings.Contains(text, "private body "+id) {
				out = append(out, id)
			}
		}
	}
	return out
}

func (p *refusingProvider) tried() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.tries)
}

// refuseFor refuses every try in the next d.
func refuseFor(d time.Duration, err error) func() error {
	until := time.Now().Add(d)
	return func() error {
		if time.Now().Before(until) {
			return err
		}
		return nil
	}
}

// about allows for SQLite, which sleeps a few milliseconds when two receipts
// are written at once.
func about(got, want time.Duration) bool { return got >= want && got < want+100*time.Millisecond }

func waitingInbound(t *testing.T, refuse func() error) (inboundFixture, *refusingProvider) {
	t.Helper()
	f := boundInbound(t)
	p := &refusingProvider{Fake: f.fs.sp, refuse: refuse}
	f.fs.sessionProvider = p
	return f, p
}

// storedMark says what the receipt on disk would tell a new process about the
// message: "unrouted" lets a second post through, "routed" does not.
func storedMark(t *testing.T, f inboundFixture) string {
	t.Helper()
	db, err := sql.Open("sqlite", citylayout.RuntimePath(f.fs.CityPath(), "extmsg", "inbound.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck // read-only
	var raw []byte
	if err := db.QueryRow("SELECT status FROM receipt").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var marks struct{ Unrouted, Routed string }
	if err := json.Unmarshal(raw, &marks); err != nil {
		t.Fatal(err)
	}
	switch {
	case marks.Unrouted != "" && marks.Routed == "":
		return "unrouted"
	case marks.Routed != "" && marks.Unrouted == "":
		return "routed"
	}
	return string(raw)
}

func undelivered(t *testing.T, f inboundFixture) []extmsg.InboundUndeliveredEventPayload {
	t.Helper()
	recorded, err := f.fs.eventProv.List(events.Filter{Type: events.ExtMsgInboundUndelivered})
	if err != nil {
		t.Fatal(err)
	}
	var out []extmsg.InboundUndeliveredEventPayload
	for _, event := range recorded {
		var payload extmsg.InboundUndeliveredEventPayload
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(event.Payload), "private body") || event.Subject != payload.TargetSession {
			t.Fatalf("event %+v: want the session as subject and never the text", event)
		}
		out = append(out, payload)
	}
	return out
}

func TestInboundLineWaitsWhileAPromptsHooksRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, p := waitingInbound(t, refuseFor(3*time.Second, fmt.Errorf("target: %w", runtime.ErrNudgePromptHookPhase)))
		first := f.post(t, "one")
		second := f.post(t, "two")
		for _, got := range []extmsg.InboundResult{first, second} {
			if got.Delivery.Status != extmsg.InboundDeliveryPending || got.Duplicate {
				t.Fatalf("a line that will still come was answered %+v", got.Delivery)
			}
		}
		// The sender tries again while the first line waits.
		again := f.post(t, "one")
		if !again.Duplicate || again.Delivery.Status != extmsg.InboundDeliveryPending || again.Delivery.ReceiptID != first.Delivery.ReceiptID {
			t.Fatalf("second post of a waiting line: %+v", again)
		}
		if st := f.read(t, "one"); st.State != extmsg.InboundReceiptPending || !slices.Equal(st.SessionIDs, []string{f.id}) {
			t.Fatalf("receipt of a waiting line: %+v", st)
		}
		f.srv.waitForBackground()
		if got := p.typedIDs("one", "two"); !slices.Equal(got, []string{"one", "two"}) {
			t.Fatalf("typed %v, want both lines once, in the order in which they came", got)
		}
		for _, id := range []string{"one", "two", "one"} {
			got := f.post(t, id)
			if !got.Duplicate || got.Delivery.Status != extmsg.InboundDeliveryDelivered {
				t.Fatalf("post of delivered %q: %+v", id, got.Delivery)
			}
		}
		f.srv.waitForBackground()
		if got := p.typedIDs("one", "two"); len(got) != 2 {
			t.Fatalf("typed %v after further posts, want nothing typed again", got)
		}
		if got := undelivered(t, f); len(got) != 0 {
			t.Fatalf("announced %+v for lines that arrived", got)
		}
	})
}

// The receipt on disk always says whether a pane may have the line, so that a
// line which only waited survives the end of gc, and no line is typed twice.
func TestInboundLineWaitingIsMarkedOnDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var f inboundFixture
		var p *refusingProvider
		var during []string
		f, p = waitingInbound(t, func() error {
			during = append(during, storedMark(t, f))
			if len(during) < 3 {
				return runtime.ErrNudgePromptHookPhase
			}
			return nil
		})
		f.post(t, "one") // answered after 250 ms, in the first pause
		if got := storedMark(t, f); got != "unrouted" {
			t.Fatalf("a waiting line is marked %q", got)
		}
		f.srv.waitForBackground()
		if !slices.Equal(during, []string{"routed", "routed", "routed"}) || len(p.typedIDs("one")) != 1 {
			t.Fatalf("marks at the tries %v, typed %v", during, p.typedIDs("one"))
		}
	})
}

// landedProvider pasted the line and then met a permission prompt.
type landedProvider struct {
	*runtime.Fake
	pastes int
}

func (p *landedProvider) NudgeDelivered(_ string, content []runtime.ContentBlock) (runtime.NudgeDelivery, error) {
	p.pastes++
	return runtime.NudgeDelivery{Delivered: true, Bytes: len(runtime.FlattenText(content)), Submit: runtime.NudgeSubmitNotSubmitted}, runtime.ErrPendingInteraction
}

func TestInboundLineInThePaneIsNotTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := boundInbound(t)
		p := &landedProvider{Fake: f.fs.sp}
		f.fs.sessionProvider = p
		f.post(t, "one")
		f.srv.waitForBackground()
		if st := f.read(t, "one"); p.pastes != 1 || st.Delivery == nil || st.Delivery.Status != extmsg.InboundDeliveryPending {
			t.Fatalf("%d pastes, receipt %+v", p.pastes, st)
		}
	})
}

func TestInboundLineThatCannotBeTypedEndsAsFailedWithAReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		answered := false
		prompt := fmt.Errorf("asks about a private command: %w", runtime.ErrPendingInteraction)
		f, p := waitingInbound(t, func() error {
			if answered {
				return nil
			}
			return prompt
		})
		began := time.Now()
		f.post(t, "one")
		f.srv.waitForBackground()
		if waited := time.Since(began); !about(waited, 2*time.Minute) {
			t.Fatalf("gave the line up after %v, want two minutes", waited)
		}
		if last := p.tries[len(p.tries)-1].Sub(began); last >= 2*time.Minute {
			t.Fatalf("a try began after %v, when the two minutes were over", last)
		}
		// Not a try a second: each one runs a dozen tmux commands.
		if n := p.tried(); n < 5 || n > 40 {
			t.Fatalf("%d tries in two minutes", n)
		}
		st := f.read(t, "one")
		if st.State != extmsg.InboundReceiptConcluded || st.Delivery.Status != extmsg.InboundDeliveryFailed || len(st.Delivery.Members) != 1 {
			t.Fatalf("receipt: %+v", st)
		}
		if m := st.Delivery.Members[0]; m.Refusal != nudgequeue.RefusedPermissionPrompt || m.Error != "" || m.DeliveredBytes != 0 {
			t.Fatalf("member %+v, want the fixed word for its refusal and no text of the screen", m)
		}
		got := undelivered(t, f)
		if len(got) == 1 && about(time.Duration(got[0].WaitedMS)*time.Millisecond, 2*time.Minute) {
			got[0].WaitedMS = (2 * time.Minute).Milliseconds()
		}
		want := extmsg.InboundUndeliveredEventPayload{
			Provider: f.ref.Provider, ConversationID: f.ref.ConversationID, ProviderMessageID: "one",
			TargetSession: f.id, Selector: f.id, Refusal: nudgequeue.RefusedPermissionPrompt, WaitedMS: (2 * time.Minute).Milliseconds(),
		}
		if len(got) != 1 || got[0] != want {
			t.Fatalf("announced %+v, want %+v", got, want)
		}
		// "failed" promises that a second post is clean.
		answered = true
		f.post(t, "one")
		f.srv.waitForBackground()
		if got := p.typedIDs("one"); len(got) != 1 {
			t.Fatalf("typed %v after the second post, want the line once", got)
		}
	})
}

// A line behind one that waited has two minutes of its own, counted from its
// arrival like the first one's.
func TestInboundLineBehindAStuckOneHasItsOwnTwoMinutes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		blocked time.Duration
		typed   []string
		took    time.Duration
	}{
		{"free after the first gave up", 2*time.Minute + time.Second, []string{"two"}, 2*time.Minute + 1500*time.Millisecond},
		{"never free", time.Hour, nil, 2*time.Minute + 10*time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, p := waitingInbound(t, refuseFor(tc.blocked, runtime.ErrPendingInteraction))
				began := time.Now()
				f.post(t, "one")
				<-time.After(10*time.Second - time.Since(began))
				f.post(t, "two")
				f.srv.waitForBackground()
				if got := p.typedIDs("one", "two"); !slices.Equal(got, tc.typed) || !about(time.Since(began), tc.took) {
					t.Fatalf("typed %v after %v, want %v after %v", got, time.Since(began), tc.typed, tc.took)
				}
			})
		})
	}
}

func addMember(t *testing.T, f inboundFixture, sessionID string) {
	t.Helper()
	if _, err := f.fs.extmsgSvc.Transcript.EnsureMembership(t.Context(), extmsg.EnsureMembershipInput{
		Caller: extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}, Conversation: f.ref, SessionID: sessionID, Owner: extmsg.MembershipOwnerManual, Now: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

// roomProvider has one free session. The others stand at a permission prompt.
type roomProvider struct {
	*runtime.Fake
	free  string
	mu    sync.Mutex
	typed map[string]time.Duration // the message, and when the free session got it
	order []string
	began time.Time
	pace  time.Duration
}

func (p *roomProvider) NudgeDelivered(name string, content []runtime.ContentBlock) (runtime.NudgeDelivery, error) {
	if name != p.free {
		return runtime.NudgeDelivery{}, runtime.ErrPendingInteraction
	}
	<-time.After(p.pace)
	text := runtime.FlattenText(content)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range []string{"one", "two", "three"} {
		if strings.Contains(text, "private body "+id) {
			p.typed[id] = time.Since(p.began)
			p.order = append(p.order, id)
		}
	}
	return runtime.NudgeDelivery{Delivered: true, Bytes: len(text), Submit: runtime.NudgeSubmitConfirmed}, nil
}

// A session that takes no input holds back its own lines, not those of the
// others in the same conversation.
func TestInboundLineWaitingForOneMemberDoesNotHoldTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := boundInbound(t)
		other := createTestSession(t, f.fs.cityBeadStore, f.fs.sp, "At a prompt")
		addMember(t, f, other.ID)
		p := &roomProvider{Fake: f.fs.sp, free: sessionName(t, f, f.id), typed: map[string]time.Duration{}, began: time.Now(), pace: 2 * time.Second}
		f.fs.sessionProvider = p
		for _, id := range []string{"one", "two", "three"} {
			f.post(t, id)
		}
		f.srv.waitForBackground()
		if !slices.Equal(p.order, []string{"one", "two", "three"}) || !about(p.typed["one"], 2*time.Second) || !about(p.typed["two"], 4*time.Second) || !about(p.typed["three"], 6*time.Second) {
			t.Fatalf("the free session got %v at %v, want the three one after the other", p.order, p.typed)
		}
		got := undelivered(t, f)
		if len(got) != 3 {
			t.Fatalf("announced %+v, want the three lines the other session never took", got)
		}
		for _, payload := range got {
			if payload.TargetSession != other.ID {
				t.Fatalf("announced %+v for a session that got its line", payload)
			}
		}
		if total := time.Since(p.began); total > 2*time.Minute+10*time.Second {
			t.Fatalf("the lines of the session at the prompt took %v together", total)
		}
	})
}

// answersProvider has an answer of its own for each session, by its name.
type answersProvider struct {
	*runtime.Fake
	answers map[string]func() (runtime.NudgeDelivery, error)
}

func (p *answersProvider) NudgeDelivered(name string, _ []runtime.ContentBlock) (runtime.NudgeDelivery, error) {
	return p.answers[name]()
}

func sessionName(t *testing.T, f inboundFixture, id string) string {
	t.Helper()
	b, err := f.fs.cityBeadStore.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return b.Metadata["session_name"]
}

// A member that ends with nothing of a line is told to the sender at once, and
// does not close the line to a second post, while another member still waits.
func TestInboundLineRefusedByOneMemberWhileAnotherWaits(t *testing.T) {
	draft := &runtime.NudgeHeld{State: "unowned_draft", Since: time.Unix(1700000000, 0).UTC(), AgeMS: 8000}
	for _, tc := range []struct {
		name            string
		refused, prompt time.Duration // how long each member takes to answer a try
		delivery        runtime.NudgeDelivery
		err             error
		status          extmsg.InboundDeliveryStatus
		mark            string
	}{
		{"a draft, refused first", 0, 100 * time.Millisecond, runtime.NudgeDelivery{Held: draft}, errors.New("a draft is in the box"), extmsg.InboundDeliveryHeld, "unrouted"},
		{"a draft, refused last", 100 * time.Millisecond, 0, runtime.NudgeDelivery{Held: draft}, errors.New("a draft is in the box"), extmsg.InboundDeliveryHeld, "unrouted"},
		{"a session that closed", 0, 0, runtime.NudgeDelivery{}, session.ErrSessionClosed, extmsg.InboundDeliveryFailed, "unrouted"},
		{"a paste that nobody took", 0, 0, runtime.NudgeDelivery{Delivered: true, Bytes: 1, Submit: runtime.NudgeSubmitNotSubmitted}, nil, extmsg.InboundDeliveryPending, "routed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := boundInbound(t)
				other := createTestSession(t, f.fs.cityBeadStore, f.fs.sp, "At a prompt")
				addMember(t, f, other.ID)
				f.fs.sessionProvider = &answersProvider{Fake: f.fs.sp, answers: map[string]func() (runtime.NudgeDelivery, error){
					sessionName(t, f, f.id): func() (runtime.NudgeDelivery, error) {
						<-time.After(tc.refused)
						return tc.delivery, tc.err
					},
					sessionName(t, f, other.ID): func() (runtime.NudgeDelivery, error) {
						<-time.After(tc.prompt)
						return runtime.NudgeDelivery{}, runtime.ErrPendingInteraction
					},
				}}
				got := f.post(t, "one").Delivery
				if got.Status != extmsg.InboundDeliveryPending || len(got.Members) != 2 {
					t.Fatalf("answered %+v, want pending with both members", got)
				}
				for _, m := range got.Members {
					want := extmsg.InboundDeliveryPending
					if m.SessionID == f.id {
						want = tc.status
					}
					if m.Status != want || (m.Held != nil) != (want == extmsg.InboundDeliveryHeld) {
						t.Errorf("member %+v, want %s", m, want)
					}
				}
				if st := f.read(t, "one"); st.State != extmsg.InboundReceiptPending || st.Delivery != nil {
					t.Fatalf("receipt %+v, want pending without a delivery", st)
				}
				if got := storedMark(t, f); got != tc.mark {
					t.Fatalf("marked %q while the other member waits, want %q", got, tc.mark)
				}
			})
		})
	}
}

// A pending answer names the session the conversation is bound to, whichever
// member waits and whatever the ids are.
func TestInboundLinePendingNamesTheBoundSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fs, srv, svc, ref := newExtMsgAgentBindingFixture(t)
		member := createTestSession(t, fs.cityBeadStore, fs.sp, "At a prompt")
		bound := createTestSession(t, fs.cityBeadStore, fs.sp, "Receiver")
		if member.ID >= bound.ID {
			t.Fatalf("the member %q has to sort before the bound session %q", member.ID, bound.ID)
		}
		if _, err := svc.Bindings.Bind(t.Context(), extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}, extmsg.BindInput{Conversation: ref, SessionID: bound.ID, Now: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		f := inboundFixture{fs, srv, ref, bound.ID}
		addMember(t, f, member.ID)
		fs.sessionProvider = &roomProvider{Fake: fs.sp, free: sessionName(t, f, bound.ID), typed: map[string]time.Duration{}, began: time.Now()}
		for _, post := range []string{"first", "second"} {
			got := f.post(t, "one")
			if got.Delivery.Status != extmsg.InboundDeliveryPending || got.TargetSessionID != bound.ID {
				t.Fatalf("%s post: %s for %q, want pending for %q", post, got.Delivery.Status, got.TargetSessionID, bound.ID)
			}
		}
	})
}

// A session that ends while a line waits for it gets the line from the queue
// once the controller has it up again, like any other message to it.
func TestInboundLineWaitingForASessionThatEndsIsQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, p := waitingInbound(t, func() error { return runtime.ErrNudgePromptHookPhase })
		f.srv.state = &restartControllerState{f.fs}
		f.post(t, "one")
		b, err := f.fs.cityBeadStore.Get(f.id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.fs.sp.Stop(b.Metadata["session_name"]); err != nil {
			t.Fatal(err)
		}
		starts := f.fs.sp.CountCalls("Start", b.Metadata["session_name"])
		f.srv.waitForBackground()
		queued, err := nudgequeue.LoadState(f.fs.CityPath())
		if err != nil {
			t.Fatal(err)
		}
		if st := f.read(t, "one"); len(queued.Pending) != 1 || st.Delivery == nil || st.Delivery.Status != extmsg.InboundDeliveryPending ||
			f.fs.sp.CountCalls("Start", b.Metadata["session_name"]) != starts || len(p.typedIDs("one")) != 0 {
			t.Fatalf("queued %+v, receipt %+v", queued.Pending, st)
		}
	})
}

// While `gc session kill` stops a session, a message to it is refused for that
// moment alone.
func TestInboundLineWaitsOutASessionKill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, p := waitingInbound(t, refuseFor(3*time.Second, fmt.Errorf("session: %w", session.ErrSessionKillPending)))
		f.post(t, "one")
		f.post(t, "two")
		f.srv.waitForBackground()
		if got := p.typedIDs("one", "two"); !slices.Equal(got, []string{"one", "two"}) {
			t.Fatalf("typed %v, want both lines after the kill", got)
		}
	})
}

func TestInboundLineToASessionThatClosedSaysSo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, p := waitingInbound(t, func() error { return fmt.Errorf("sending: %w", session.ErrSessionClosed) })
		f.post(t, "one")
		f.srv.waitForBackground()
		if got := undelivered(t, f); len(got) != 1 || got[0].Refusal != nudgequeue.RefusedSessionGone || p.tried() != 1 {
			t.Fatalf("%d tries, announced %+v", p.tried(), got)
		}
	})
}

// A message without a provider id has no place in the queue and no receipt that
// would recognize a second post, so it is answered at once, as before.
func TestInboundLineWithoutAnIDDoesNotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, p := waitingInbound(t, func() error { return runtime.ErrNudgePromptHookPhase })
		if got := f.post(t, ""); got.Delivery.Status != extmsg.InboundDeliveryFailed || p.tried() != 1 {
			t.Fatalf("%d tries, answered %+v", p.tried(), got.Delivery)
		}
		if got := undelivered(t, f); len(got) != 1 {
			t.Fatalf("announced %+v, want the line", got)
		}
	})
}

// awkwardTranscript is a ledger that is slow or away.
type awkwardTranscript struct {
	extmsg.TranscriptService
	slow            time.Duration
	members, append error
}

func (a awkwardTranscript) ListMemberships(ctx context.Context, caller extmsg.Caller, ref extmsg.ConversationRef) ([]extmsg.ConversationMembershipRecord, error) {
	<-time.After(a.slow)
	if a.members != nil {
		return nil, a.members
	}
	return a.TranscriptService.ListMemberships(ctx, caller, ref)
}

func (a awkwardTranscript) Append(ctx context.Context, in extmsg.AppendTranscriptInput) (extmsg.ConversationTranscriptRecord, bool, error) {
	if a.append != nil {
		return extmsg.ConversationTranscriptRecord{}, false, a.append
	}
	return a.TranscriptService.Append(ctx, in)
}

// A line that fails before gc has a session to type it into is announced too.
func TestInboundLineWithoutASessionToTypeIntoIsAnnounced(t *testing.T) {
	away := errors.New("the store is away")
	for _, tc := range []struct {
		name    string
		arrange func(t *testing.T, f inboundFixture)
		target  string
		refusal nudgequeue.Refusal
	}{
		{"the routing fails", func(_ *testing.T, f inboundFixture) {
			f.fs.extmsgSvc.Transcript = awkwardTranscript{TranscriptService: f.fs.extmsgSvc.Transcript, append: away}
		}, "", nudgequeue.RefusedUnfinished},
		{"the members cannot be read", func(_ *testing.T, f inboundFixture) {
			f.fs.extmsgSvc.Transcript = awkwardTranscript{TranscriptService: f.fs.extmsgSvc.Transcript, members: away}
		}, "", nudgequeue.RefusedUnfinished},
		{"a member is gone", func(t *testing.T, f inboundFixture) { addMember(t, f, "gone") }, "gone", nudgequeue.RefusedSessionGone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, _ := waitingInbound(t, func() error { return nil })
				tc.arrange(t, f)
				msg := extmsg.ExternalInboundMessage{Conversation: f.ref, ProviderMessageID: "one", Text: "private body one", ReceivedAt: time.Now()}
				postExtMsg(t, f.fs, f.srv, "/extmsg/inbound", map[string]any{"message": msg})
				f.srv.waitForBackground()
				got := undelivered(t, f)
				if len(got) != 1 || got[0].ProviderMessageID != "one" || got[0].TargetSession != tc.target || got[0].Refusal != tc.refusal {
					t.Fatalf("announced %+v, want one for %q: %q", got, tc.target, tc.refusal)
				}
			})
		})
	}
}

// The two minutes begin with the line's arrival, not with its first try.
func TestInboundLineCountsItsRoutingAsWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _ := waitingInbound(t, func() error { return runtime.ErrPendingInteraction })
		f.fs.extmsgSvc.Transcript = awkwardTranscript{TranscriptService: f.fs.extmsgSvc.Transcript, slow: 30 * time.Second}
		began := time.Now()
		f.post(t, "one")
		f.srv.waitForBackground()
		if waited := time.Since(began); !about(waited, 2*time.Minute) {
			t.Fatalf("gave the line up after %v, want two minutes", waited)
		}
	})
}

// A session that goes on hold while a line waits gets the line with the rest
// of what it is owed.
func TestInboundLineWaitingAtAHoldIsHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, p := waitingInbound(t, func() error { return runtime.ErrNudgePromptHookPhase })
		f.post(t, "one")
		if err := nudgequeue.SetSessionHold(f.fs.CityPath(), f.id, "test", time.Now()); err != nil {
			t.Fatal(err)
		}
		f.srv.waitForBackground()
		st := f.read(t, "one")
		if st.Delivery == nil || st.Delivery.Status != extmsg.InboundDeliveryDelivered || len(p.typedIDs("one")) != 0 {
			t.Fatalf("receipt: %+v, typed %v", st, p.typedIDs("one"))
		}
	})
}

// The echo of an outbound reply is nobody's line: it is tried once, as before.
func TestOutboundBroadcastDoesNotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, p := waitingInbound(t, func() error { return runtime.ErrNudgePromptHookPhase })
		began := time.Now()
		if _, err := f.srv.extmsgNotifyMembers(context.Background(), extmsgNotifyBroadcast{Conversation: f.ref, ActorKind: "agent", Text: "echo"}); err != nil {
			t.Fatal(err)
		}
		if p.tried() != 1 || time.Since(began) != 0 || len(undelivered(t, f)) != 0 {
			t.Fatalf("%d tries in %v, announced %+v", p.tried(), time.Since(began), undelivered(t, f))
		}
	})
}
