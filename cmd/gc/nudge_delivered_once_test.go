package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// These tests cover what happens to a bundle of queued nudges when its text is
// already in the session and the step that records the delivery fails.

const possibleRepeatNote = "possible repeat"

// outageStore is a bead store whose writes can be made to fail, and which
// reports each write before it is made.
type outageStore struct {
	beads.Store
	outage  *storeOutage
	onWrite func()
}

type storeOutage struct{ update, close bool }

func (s outageStore) write(fails bool, id string) error {
	if s.onWrite != nil {
		s.onWrite()
	}
	if fails {
		return fmt.Errorf("writing %q: dolt connection refused", id)
	}
	return nil
}

func (s outageStore) SetMetadataBatch(id string, kvs map[string]string) error {
	if err := s.write(s.outage.update, id); err != nil {
		return err
	}
	return s.Store.SetMetadataBatch(id, kvs)
}

func (s outageStore) SetMetadata(id, key, value string) error {
	if err := s.write(false, id); err != nil {
		return err
	}
	return s.Store.SetMetadata(id, key, value)
}

func (s outageStore) Close(id string) error {
	if err := s.write(s.outage.close, id); err != nil {
		return err
	}
	return s.Store.Close(id)
}

func (s outageStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	if err := s.write(s.outage.update || s.outage.close, strings.Join(ids, " ")); err != nil {
		return 0, err
	}
	return s.Store.CloseAll(ids, metadata)
}

// deliveryFailure is one way to fail between the moment a bundle's text is in
// the session and the moment the queue has recorded that.
type deliveryFailure struct {
	name string
	// begin and end bracket the failure. It begins when the text has landed
	// and ends before the next consumer looks at the queue, so each round can
	// claim: a queue nobody can claim from sends nothing twice.
	begin, end func(t *testing.T, cityPath string, outage *storeOutage)
	// queueWrite marks a failure of the queue's own files.
	queueWrite bool
}

func deliveryFailures() []deliveryFailure {
	queueDir := func(cityPath string) string { return filepath.Dir(nudgequeue.StatePath(cityPath)) }
	chmodQueue := func(mode os.FileMode) func(*testing.T, string, *storeOutage) {
		return func(t *testing.T, cityPath string, _ *storeOutage) {
			t.Helper()
			if err := os.Chmod(queueDir(cityPath), mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	heal := func(_ *testing.T, _ string, outage *storeOutage) { *outage = storeOutage{} }
	return []deliveryFailure{
		{name: "the bead update fails", begin: func(_ *testing.T, _ string, o *storeOutage) { o.update = true }, end: heal},
		{name: "the bead close fails", begin: func(_ *testing.T, _ string, o *storeOutage) { o.close = true }, end: heal},
		{name: "the queue file cannot be written", begin: chmodQueue(0o500), end: chmodQueue(0o755), queueWrite: true},
	}
}

// useOutageStore puts wrap around every store the nudge code opens.
func useOutageStore(t *testing.T, wrap func(beads.Store) beads.Store) {
	t.Helper()
	previous := openOwnedNudgeBeadStore
	openOwnedNudgeBeadStore = func(cityPath string) (beads.NudgesStore, beads.Store) {
		store, opened := previous(cityPath)
		return beads.NudgesStore{Store: wrap(store.Store)}, opened
	}
	t.Cleanup(func() { openOwnedNudgeBeadStore = previous })
}

func quietNudgeWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var warnings bytes.Buffer
	previous := nudgeWarningWriter
	nudgeWarningWriter = &warnings
	t.Cleanup(func() { nudgeWarningWriter = previous })
	return &warnings
}

func expireNudgeLeases(t *testing.T, cityPath string) {
	t.Helper()
	if err := nudgequeue.WithState(cityPath, func(state *nudgeQueueState) error {
		for i := range state.InFlight {
			state.InFlight[i].LeaseUntil = time.Now().Add(-time.Second)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// landingFake is a runtime that takes every nudge and calls landed once its
// text is in the session.
type landingFake struct {
	*runtime.Fake
	texts  []string
	landed func()
}

func (f *landingFake) NudgeDelivered(_ string, content []runtime.ContentBlock) (runtime.NudgeDelivery, error) {
	f.texts = append(f.texts, runtime.FlattenText(content))
	if f.landed != nil {
		f.landed()
	}
	return runtime.NudgeDelivery{Delivered: true, Submit: runtime.NudgeSubmitConfirmed}, nil
}

const bundleSize = 5

func bundleLine(i int) string { return fmt.Sprintf("line %d of the bundle", i) }

// queueBundle queues one bundle for the worker session and returns the target
// a poller delivers it to.
func queueBundle(t *testing.T, cityPath string, store beads.Store) nudgeTarget {
	t.Helper()
	for i := range bundleSize {
		item := newQueuedNudgeWithOptions("worker", bundleLine(i), "session", time.Now().Add(-time.Minute), queuedNudgeOptions{SessionName: "sess-worker"})
		if err := enqueueQueuedNudgeWithStore(cityPath, beads.NudgesStore{Store: store}, item); err != nil {
			t.Fatal(err)
		}
	}
	return nudgeTarget{cityPath: cityPath, agent: config.Agent{Name: "worker"}, sessionName: "sess-worker"}
}

func assertWholeBundle(t *testing.T, text string) {
	t.Helper()
	for i := range bundleSize {
		if strings.Count(text, bundleLine(i)) != 1 {
			t.Fatalf("the session got %q, want each line of the bundle once", text)
		}
	}
}

// The poller typed the bundle into the session and lives on. Whatever keeps it
// from recording that, the session gets the bundle once. On 2026-12-22 a slow
// bead store made it fifteen times in three hours.
func TestPollerDeliversABundleOnceWhenRecordingItFails(t *testing.T) {
	const rounds = 15
	for _, failure := range deliveryFailures() {
		t.Run(failure.name, func(t *testing.T) {
			t.Setenv("GC_BEADS", "file")
			quietNudgeWarnings(t)
			cityPath := t.TempDir()
			outage := &storeOutage{}
			store := outageStore{Store: beads.NewMemStore(), outage: outage}
			previous := openOwnedNudgeBeadStore
			openOwnedNudgeBeadStore = func(string) (beads.NudgesStore, beads.Store) {
				return beads.NudgesStore{Store: store}, store
			}
			t.Cleanup(func() { openOwnedNudgeBeadStore = previous })
			target := queueBundle(t, cityPath, store)
			sp := &landingFake{Fake: runtime.NewFake(), landed: func() { failure.begin(t, cityPath, outage) }}
			if err := sp.Start(context.Background(), target.sessionName, runtime.Config{}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { failure.end(t, cityPath, outage) })

			for range rounds {
				failure.end(t, cityPath, outage)
				expireNudgeLeases(t, cityPath)
				_, _ = tryDeliverQueuedNudgesByPoller(target, store, store, sp, 0, worker.LiveObservation{Running: true})
			}

			if len(sp.texts) != 1 {
				t.Fatalf("the session got the bundle %d times in %d rounds, want once", len(sp.texts), rounds)
			}
			assertWholeBundle(t, sp.texts[0])
			failure.end(t, cityPath, outage)
			state, err := nudgequeue.LoadState(cityPath)
			if err != nil || len(state.Pending)+len(state.InFlight)+len(state.Dead) != 0 {
				t.Fatalf("queue after delivery: pending=%d inFlight=%d dead=%d err=%v, want it empty", len(state.Pending), len(state.InFlight), len(state.Dead), err)
			}
			if left := rememberedNudgeDeliveries(cityPath); len(left) != 0 {
				t.Fatalf("the poller still remembers %d deliveries the queue has recorded", len(left))
			}
		})
	}
}

// A poller that dies between typing the bundle and recording it leaves nobody
// who knows. The bundle is not lost: the next poller sends it again, and says
// that it may be a repeat.
func TestPollerSaysPossibleRepeatAfterItsPredecessorDied(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	cityPath := t.TempDir()
	store := beads.NewMemStore()
	target := queueBundle(t, cityPath, store)
	sp := &landingFake{Fake: runtime.NewFake()}
	if err := sp.Start(context.Background(), target.sessionName, runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	deliver := func() {
		_, _ = tryDeliverQueuedNudgesByPoller(target, store, store, sp, 0, worker.LiveObservation{Running: true})
	}
	func() {
		defer func() { _ = recover() }()
		sp.landed = func() { panic("the poller is killed here") }
		deliver()
	}()
	sp.landed = nil
	for range 3 {
		expireNudgeLeases(t, cityPath)
		deliver()
	}
	if len(sp.texts) != 2 {
		t.Fatalf("the session got the bundle %d times, want the first copy and one repeat", len(sp.texts))
	}
	for i, text := range sp.texts {
		assertWholeBundle(t, text)
		if want := i * bundleSize; strings.Count(text, possibleRepeatNote) != want {
			t.Errorf("copy %d says %q %d times, want %d: %q", i+1, possibleRepeatNote, strings.Count(text, possibleRepeatNote), want, text)
		}
	}
}

// unsentPasteFake holds a paste whose Enter was never sent. Like the tmux
// runtime it submits that paste only for the text it was made from, and types
// nothing while another text asks for the input line.
type unsentPasteFake struct {
	*runtime.Fake
	draft     string
	refusal   error
	submitted []string
	dies      bool
}

func (f *unsentPasteFake) NudgeDelivered(_ string, content []runtime.ContentBlock) (runtime.NudgeDelivery, error) {
	text := runtime.FlattenText(content)
	if f.dies {
		f.draft = text
		panic("the poller is killed between the paste and its Enter")
	}
	if f.draft != "" && f.draft != text {
		return runtime.NudgeDelivery{}, f.refusal
	}
	f.submitted = append(f.submitted, text)
	f.draft = ""
	return runtime.NudgeDelivery{Delivered: true, Submit: runtime.NudgeSubmitConfirmed}, nil
}

// A poller that dies between the paste and its Enter leaves the text unsent in
// the input line. The next poller submits that text. It is no repeat, and the
// note about one must not keep the paste from being recognized.
func TestPollerSubmitsThePasteItsPredecessorLeftUnsent(t *testing.T) {
	for _, tc := range []struct {
		name string
		// refusal is what the runtime answers while another text asks for the
		// line. id is the delivery identity the paste was made under.
		refusal func(id string) error
	}{
		{"the paste is reserved for its owner", func(id string) error {
			return &runtime.NudgeRetryOwnerError{ID: id, Cause: tmux.ErrNudgeDraftDeferred}
		}},
		{"the line holds a text without matching marks", func(string) error {
			return fmt.Errorf("%w: %w", tmux.ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnowned)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_BEADS", "file")
			cityPath := t.TempDir()
			store := beads.NewMemStore()
			target := queueBundle(t, cityPath, store)
			sp := &unsentPasteFake{Fake: runtime.NewFake(), dies: true}
			if err := sp.Start(context.Background(), target.sessionName, runtime.Config{}); err != nil {
				t.Fatal(err)
			}
			deliver := func() (bool, error) {
				return tryDeliverQueuedNudgesByPoller(target, store, store, sp, 0, worker.LiveObservation{Running: true})
			}
			func() {
				defer func() { _ = recover() }()
				_, _ = deliver()
			}()
			sp.dies = false
			expireNudgeLeases(t, cityPath)
			state, err := nudgequeue.LoadState(cityPath)
			if err != nil {
				t.Fatal(err)
			}
			sp.refusal = tc.refusal(nudgequeue.DeliveryIdentity(state.InFlight))
			if delivered, err := deliver(); !delivered || err != nil {
				t.Fatalf("delivery after the crash = %t, %v, want the waiting paste submitted", delivered, err)
			}
			if len(sp.submitted) != 1 || strings.Contains(sp.submitted[0], possibleRepeatNote) {
				t.Fatalf("submitted = %q, want the one original text", sp.submitted)
			}
			assertWholeBundle(t, sp.submitted[0])
		})
	}
}

// refusingFake refuses the first delivery after a crash and takes the next.
type refusingFake struct {
	landingFake
	refused  bool
	delivery runtime.NudgeDelivery
	refusal  error
}

func (f *refusingFake) NudgeDelivered(name string, content []runtime.ContentBlock) (runtime.NudgeDelivery, error) {
	if len(f.texts) == 1 && !f.refused {
		f.refused = true
		return f.delivery, f.refusal
	}
	return f.landingFake.NudgeDelivered(name, content)
}

// A refusal that saw no text of ours in the input line is no reason to drop the
// note: the text sent without it would be a second copy that looks new.
func TestPollerKeepsTheNoteWhenTheRepeatIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		delivery runtime.NudgeDelivery
		refusal  error
	}{
		{"a prompt's hooks are running", runtime.NudgeDelivery{}, tmux.ErrNudgePromptHookPhase},
		{"the input line cannot be read", runtime.NudgeDelivery{}, tmux.ErrNudgeDraftDeferred},
		{"an earlier paste was never shown", runtime.NudgeDelivery{}, fmt.Errorf("%w: %w: %w", tmux.ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnmatched, runtime.ErrNudgePasteUnseen)},
		{"the line is reserved for another delivery", runtime.NudgeDelivery{}, &runtime.NudgeRetryOwnerError{ID: "another", Cause: tmux.ErrNudgeDraftDeferred}},
		{"the repeat itself was pasted", runtime.NudgeDelivery{Delivered: true, Submit: runtime.NudgeSubmitUnconfirmed}, fmt.Errorf("%w: %w", tmux.ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnowned)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_BEADS", "file")
			quietNudgeWarnings(t)
			cityPath := t.TempDir()
			store := beads.NewMemStore()
			target := queueBundle(t, cityPath, store)
			sp := &refusingFake{landingFake: landingFake{Fake: runtime.NewFake()}, delivery: tc.delivery, refusal: tc.refusal}
			if err := sp.Start(context.Background(), target.sessionName, runtime.Config{}); err != nil {
				t.Fatal(err)
			}
			deliver := func() {
				_, _ = tryDeliverQueuedNudgesByPoller(target, store, store, sp, 0, worker.LiveObservation{Running: true})
			}
			func() {
				defer func() { _ = recover() }()
				sp.landed = func() { panic("the poller is killed here") }
				deliver()
			}()
			sp.landed = nil
			for range 2 {
				expireNudgeLeases(t, cityPath)
				if err := nudgequeue.WithState(cityPath, func(state *nudgeQueueState) error {
					for i := range state.Pending {
						state.Pending[i].DeliverAfter = time.Now().Add(-time.Second)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				deliver()
			}
			if len(sp.texts) != 2 || !sp.refused {
				t.Fatalf("the session got the bundle %d times, refused=%t, want the first copy and one repeat after the refusal", len(sp.texts), sp.refused)
			}
			if strings.Count(sp.texts[1], possibleRepeatNote) != bundleSize {
				t.Fatalf("the repeat reads %q, want the note on each reminder", sp.texts[1])
			}
		})
	}
}

// landingWriter is a drain's output: what is written to it is with the agent.
type landingWriter struct {
	out    bytes.Buffer
	landed func()
}

func (w *landingWriter) Write(p []byte) (int, error) {
	n, err := w.out.Write(p)
	w.landed()
	return n, err
}

// A drain is a process of its own and is gone after one try. When only the bead
// store fails, the agent gets the bundle once. When the queue itself could not
// record the delivery, the next drain hands the bundle over again, so that
// nothing is lost, and says that it may be a repeat.
func TestDrainNeverRepeatsABundleWithoutSayingSo(t *testing.T) {
	const rounds = 3
	for _, inject := range []bool{true, false} {
		for _, failure := range deliveryFailures() {
			t.Run(fmt.Sprintf("inject=%t, %s", inject, failure.name), func(t *testing.T) {
				store, target := textDrainSession(t)
				quietNudgeWarnings(t)
				for i := range bundleSize {
					item := newQueuedNudgeWithOptions(target.agentKey(), bundleLine(i), "session", time.Now().Add(-time.Minute), queuedNudgeOptionsFromTarget(target))
					if err := enqueueQueuedNudgeWithStore(target.cityPath, beads.NudgesStore{Store: store}, item); err != nil {
						t.Fatal(err)
					}
				}
				outage := &storeOutage{}
				useOutageStore(t, func(s beads.Store) beads.Store { return outageStore{Store: s, outage: outage} })
				t.Cleanup(func() { failure.end(t, target.cityPath, outage) })

				var copies []string
				for range rounds {
					failure.end(t, target.cityPath, outage)
					expireNudgeLeases(t, target.cityPath)
					out := &landingWriter{landed: func() { failure.begin(t, target.cityPath, outage) }}
					cmdNudgeDrainWithFormat([]string{target.sessionID}, inject, "", out, io.Discard)
					// The drain's process ends here, and what it remembers with it.
					forgetNudgeDeliveries(target.cityPath, rememberedNudgeDeliveries(target.cityPath))
					if text := out.out.String(); strings.Contains(text, bundleLine(0)) {
						copies = append(copies, text)
					}
				}

				want := 1
				if failure.queueWrite {
					want = rounds
				}
				if len(copies) != want {
					t.Fatalf("the agent got the bundle %d times in %d rounds, want %d", len(copies), rounds, want)
				}
				for i, text := range copies {
					assertWholeBundle(t, text)
					if repeat := strings.Count(text, possibleRepeatNote) == bundleSize; repeat != (i > 0) {
						t.Errorf("copy %d says %q: %t, want %t: %q", i+1, possibleRepeatNote, repeat, i > 0, text)
					}
				}
			})
		}
	}
}

// gc hook run shows the complete output of a hook also when it has to stop the
// hook. So a hook's drain records the delivery before it writes any bead: a hook
// that is stopped in the first of those writes has delivered the nudge, and the
// next prompt does not show it again.
func TestHookStoppedAtItsBeadWritesHasDelivered(t *testing.T) {
	_, target := textDrainSession(t)
	item := newQueuedNudgeWithOptions(target.agentKey(), bundleLine(0), "session", time.Now().Add(-time.Minute), queuedNudgeOptionsFromTarget(target))
	if err := enqueueQueuedNudge(target.cityPath, item); err != nil {
		t.Fatal(err)
	}
	stopped := false
	useOutageStore(t, func(s beads.Store) beads.Store {
		return outageStore{Store: s, outage: &storeOutage{}, onWrite: func() {
			if !stopped {
				stopped = true
				panic("the hook is stopped here")
			}
		}}
	})
	drain := func() string {
		var stdout bytes.Buffer
		func() {
			defer func() { _ = recover() }()
			cmdNudgeDrainWithFormat([]string{target.sessionID}, true, "", &stdout, io.Discard)
		}()
		return stdout.String()
	}
	if first := drain(); !stopped || !strings.Contains(first, bundleLine(0)) {
		t.Fatalf("first drain: stopped=%t output %q, want the nudge and then the stop", stopped, first)
	}
	expireNudgeLeases(t, target.cityPath)
	if second := drain(); strings.Contains(second, bundleLine(0)) {
		t.Fatalf("the next prompt shows the nudge again: %q", second)
	}
	state, err := nudgequeue.LoadState(target.cityPath)
	if err != nil || len(state.Deliveries) != 1 || len(state.DeliveredShadows) != 1 {
		t.Fatalf("deliveries=%d owed=%d err=%v, want one delivery with its bead still to be closed", len(state.Deliveries), len(state.DeliveredShadows), err)
	}
}

// readyWaitCity is a store with one session and one ready wait on it.
func readyWaitCity(t *testing.T) (string, *beads.MemStore, string) {
	t.Helper()
	store := beads.NewMemStore()
	session, err := store.Create(beads.Bead{
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name":       "worker",
			"agent_name":         "worker",
			"continuation_epoch": "1",
			"state":              string(sessionpkg.StateActive),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	wait, err := store.Create(beads.Bead{
		Type:   waitBeadType,
		Labels: []string{waitBeadLabel, "session:" + session.ID},
		Metadata: map[string]string{
			"session_id":       session.ID,
			"session_name":     "worker",
			"kind":             "deps",
			"state":            waitStateReady,
			"dep_ids":          "gc-1",
			"dep_mode":         "all",
			"registered_epoch": "1",
			"delivery_attempt": "1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return t.TempDir(), store, wait.ID
}

// A wait's reminder is queued by its wait, which learns from the queue or from
// the reminder's bead that it was delivered. It must learn it for every
// delivered outcome, also while the bead cannot be written: a wait that stays
// ready queues the same reminder again.
func TestDeliveredWaitReminderEndsItsWait(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome string
		outage  storeOutage
	}{
		{"delivered", "injected", storeOutage{}},
		{"delivered through a hook", "accepted_for_injection", storeOutage{}},
		{"delivered, turn not observed", "injected_unobserved", storeOutage{}},
		{"delivered, bead update fails", "injected", storeOutage{update: true}},
		{"delivered, bead close fails", "injected", storeOutage{close: true}},
		{"delivered, turn not observed, bead update fails", "injected_unobserved", storeOutage{update: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quietNudgeWarnings(t)
			cityPath, store, waitID := readyWaitCity(t)
			previous := openOwnedNudgeBeadStore
			openOwnedNudgeBeadStore = func(string) (beads.NudgesStore, beads.Store) {
				failing := outageStore{Store: store, outage: &tc.outage}
				return beads.NudgesStore{Store: failing}, failing
			}
			t.Cleanup(func() { openOwnedNudgeBeadStore = previous })
			dispatch := func() {
				t.Helper()
				if err := dispatchReadyWaitNudges(cityPath, store, nil, time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
			}
			dispatch()
			claimed, err := claimDueWorkerNudges(cityPath)
			if err != nil || len(claimed) != 1 || claimed[0].Source != "wait" {
				t.Fatalf("claimed = %+v, %v, want the wait's reminder", claimed, err)
			}
			if err := recordNudgeDelivery(cityPath, queuedNudgeIDs(claimed), tc.outcome, "provider-nudge-return", ""); err != nil {
				t.Fatalf("recording the delivery: %v", err)
			}

			dispatch()

			state, err := nudgequeue.LoadState(cityPath)
			if err != nil || len(state.Pending)+len(state.InFlight) != 0 {
				t.Fatalf("queue: pending=%d inFlight=%d err=%v, want the delivered reminder not queued again", len(state.Pending), len(state.InFlight), err)
			}
			wait, err := store.Get(waitID)
			if err != nil {
				t.Fatal(err)
			}
			if wait.Metadata["state"] != waitStateClosed || wait.Metadata["commit_boundary"] != "provider-nudge-return" {
				t.Fatalf("wait state = %q, boundary = %q, want it closed by the delivery", wait.Metadata["state"], wait.Metadata["commit_boundary"])
			}
		})
	}
}

// owedBeadCity is a city whose bead store is down for writes when one delivered
// nudge is recorded, so that the nudge's bead is still to be closed.
type owedBeadCity struct {
	path   string
	store  *beads.MemStore
	outage *storeOutage
	nudge  string
	// writesUnderLock counts the bead writes made while the queue's lock was held.
	writesUnderLock int
}

func newOwedBeadCity(t *testing.T) *owedBeadCity {
	t.Helper()
	city := &owedBeadCity{path: t.TempDir(), store: beads.NewMemStore(), outage: &storeOutage{update: true}}
	previous := openOwnedNudgeBeadStore
	openOwnedNudgeBeadStore = func(string) (beads.NudgesStore, beads.Store) {
		store := city.nudges(t)
		return store, store.Store
	}
	t.Cleanup(func() { openOwnedNudgeBeadStore = previous })
	item := newQueuedNudge("worker", bundleLine(0), time.Now().Add(-time.Minute))
	city.nudge = item.ID
	if err := enqueueQueuedNudgeWithStore(city.path, beads.NudgesStore{Store: city.store}, item); err != nil {
		t.Fatal(err)
	}
	if claimed, err := claimDueWorkerNudges(city.path); err != nil || len(claimed) != 1 {
		t.Fatalf("claimed = %v, %v", claimed, err)
	}
	if err := ackQueuedNudges(city.path, []string{item.ID}); err != nil {
		t.Fatalf("recording the delivery: %v", err)
	}
	return city
}

func (c *owedBeadCity) nudges(t *testing.T) beads.NudgesStore {
	return beads.NudgesStore{Store: outageStore{Store: c.store, outage: c.outage, onWrite: func() {
		lock, err := os.OpenFile(nudgequeue.LockPath(c.path), os.O_RDWR, 0)
		if err != nil {
			t.Error(err)
			return
		}
		defer lock.Close() //nolint:errcheck // test file
		if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			c.writesUnderLock++
		}
	}}}
}

func (c *owedBeadCity) bead(t *testing.T) nudgequeue.NudgeShadow {
	t.Helper()
	found, ok, err := nudgequeue.NewStore(beads.NudgesStore{Store: c.store}).FindIncludingTerminal(c.nudge)
	if err != nil || !ok {
		t.Fatalf("finding the nudge's bead: %v, %v", ok, err)
	}
	return found
}

func (c *owedBeadCity) sweep(t *testing.T, now time.Time) {
	t.Helper()
	cr := &CityRuntime{
		cityPath: c.path, cityName: "test-city", cfg: &config.City{Workspace: config.Workspace{Name: "test-city"}},
		standaloneCityStore: c.nudges(t).Store, stdout: io.Discard, stderr: io.Discard, logPrefix: "gc test",
	}
	cr.runNudgeMailSweepWatchdog(now)
}

func (c *owedBeadCity) owed(t *testing.T) int {
	t.Helper()
	state, err := nudgequeue.LoadState(c.path)
	if err != nil {
		t.Fatal(err)
	}
	return len(state.DeliveredShadows)
}

// The controller's sweep closes the bead of a delivered nudge once the store
// takes writes again, with the outcome of the delivery. Until then the bead is
// not swept as stale, and no bead is written while the queue is locked: a store
// that hangs would keep every other process from recording its deliveries.
func TestControllerClosesTheBeadOfADeliveredNudge(t *testing.T) {
	warnings := quietNudgeWarnings(t)
	city := newOwedBeadCity(t)
	if !strings.Contains(warnings.String(), city.nudge) {
		t.Errorf("warnings = %q, want the bead that could not be closed", warnings.String())
	}
	later := time.Now().Add(time.Hour)
	city.sweep(t, later)
	if got := city.bead(t); !got.Open || got.State != "queued" || city.owed(t) != 1 {
		t.Fatalf("while the store is down: bead %+v, owed %d, want it open and still owed", got, city.owed(t))
	}
	state, err := nudgequeue.LoadState(city.path)
	if err != nil {
		t.Fatal(err)
	}
	healthy := beads.NudgesStore{Store: city.store}
	if _, err := sweepStaleNudgeMail(healthy, beads.MailStore{Store: city.store}, &state, later, nudgeMailSweepDefaultNudgeTTL, 0, 0); err != nil {
		t.Fatal(err)
	}
	if got := city.bead(t); !got.Open {
		t.Fatalf("the sweep of stale beads closed %+v, want it left to be closed as delivered", got)
	}
	city.outage.update = false
	if _, err := claimDueWorkerNudges(city.path); err != nil {
		t.Fatal(err)
	}
	city.sweep(t, later)
	if got := city.bead(t); got.Open || got.State != "injected" || got.CommitBoundary != "provider-nudge-return" || city.owed(t) != 0 {
		t.Fatalf("after the store recovered: bead %+v, owed %d, want it closed as delivered", got, city.owed(t))
	}
	if city.writesUnderLock != 0 {
		t.Fatalf("%d bead writes were made while the queue was locked", city.writesUnderLock)
	}
}

// A bead that cannot be closed for a week is given up to the stale sweep, so
// the list cannot grow without end.
func TestControllerGivesUpABeadItCannotClose(t *testing.T) {
	quietNudgeWarnings(t)
	city := newOwedBeadCity(t)
	city.sweep(t, time.Now().Add(nudgequeue.DeadLetterRetention-time.Hour))
	if city.owed(t) != 1 {
		t.Fatal("given up before a week had passed")
	}
	city.sweep(t, time.Now().Add(nudgequeue.DeadLetterRetention+time.Hour))
	if city.owed(t) != 0 {
		t.Fatal("still owed after a week")
	}
}

// One bead that cannot be closed, or takes all the time there is, does not keep
// the others open: the next pass starts with them.
func TestABeadThatCannotBeClosedGoesLast(t *testing.T) {
	cityPath := t.TempDir()
	now := time.Now()
	shadows := []nudgequeue.DeliveredShadow{
		{ID: "n-stuck", BeadID: "gc-stuck", Outcome: "injected", DeliveredAt: now},
		{ID: "n-other", BeadID: "gc-other", Outcome: "injected", DeliveredAt: now},
	}
	if err := nudgequeue.WithState(cityPath, func(state *nudgeQueueState) error {
		state.OweDeliveredShadows(shadows)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	front := nudgequeue.NewStore(beads.NudgesStore{Store: &failingTerminalNudgeStore{MemStore: beads.NewMemStore(), failID: "gc-stuck"}})
	if _, err := closeOwedNudgeShadows(cityPath, front, shadows[:1], now, 0); err == nil {
		t.Fatal("a bead that could not be closed was reported as closed")
	}
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil || len(state.DeliveredShadows) != 2 || state.DeliveredShadows[0].ID != "n-other" {
		t.Fatalf("still owed: %+v, %v, want both, the failing one last", state.DeliveredShadows, err)
	}
}

// gc is replaced on disk while the controller of the version before goes on
// running. It does not know the queue's list of delivered nudges and learns of
// the delivery from the reminder's bead alone, so the hook that delivers a
// wait's reminder closes that bead itself.
func TestHookDeliveredWaitEndsUnderAnOlderController(t *testing.T) {
	store, target := textDrainSession(t)
	wait, err := store.Create(beads.Bead{
		Type:   waitBeadType,
		Labels: []string{waitBeadLabel, "session:" + target.sessionID},
		Metadata: map[string]string{
			"session_id":       target.sessionID,
			"session_name":     target.sessionName,
			"kind":             "deps",
			"state":            waitStateReady,
			"dep_ids":          "gc-1",
			"dep_mode":         "all",
			"delivery_attempt": "1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dispatch := func() beads.Store {
		t.Helper()
		store, err := openCityStoreAt(target.cityPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := dispatchReadyWaitNudges(target.cityPath, store, nil, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		return store
	}
	dispatch()
	var stdout, stderr bytes.Buffer
	cmdNudgeDrainWithFormat([]string{target.sessionID}, true, "", &stdout, &stderr)
	if !strings.Contains(stdout.String(), "Wait satisfied") {
		t.Fatalf("drain: stdout=%q stderr=%q, want the wait's reminder", stdout.String(), stderr.String())
	}
	// What an older controller sees of the queue.
	if err := os.WriteFile(filepath.Join(filepath.Dir(nudgequeue.StatePath(target.cityPath)), "delivered.json"), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := dispatch().Get(wait.ID)
	if err != nil {
		t.Fatal(err)
	}
	state, err := nudgequeue.LoadState(target.cityPath)
	if err != nil || len(state.Pending) != 0 || after.Metadata["state"] != waitStateClosed {
		t.Fatalf("pending=%d wait=%q err=%v, want the wait ended and nothing queued again", len(state.Pending), after.Metadata["state"], err)
	}
}

// Pollers of the version before rewrite state.json with the fields they know.
// The record that a nudge was delivered is not lost with that.
func TestDeliveryOutlivesAnOlderWriter(t *testing.T) {
	quietNudgeWarnings(t)
	city := newOwedBeadCity(t)
	queue, err := os.ReadFile(nudgequeue.StatePath(city.path))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(queue), city.nudge) {
		t.Fatalf("state.json = %s, want the delivered nudge recorded where older writers do not write", queue)
	}
	if err := os.WriteFile(nudgequeue.StatePath(city.path), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if city.owed(t) != 1 {
		t.Fatal("the delivery's record is gone")
	}
}

// A poller that could not record a delivery records it with its next change to
// the queue, whatever that change is. A nudge that expires in the meantime is
// not reported as a dead letter: it was delivered.
func TestUnrecordedDeliveryDoesNotExpire(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	quietNudgeWarnings(t)
	cityPath := t.TempDir()
	store := beads.NewMemStore()
	target := queueBundle(t, cityPath, store)
	queueDir := filepath.Dir(nudgequeue.StatePath(cityPath))
	sp := &landingFake{Fake: runtime.NewFake(), landed: func() { _ = os.Chmod(queueDir, 0o500) }}
	t.Cleanup(func() { _ = os.Chmod(queueDir, 0o755) })
	if err := sp.Start(context.Background(), target.sessionName, runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	if delivered, err := tryDeliverQueuedNudgesByPoller(target, store, store, sp, 0, worker.LiveObservation{Running: true}); !delivered || err == nil {
		t.Fatalf("delivery = %t, %v, want it made and its record reported as failed", delivered, err)
	}
	if err := os.Chmod(queueDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := nudgequeue.WithState(cityPath, func(state *nudgeQueueState) error {
		for i := range state.InFlight {
			state.InFlight[i].ExpiresAt = time.Now().Add(-time.Second)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := runNudgeQueueMaintenanceSweep(cityPath, time.Now()); err != nil {
		t.Fatal(err)
	}
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil || len(state.InFlight)+len(state.Pending)+len(state.Dead) != 0 {
		t.Fatalf("queue: pending=%d inFlight=%d dead=%d err=%v, want the bundle recorded as delivered", len(state.Pending), len(state.InFlight), len(state.Dead), err)
	}
}

// A withdrawal is not a delivery. While it cannot be written, the nudges it
// shares a paste with stay undelivered, as before.
func TestFailedWithdrawalStillHoldsTheBundle(t *testing.T) {
	quietNudgeWarnings(t)
	cityPath := t.TempDir()
	store := outageStore{Store: beads.NewMemStore(), outage: &storeOutage{update: true}}
	previous := openOwnedNudgeBeadStore
	openOwnedNudgeBeadStore = func(string) (beads.NudgesStore, beads.Store) {
		return beads.NudgesStore{Store: store}, store
	}
	t.Cleanup(func() { openOwnedNudgeBeadStore = previous })
	item := newQueuedNudge("worker", bundleLine(0), time.Now().Add(-time.Minute))
	if err := enqueueQueuedNudgeWithStore(cityPath, beads.NudgesStore{Store: store}, item); err != nil {
		t.Fatal(err)
	}
	if err := terminalizeBlockedQueuedNudges(cityPath, map[string][]queuedNudge{"mail-already-read": {item}}); err == nil {
		t.Fatal("a withdrawal whose bead cannot be written reported success")
	}
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil || len(state.Pending) != 1 {
		t.Fatalf("pending = %d, %v, want the nudge kept", len(state.Pending), err)
	}
}
