package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

const (
	// seatPassEvery and seatPasses are eight minutes of controller passes: longer
	// than a create is given (one minute), than a name stays quarantined after its
	// fifth failed start (five) and than messageWaitReportedAfter (five).
	seatPassEvery = time.Minute
	seatPasses    = 8
)

var (
	errSeatDied     = fmt.Errorf("the pane is gone: %w", runtime.ErrSessionDiedDuringStartup)
	errSeatNoStart  = errors.New("the program was not found")
	errSeatNoModel  = errors.New("the provider answered model_not_found")
	errSeatNoLaunch = fmt.Errorf("the work directory is not ready: %w", runtime.ErrPreStartFailed)
)

// seatCity is a city with one configured named session, whose API server and
// controller share one state. The controller runs whole passes over a fake runtime.
type seatCity struct {
	*failedStartRoomsFixture
	cr   *CityRuntime
	log  *lockedBuffer
	pass func()
}

// newSeatCity must run in a synctest bubble: its clock is the bubble's.
func newSeatCity(t *testing.T, mode, dispatcher string) *seatCity {
	t.Helper()
	// The home that all tests share is gone after the test of the environment's scrub.
	t.Setenv("GC_HOME", t.TempDir())
	w := &controllerMessageWakeFixture{cityPath: t.TempDir(), store: beads.NewMemStore(), sp: runtime.NewFake()}
	path := filepath.Join(w.cityPath, "city.toml")
	if err := os.WriteFile(path, []byte(`[workspace]
name = "wake-city"
[session]
provider = "fake"
[daemon]
nudge_dispatcher = "`+dispatcher+`"
[providers.catalog-provider]
command = "echo"
prompt_mode = "none"
[[agent]]
name = "runner"
provider = "catalog-provider"
[[named_session]]
template = "runner"
mode = "`+mode+`"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var err error
	if w.cfg, _, err = config.LoadWithIncludes(fsys.OSFS{}, path); err != nil {
		t.Fatal(err)
	}
	w.events = &providerMessageResultEvents{Fake: events.NewFake(), done: make(chan events.Event, 4)}
	cs := newControllerState(t.Context(), w.cfg, w.sp, w.events, "wake-city", w.cityPath)
	rooms := extmsg.NewServices(w.store)
	cs.cityBeadStore, cs.extmsgSvc, cs.pokeCh = w.store, &rooms, make(chan struct{}, 4)
	w.server = api.New(cs)

	c := &seatCity{failedStartRoomsFixture: &failedStartRoomsFixture{controllerMessageWakeFixture: w, rooms: rooms}, log: &lockedBuffer{}}
	previousWriter, previousCensus := nudgeWarningWriter, liveNudgeFenceSessionIDs
	t.Cleanup(func() { nudgeWarningWriter, liveNudgeFenceSessionIDs = previousWriter, previousCensus })
	nudgeWarningWriter = c.log
	// The queue asks the city's store on disk which sessions live; this one is in memory.
	liveNudgeFenceSessionIDs = func(string) map[string]struct{} {
		infos, err := loadOpenSessionInfos(w.store)
		if err != nil {
			return nil
		}
		live := make(map[string]struct{})
		for _, info := range infos {
			if sessionHoldsNudgeFence(info) {
				live[info.ID] = struct{}{}
			}
		}
		return live
	}
	w.sp.Activity = map[string]time.Time{"runner": time.Now().Add(-time.Hour)}
	cr := &CityRuntime{
		cityPath: w.cityPath, cityName: "wake-city", cfg: w.cfg, sp: w.sp,
		dops: newDrainOps(w.sp), rec: w.events, sessionDrains: newDrainTracker(),
		logPrefix: "gc start", stdout: c.log, stderr: c.log,
		buildFnWithSessionBeads: supervisorBuildAgentsFnWithSessionBeads(w.cityPath, "wake-city", c.log),
	}
	cr.setControllerState(cs)
	c.cr = cr
	var dirty atomic.Bool
	provider, running := "", make(map[string]bool)
	c.pass = func() {
		cr.tick(t.Context(), &dirty, &provider, w.cityPath, &running, "patrol")
		// The shutdown waiters also disable future starts and stops.
		cr.asyncStarts.wg.Wait()
		cr.asyncStops.wg.Wait()
		if dispatcher == "" {
			c.poll(t)
		}
	}
	return c
}

// failStarts makes the runtime answer every start with err; nil lets them work.
func (c *seatCity) failStarts(err error) {
	if err == nil {
		delete(c.sp.StartErrors, "runner")
		return
	}
	c.sp.StartErrors["runner"] = err
}

func (c *seatCity) passes() {
	for range seatPasses {
		<-time.After(seatPassEvery)
		c.pass()
	}
}

// sleep puts the seat's running session to sleep: its rooms keep an open session,
// and the next start is a wake.
func (c *seatCity) sleep(t *testing.T) {
	t.Helper()
	id := c.seat(t).ID
	if err := c.sp.Stop("runner"); err != nil {
		t.Fatal(err)
	}
	if err := sessionFrontDoor(c.store).ApplyPatch(id, session.SleepPatch(time.Now(), "idle")); err != nil {
		t.Fatal(err)
	}
}

func (c *seatCity) seatRow(t *testing.T, id string) session.Info {
	t.Helper()
	info, err := sessionFrontDoor(c.store).Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// say sends one line of a person into a room and returns the API's answer.
func (c *seatCity) say(t *testing.T, room extmsg.ConversationRef, text string) extmsg.InboundResult {
	t.Helper()
	body, err := json.Marshal(map[string]any{"message": extmsg.ExternalInboundMessage{
		ProviderMessageID: text, Conversation: room, Text: text, ReceivedAt: time.Now().UTC(),
		Actor: extmsg.ExternalActor{ID: "user-1", DisplayName: "User"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v0/city/wake-city/extmsg/inbound", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GC-Request", "true")
	rec := httptest.NewRecorder()
	c.server.ServeHTTP(rec, req)
	var result extmsg.InboundResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != http.StatusOK || result.Delivery == nil {
		t.Fatalf("inbound = %d %s: %v", rec.Code, rec.Body.String(), err)
	}
	return result
}

// poll is one look at the queue of the `gc nudge poll` process that the default
// dispatcher runs beside every running session.
func (c *seatCity) poll(t *testing.T) {
	t.Helper()
	if !c.sp.IsRunning("runner") {
		return
	}
	info, idle := c.seat(t), c.sp.Activity["runner"]
	target := nudgeTarget{
		cityPath: c.cityPath, agent: config.Agent{Name: "runner"}, sessionID: info.ID, sessionName: info.SessionName, alias: info.Alias,
		continuationEpoch: info.ContinuationEpoch, resolved: &config.ResolvedProvider{Name: "codex"},
	}
	if _, err := tryDeliverQueuedNudgesByPoller(target, c.store, c.store, c.sp, time.Second, worker.LiveObservation{Running: true, LastActivity: &idle}); err != nil {
		t.Fatal(err)
	}
}

// route returns the session that a line into a room is addressed to, and fails when
// the room is closed. bound and grouped are the rooms that the seat is bound to and
// joined by.
func (c *seatCity) route(t *testing.T, room extmsg.ConversationRef) string {
	t.Helper()
	if room.ConversationID == "bound" {
		binding, err := c.rooms.Bindings.ResolveByConversation(t.Context(), room)
		if err != nil || binding == nil || binding.SessionID == "" {
			t.Fatalf("%s room binding = %+v, %v, want an open one", room.ConversationID, binding, err)
		}
		return binding.SessionID
	}
	route, err := c.rooms.Groups.ResolveInbound(t.Context(), extmsg.ExternalInboundMessage{Conversation: room})
	if err != nil || route == nil || route.TargetSessionID == "" {
		t.Fatalf("%s room route = %+v, %v, want an open participant", room.ConversationID, route, err)
	}
	return route.TargetSessionID
}

// roomSession returns the one session that is a member of an open room.
func (c *seatCity) roomSession(t *testing.T, room extmsg.ConversationRef) string {
	t.Helper()
	members := roomMembers(t, c.rooms, room)
	if len(members) != 1 {
		t.Fatalf("%s room members = %v, want the seat's session", room.ConversationID, members)
	}
	c.route(t, room)
	return members[0]
}

// queued returns the copies of a line that wait in the queue.
func (c *seatCity) queued(t *testing.T, text string) (items []nudgequeue.Item) {
	t.Helper()
	queue, err := nudgequeue.LoadState(c.cityPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range append(queue.Pending, queue.InFlight...) {
		if strings.Contains(item.Message, "): "+text+"\n") {
			items = append(items, item)
		}
	}
	return items
}

// inboundEvent is what an event says about a line that came in from a room.
type inboundEvent struct {
	Type    string
	Subject string
	Payload extmsg.InboundEventPayload
}

// inboundEvents returns the events about lines from rooms, oldest first.
func (c *seatCity) inboundEvents(t *testing.T) (inbound []inboundEvent) {
	t.Helper()
	all, err := c.events.List(events.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range all {
		if strings.HasPrefix(event.Type, events.ExtMsgInbound) {
			said := inboundEvent{Type: event.Type, Subject: event.Subject}
			if err := json.Unmarshal(event.Payload, &said.Payload); err != nil {
				t.Fatal(err)
			}
			inbound = append(inbound, said)
		}
	}
	return inbound
}

// pasted counts the copies of a line by the runtime session that got them.
func (c *seatCity) pasted(text string) map[string]int {
	copies := make(map[string]int)
	for _, call := range c.sp.SnapshotCalls() {
		if n := strings.Count(call.Message, "): "+text+"\n"); call.Method == "Nudge" && n > 0 {
			copies[call.Name] += n
		}
	}
	return copies
}

// logged counts the entries of the city's log that say whose message item is and how
// long it is kept.
func (c *seatCity) logged(item nudgequeue.Item) (n int) {
	for _, entry := range strings.Split(c.log.String(), "\n") {
		if strings.Contains(entry, item.ID) && strings.Contains(entry, `"runner"`) && strings.Contains(entry, item.ExpiresAt.Format(time.RFC3339)) {
			n++
		}
	}
	return n
}

// TestLineToASeatWithoutANextSessionIsNeverSilentlyLost covers the rooms of a
// configured named session whose start failed and that the controller gives no next
// session. The rooms stay open, so a line into one of them has to bring the next
// session itself. When that one does not start either, the line is kept for the one
// after it, and the city's log has to say so: an on-demand seat gets none until
// somebody asks for it.
func TestLineToASeatWithoutANextSessionIsNeverSilentlyLost(t *testing.T) {
	bound, grouped := testRoom("bound"), testRoom("grouped")
	wait := func(_ *testing.T, c *seatCity) { c.passes() }
	suspendAgent := func(_ *testing.T, c *seatCity) {
		c.cfg.Agents[0].Suspended = true
		c.passes()
	}
	// hold is what `gc session suspend` writes while a controller runs.
	hold := func(t *testing.T, c *seatCity) {
		if err := sessionFrontDoor(c.store).ApplyPatch(c.seat(t).ID, map[string]string{
			"held_until": time.Now().Add(indefiniteHoldDuration).UTC().Format(time.RFC3339), "sleep_intent": "user-hold", "state": "suspended",
		}); err != nil {
			t.Fatal(err)
		}
		c.passes()
	}
	quarantine := func(t *testing.T, c *seatCity) {
		for i := 2; i <= defaultMaxWakeAttempts; i++ {
			c.say(t, bound, fmt.Sprintf("line %d", i))
			c.pass()
		}
		episode, err := sessionFrontDoor(c.store).LoadStartupHealthEpisode("runner")
		if err != nil || !episode.QuarantinedUntil.After(time.Now()) {
			t.Fatalf("the name is not quarantined after %d failed starts: %+v, %v", defaultMaxWakeAttempts, episode, err)
		}
	}
	asleep := func(t *testing.T, c *seatCity) { c.sleep(t) }
	asleepAndSuspended := func(t *testing.T, c *seatCity) {
		c.sleep(t)
		suspendAgent(t, c)
	}
	for _, tc := range []struct {
		name       string
		mode       string
		dispatcher string                      // "" is the default, legacy
		firstStart error                       // nil lets the seat run before the line
		before     func(*testing.T, *seatCity) // between the failed start and the line
		nextStart  error                       // of the session that the line brings; nil starts it
	}{
		{"always, no start works", "always", "", errSeatDied, wait, errSeatDied},
		{"always, agent suspended, no start works", "always", "", errSeatDied, suspendAgent, errSeatDied},
		{"on demand, next start works", "on_demand", "", errSeatDied, wait, nil},
		{"on demand, no start works", "on_demand", "", errSeatDied, wait, errSeatDied},
		{"on demand, no start works, supervisor delivers", "on_demand", "supervisor", errSeatDied, wait, errSeatDied},
		{"on demand, program missing", "on_demand", "", errSeatNoStart, wait, errSeatNoStart},
		{"on demand, name quarantined", "on_demand", "", errSeatDied, quarantine, errSeatDied},
		{"on demand, held, next start works", "on_demand", "", errSeatNoStart, hold, nil},
		{"on demand, held, no start works", "on_demand", "", errSeatNoStart, hold, errSeatNoStart},
		{"always, ran before, no start works", "always", "", nil, asleep, errSeatDied},
		{"on demand, ran before, next start works", "on_demand", "", nil, asleep, nil},
		{"on demand, ran before, no start works", "on_demand", "", nil, asleep, errSeatDied},
		{"on demand, ran before, provider refuses the model", "on_demand", "", nil, asleep, errSeatNoModel},
		{"always, ran before, start fails before its launch", "always", "", nil, asleep, errSeatNoLaunch},
		{"on demand, ran before, start fails before its launch", "on_demand", "", nil, asleep, errSeatNoLaunch},
		{"on demand, agent suspended, next start works", "on_demand", "", errSeatDied, suspendAgent, nil},
		{"on demand, agent suspended, no start works", "on_demand", "", errSeatDied, suspendAgent, errSeatDied},
		{"on demand, ran before, agent suspended", "on_demand", "", nil, asleepAndSuspended, errSeatDied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_BEADS", "file")
			synctest.Test(t, func(t *testing.T) {
				c := newSeatCity(t, tc.mode, tc.dispatcher)
				c.failStarts(tc.firstStart)
				c.post(t, "/session/runner/submit", `{"message":"setup"}`, events.RequestResultSessionSubmit)
				first := c.seat(t)
				bindRoom(t, c.rooms, bound, first.ID)
				joinRoom(t, c.rooms, grouped, first.ID)
				c.pass()
				tc.before(t, c)
				if row := c.seatRow(t, c.roomSession(t, bound)); tc.mode == "on_demand" && row.Closed != (tc.firstStart != nil) {
					t.Fatalf("the session of the seat's rooms: closed = %v, state %s", row.Closed, row.MetadataState)
				}

				rooms := map[string]extmsg.ConversationRef{"line for the bound room": bound, "line for the grouped room": grouped}
				answers := make(map[string]extmsg.InboundDelivery)
				say := func(text string, room extmsg.ConversationRef) nudgequeue.Item {
					target, member, before := c.route(t, room), c.roomSession(t, room), len(c.inboundEvents(t))
					result, seat, waiting := c.say(t, room, text), c.seat(t), c.queued(t, text)
					answer := *result.Delivery
					if len(answer.Members) != 1 || len(waiting) != 1 {
						t.Fatalf("%s: answer = %+v, %d waiting, want one that waits for a session to come", text, answer, len(waiting))
					}
					got := answer.Members[0]
					if answer.Status != extmsg.InboundDeliveryPending || answer.DeliveredBytes != 0 || answer.Terminal || answer.ReceiptID == "" || got.Status != extmsg.InboundDeliveryPending || got.Error != "queued for the replacement session; do not resend" {
						t.Errorf("%s: answer = %+v, want one that is pending, and why", text, answer)
					}
					if result.TargetSessionID != target || got.Selector != member || got.SessionID != seat.ID {
						t.Errorf("%s: the answer names target %s, member %s and session %s, want the room's %s and %s and the open session %s", text, result.TargetSessionID, got.Selector, got.SessionID, target, member, seat.ID)
					}
					want := inboundEvent{events.ExtMsgInbound, target, extmsg.InboundEventPayload{Provider: room.Provider, ConversationID: room.ConversationID, Actor: "User", TargetSession: target}}
					if emitted := c.inboundEvents(t)[before:]; !slices.Equal(emitted, []inboundEvent{want}) {
						t.Errorf("%s: events = %+v, want the one %+v", text, emitted, want)
					}
					answers[text] = answer
					return waiting[0]
				}
				// receipts looks at what gc keeps for whoever asks after the answer: the
				// answer itself without its reason. A later delivery does not change it.
				receipts := func(when string) {
					for text, answer := range answers {
						kept, err := extmsg.DefaultInboundReceipts().ReadReceipt(c.cityPath, "wake-city", "", answer.ReceiptID)
						if err != nil {
							t.Fatal(err)
						}
						want, member := answer, answer.Members[0]
						member.Error = ""
						want.Members = []extmsg.InboundDeliveryMember{member}
						if kept.State != extmsg.InboundReceiptConcluded || !slices.Equal(kept.SessionIDs, []string{member.SessionID}) || kept.Delivery == nil || !reflect.DeepEqual(*kept.Delivery, want) {
							t.Errorf("%s, %s: the kept receipt = %+v with delivery %+v, want a concluded one with %+v", text, when, kept, kept.Delivery, want)
						}
					}
				}
				// arrived looks for every line in the one session that started, once.
				arrived := func(when string) {
					next := c.seat(t)
					if next.State != session.StateActive || !c.sp.IsRunning(next.SessionName) {
						t.Errorf("%s: the seat's session %s is %s, running = %v, want one that runs", when, next.ID, next.State, c.sp.IsRunning(next.SessionName))
					}
					for text, room := range rooms {
						if got := c.roomSession(t, room); got != next.ID {
							t.Errorf("%s: %s room names %s, want the session that started, %s", when, room.ConversationID, got, next.ID)
						}
						if pasted, waiting := c.pasted(text), len(c.queued(t, text)); !maps.Equal(pasted, map[string]int{next.SessionName: 1}) || waiting != 0 {
							t.Errorf("%s: %s: pasted %v, %d waiting, want one copy in the session that started, %s", when, text, pasted, waiting, next.SessionName)
						}
					}
					receipts(when)
				}
				repair := func() {
					c.failStarts(nil)
					c.cfg.Agents[0].Suspended = false
				}
				c.failStarts(tc.nextStart)
				items := make(map[string]nudgequeue.Item)
				for text, room := range rooms {
					items[text] = say(text, room)
				}
				c.passes()

				wantLogged := 0
				if tc.nextStart != nil {
					wantLogged = 1
					for text, room := range rooms {
						c.roomSession(t, room)
						if pasted, waiting := c.pasted(text), len(c.queued(t, text)); len(pasted) != 0 || waiting != 1 {
							t.Errorf("%s: pasted %v, %d waiting, want one that waits", text, pasted, waiting)
						}
					}
					receipts("after the failed start")
					if errors.Is(tc.nextStart, runtime.ErrPreStartFailed) {
						// Nothing was launched, so the row still says that the session ran before.
						if row := c.seat(t); row.ID != first.ID || row.StartedConfigHash == "" {
							t.Errorf("the seat's session %s has started hash %q, want %s with the hash of its first start", row.ID, row.StartedConfigHash, first.ID)
						}
					}
					// The kept lines go to the first session that starts, with the line
					// that asks for it.
					repair()
					rooms["line after the repair"] = bound
					say("line after the repair", bound)
					c.passes()
				}
				arrived("after the first start that works")
				// A line that wakes the healthy seat is not one that waits.
				repair()
				c.sleep(t)
				rooms["line for the sleeping seat"] = grouped
				healthy := say("line for the sleeping seat", grouped)
				c.passes()
				if got := c.logged(healthy); got != 0 {
					t.Errorf("the city's log says %d times that the line for the healthy seat waits, want 0", got)
				}
				arrived("after another sleep and wake")
				for text, item := range items {
					if got := c.logged(item); got != wantLogged {
						t.Errorf("%s: the city's log says %d times that it waits, want %d", text, got, wantLogged)
					}
				}
			})
		})
	}
}
