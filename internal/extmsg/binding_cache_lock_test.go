package extmsg

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

type countingListStore struct {
	*beads.MemStore
	mu          sync.Mutex
	listCalls   int
	listQueries []beads.ListQuery
}

func newCountingListStore() *countingListStore {
	return &countingListStore{MemStore: beads.NewMemStore()}
}

func (s *countingListStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	s.mu.Lock()
	s.listCalls++
	s.listQueries = append(s.listQueries, query)
	s.mu.Unlock()
	return s.MemStore.List(query)
}

func (s *countingListStore) ListByLabel(label string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.mu.Lock()
	s.listCalls++
	s.mu.Unlock()
	return s.MemStore.ListByLabel(label, limit, opts...)
}

func (s *countingListStore) resetListCount() {
	s.mu.Lock()
	s.listCalls = 0
	s.listQueries = nil
	s.mu.Unlock()
}

func (s *countingListStore) listCount() (int, []beads.ListQuery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]beads.ListQuery, len(s.listQueries))
	copy(out, s.listQueries)
	return s.listCalls, out
}

func newPrimedCachedServices(t *testing.T) (*countingListStore, *beads.CachingStore, Services) {
	t.Helper()
	backing := newCountingListStore()
	cache := beads.NewCachingStoreForTest(backing, nil)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}
	return backing, cache, NewServices(cache)
}

type stubInboundAdapter struct {
	*stubAdapter
	msg ExternalInboundMessage
}

func (a *stubInboundAdapter) VerifyAndNormalizeInbound(_ context.Context, _ InboundPayload) (*ExternalInboundMessage, error) {
	copyMsg := a.msg
	return &copyMsg, nil
}

type blockingListStore struct {
	*beads.MemStore
	blockNext atomic.Bool
	entered   chan struct{}
	release   chan struct{}
}

func newBlockingListStore() *blockingListStore {
	return &blockingListStore{
		MemStore: beads.NewMemStore(),
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
}

func (s *blockingListStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if s.blockNext.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
	return s.MemStore.List(query)
}

func lockPoolRefs(pool *bindingLockPool, key string) int {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	entry := pool.locks[key]
	if entry == nil {
		return 0
	}
	return entry.refs
}

func waitForLockPoolRefs(t *testing.T, pool *bindingLockPool, key string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if lockPoolRefs(pool, key) == want {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("lockPoolRefs(%q) = %d, want %d before timeout", key, lockPoolRefs(pool, key), want)
}

func TestResolveByConversation_UsesCacheWithoutBackingList(t *testing.T) {
	freezeTestClock(t)
	ctx := context.Background()
	backing, _, fabric := newPrimedCachedServices(t)
	ref := testConversationRef()

	// Create closed binding history (gen 1) and an active replacement (gen 2).
	gen1, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-a",
		Now:          testNow(),
	})
	if err != nil {
		t.Fatalf("Bind(gen1): %v", err)
	}
	if gen1.BindingGeneration != 1 {
		t.Fatalf("gen1.BindingGeneration = %d, want 1", gen1.BindingGeneration)
	}
	if _, err := fabric.Bindings.Unbind(ctx, testControllerCaller(), UnbindInput{
		Conversation: &ref,
		Now:          testNow().Add(time.Second),
	}); err != nil {
		t.Fatalf("Unbind(gen1): %v", err)
	}
	gen2, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-b",
		Now:          testNow().Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("Bind(gen2): %v", err)
	}
	if gen2.BindingGeneration != 2 {
		t.Fatalf("gen2.BindingGeneration = %d, want 2 (closed history must count)", gen2.BindingGeneration)
	}

	// Active binding resolution must stay completely in the cache.
	backing.resetListCount()
	active, err := fabric.Bindings.ResolveByConversation(ctx, ref)
	if err != nil {
		t.Fatalf("ResolveByConversation(active): %v", err)
	}
	if active == nil || active.SessionID != "sess-b" || active.BindingGeneration != 2 {
		t.Fatalf("ResolveByConversation(active) = %#v, want sess-b gen 2", active)
	}
	if calls, queries := backing.listCount(); calls != 0 {
		t.Fatalf("ResolveByConversation(active) made %d backing List calls (want 0): %+v", calls, queries)
	}

	// End the binding; resolving must return nil and still make zero backing List calls.
	if _, err := fabric.Bindings.Unbind(ctx, testControllerCaller(), UnbindInput{
		Conversation: &ref,
		Now:          testNow().Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("Unbind(gen2): %v", err)
	}
	backing.resetListCount()
	ended, err := fabric.Bindings.ResolveByConversation(ctx, ref)
	if err != nil {
		t.Fatalf("ResolveByConversation(ended): %v", err)
	}
	if ended != nil {
		t.Fatalf("ResolveByConversation(ended) = %#v, want nil", ended)
	}
	if calls, queries := backing.listCount(); calls != 0 {
		t.Fatalf("ResolveByConversation(ended) made %d backing List calls (want 0): %+v", calls, queries)
	}

	// Bind must still count closed history so generations stay monotonic.
	gen3, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-c",
		Now:          testNow().Add(4 * time.Second),
	})
	if err != nil {
		t.Fatalf("Bind(gen3): %v", err)
	}
	if gen3.BindingGeneration != 3 {
		t.Fatalf("gen3.BindingGeneration = %d, want 3 (closed history must count)", gen3.BindingGeneration)
	}
}

func TestHandleOutbound_UsesCacheWithoutBackingList(t *testing.T) {
	freezeTestClock(t)
	ctx := context.Background()
	backing, _, fabric := newPrimedCachedServices(t)
	ref := testConversationRef()

	adapter := newStubAdapter("stub", ref)
	reg := NewAdapterRegistry()
	reg.Register(AdapterKey{Provider: ref.Provider, AccountID: ref.AccountID}, adapter)
	deps := OutboundDeps{Services: fabric, Registry: reg}

	if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-a",
		Now:          testNow(),
	}); err != nil {
		t.Fatalf("Bind(gen1): %v", err)
	}
	if _, err := fabric.Bindings.Unbind(ctx, testControllerCaller(), UnbindInput{
		Conversation: &ref,
		Now:          testNow().Add(time.Second),
	}); err != nil {
		t.Fatalf("Unbind(gen1): %v", err)
	}
	binding, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-a",
		Now:          testNow().Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("Bind(gen2): %v", err)
	}

	backing.resetListCount()
	result, err := HandleOutbound(ctx, deps, testControllerCaller(), OutboundRequest{
		SessionID:    "sess-a",
		Conversation: ref,
		Text:         "cached outbound reply",
	})
	if err != nil {
		t.Fatalf("HandleOutbound(active): %v", err)
	}
	if !result.Receipt.Accepted() {
		t.Fatalf("Receipt.Delivered = false, want true")
	}
	if result.DeliveryContext == nil || result.DeliveryContext.BindingGeneration != binding.BindingGeneration {
		t.Fatalf("DeliveryContext = %#v, want gen %d", result.DeliveryContext, binding.BindingGeneration)
	}
	if result.TranscriptEntry == nil {
		t.Fatalf("TranscriptEntry = nil, want appended")
	}
	if len(adapter.publishs) != 1 {
		t.Fatalf("adapter publishes = %d, want 1", len(adapter.publishs))
	}
	if calls, queries := backing.listCount(); calls != 0 {
		t.Fatalf("HandleOutbound(active) made %d backing List calls (want 0): %+v", calls, queries)
	}

	// After unbind, HandleOutbound must reject with no active binding and zero backing List calls.
	if _, err := fabric.Bindings.Unbind(ctx, testControllerCaller(), UnbindInput{
		Conversation: &ref,
		Now:          testNow().Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("Unbind(gen2): %v", err)
	}
	backing.resetListCount()
	_, err = HandleOutbound(ctx, deps, testControllerCaller(), OutboundRequest{
		SessionID:    "sess-a",
		Conversation: ref,
		Text:         "after unbind",
	})
	if err == nil || !strings.Contains(err.Error(), "no active binding for conversation") {
		t.Fatalf("HandleOutbound(ended) err = %v, want no active binding", err)
	}
	if len(adapter.publishs) != 1 {
		t.Fatalf("adapter publishes = %d, want still 1", len(adapter.publishs))
	}
	if calls, queries := backing.listCount(); calls != 0 {
		t.Fatalf("HandleOutbound(ended) made %d backing List calls (want 0): %+v", calls, queries)
	}
}

func TestHandleInbound_UsesCacheWithoutBackingList(t *testing.T) {
	freezeTestClock(t)
	ctx := context.Background()
	backing, _, fabric := newPrimedCachedServices(t)
	ref := testConversationRef()

	inboundMsg := ExternalInboundMessage{
		Conversation:      ref,
		ProviderMessageID: "msg-in-1",
		Actor:             ExternalActor{ID: "user-1", DisplayName: "User One"},
		Text:              "inbound message",
		ReceivedAt:        testNow(),
	}
	adapter := &stubInboundAdapter{
		stubAdapter: newStubAdapter("stub-in", ref),
		msg:         inboundMsg,
	}
	key := AdapterKey{Provider: ref.Provider, AccountID: ref.AccountID}
	reg := NewAdapterRegistry()
	reg.Register(key, adapter)
	deps := InboundDeps{Services: fabric, Registry: reg}

	if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-a",
		Now:          testNow(),
	}); err != nil {
		t.Fatalf("Bind(gen1): %v", err)
	}
	if _, err := fabric.Bindings.Unbind(ctx, testControllerCaller(), UnbindInput{
		Conversation: &ref,
		Now:          testNow().Add(time.Second),
	}); err != nil {
		t.Fatalf("Unbind(gen1): %v", err)
	}
	if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-a",
		Now:          testNow().Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("Bind(gen2): %v", err)
	}

	backing.resetListCount()
	res, err := HandleInbound(ctx, deps, key, InboundPayload{Body: []byte("raw")})
	if err != nil {
		t.Fatalf("HandleInbound(active): %v", err)
	}
	if res.Binding == nil || res.TargetSessionID != "sess-a" || res.Binding.BindingGeneration != 2 {
		t.Fatalf("HandleInbound(active) = %#v, want sess-a gen 2", res)
	}
	if res.TranscriptEntry == nil {
		t.Fatalf("HandleInbound(active) TranscriptEntry = nil, want entry")
	}
	if calls, queries := backing.listCount(); calls != 0 {
		t.Fatalf("HandleInbound(active) made %d backing List calls (want 0): %+v", calls, queries)
	}

	// Pre-normalized inbound path must also stay completely in cache.
	backing.resetListCount()
	msg2 := inboundMsg
	msg2.ProviderMessageID = "msg-in-2"
	msg2.ReceivedAt = testNow().Add(3 * time.Second)
	res2, err := HandleInboundNormalized(ctx, deps, msg2)
	if err != nil {
		t.Fatalf("HandleInboundNormalized(active): %v", err)
	}
	if res2.Binding == nil || res2.TargetSessionID != "sess-a" {
		t.Fatalf("HandleInboundNormalized(active) = %#v, want sess-a", res2)
	}
	if calls, queries := backing.listCount(); calls != 0 {
		t.Fatalf("HandleInboundNormalized(active) made %d backing List calls (want 0): %+v", calls, queries)
	}

	// After unbind, HandleInbound must see no active binding and make zero backing List calls.
	if _, err := fabric.Bindings.Unbind(ctx, testControllerCaller(), UnbindInput{
		Conversation: &ref,
		Now:          testNow().Add(4 * time.Second),
	}); err != nil {
		t.Fatalf("Unbind(gen2): %v", err)
	}
	backing.resetListCount()
	adapter.msg.ProviderMessageID = "msg-in-3"
	resEnded, err := HandleInbound(ctx, deps, key, InboundPayload{Body: []byte("raw")})
	if err != nil {
		t.Fatalf("HandleInbound(ended): %v", err)
	}
	if resEnded.Binding != nil || resEnded.TargetSessionID != "" {
		t.Fatalf("HandleInbound(ended) = %#v, want unrouted", resEnded)
	}
	if calls, queries := backing.listCount(); calls != 0 {
		t.Fatalf("HandleInbound(ended) made %d backing List calls (want 0): %+v", calls, queries)
	}
}

func TestReassignSessionBindings_UsesCacheWithoutBackingList(t *testing.T) {
	freezeTestClock(t)
	ctx := context.Background()
	backing, cache, fabric := newPrimedCachedServices(t)
	ref := testConversationRef()

	// Closed binding for sess-new must NOT be treated as an active duplicate.
	if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-new",
		Now:          testNow(),
	}); err != nil {
		t.Fatalf("Bind(sess-new): %v", err)
	}
	if _, err := fabric.Bindings.Unbind(ctx, testControllerCaller(), UnbindInput{
		Conversation: &ref,
		Now:          testNow().Add(time.Second),
	}); err != nil {
		t.Fatalf("Unbind(sess-new): %v", err)
	}
	if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-old",
		Now:          testNow().Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("Bind(sess-old): %v", err)
	}

	backing.resetListCount()
	if err := ReassignSessionBindings(ctx, cache, "sess-old", "sess-new", testNow().Add(3*time.Second)); err != nil {
		t.Fatalf("ReassignSessionBindings: %v", err)
	}
	if calls, queries := backing.listCount(); calls != 0 {
		t.Fatalf("ReassignSessionBindings made %d backing List calls (want 0): %+v", calls, queries)
	}
	active, err := fabric.Bindings.ResolveByConversation(ctx, ref)
	if err != nil {
		t.Fatalf("ResolveByConversation: %v", err)
	}
	if active == nil || active.SessionID != "sess-new" {
		t.Fatalf("ResolveByConversation = %#v, want sess-new", active)
	}
}

func TestUpsertParticipant_UsesCacheWithoutBackingList(t *testing.T) {
	freezeTestClock(t)
	ctx := context.Background()
	backing, cache, fabric := newPrimedCachedServices(t)
	ref := testConversationRef()

	sessA, err := cache.Create(beads.Bead{
		Title:  "sess-a",
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "agent-a",
		},
	})
	if err != nil {
		t.Fatalf("Create(sessA): %v", err)
	}
	sessB, err := cache.Create(beads.Bead{
		Title:  "sess-b",
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "agent-b",
		},
	})
	if err != nil {
		t.Fatalf("Create(sessB): %v", err)
	}

	group, err := fabric.Groups.EnsureGroup(ctx, testControllerCaller(), EnsureGroupInput{
		RootConversation: ref,
		Mode:             GroupModeLauncher,
	})
	if err != nil {
		t.Fatalf("EnsureGroup: %v", err)
	}
	if _, err := fabric.Groups.UpsertParticipant(ctx, testControllerCaller(), UpsertParticipantInput{
		GroupID:   group.ID,
		Handle:    "alpha",
		SessionID: sessA.ID,
	}); err != nil {
		t.Fatalf("UpsertParticipant(initial): %v", err)
	}
	if err := fabric.Groups.RemoveParticipant(ctx, testControllerCaller(), RemoveParticipantInput{
		GroupID: group.ID,
		Handle:  "alpha",
	}); err != nil {
		t.Fatalf("RemoveParticipant: %v", err)
	}

	// Re-adding a previously removed handle and updating an active handle must stay in cache.
	backing.resetListCount()
	added, err := fabric.Groups.UpsertParticipant(ctx, testControllerCaller(), UpsertParticipantInput{
		GroupID:   group.ID,
		Handle:    "alpha",
		SessionID: sessB.ID,
	})
	if err != nil {
		t.Fatalf("UpsertParticipant(re-add): %v", err)
	}
	if added.SessionID != sessB.ID {
		t.Fatalf("UpsertParticipant(re-add).SessionID = %q, want %q", added.SessionID, sessB.ID)
	}
	updated, err := fabric.Groups.UpsertParticipant(ctx, testControllerCaller(), UpsertParticipantInput{
		GroupID:   group.ID,
		Handle:    "alpha",
		SessionID: sessA.ID,
	})
	if err != nil {
		t.Fatalf("UpsertParticipant(update): %v", err)
	}
	if updated.ID != added.ID || updated.SessionID != sessA.ID {
		t.Fatalf("UpsertParticipant(update) = %#v, want ID %q SessionID %q", updated, added.ID, sessA.ID)
	}
	if calls, queries := backing.listCount(); calls != 0 {
		t.Fatalf("UpsertParticipant made %d backing List calls (want 0): %+v", calls, queries)
	}
}

func TestBindingLock_ContextCancellationAndReleaseHandover(t *testing.T) {
	freezeTestClock(t)
	store := newBlockingListStore()
	fabric := NewServices(store)
	locks := sharedBindingLockPool(store)
	ref := testConversationRef()
	key := conversationLockKey(ref)

	if _, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-a",
		Now:          testNow(),
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	// Ensure release is always closed on exit so no goroutine leaks if a sub-assertion fails.
	var releaseOnce sync.Once
	releaseHolder := func() {
		releaseOnce.Do(func() { close(store.release) })
	}
	defer releaseHolder()

	// Caller 1 acquires the conversation lock and pauses inside store.List.
	store.blockNext.Store(true)
	type resolveResult struct {
		rec *SessionBindingRecord
		err error
	}
	holderDone := make(chan resolveResult, 1)
	go func() {
		rec, err := fabric.Bindings.ResolveByConversation(context.Background(), ref)
		holderDone <- resolveResult{rec: rec, err: err}
	}()
	select {
	case <-store.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for holder to enter store.List")
	}

	// Caller 2 queues behind Caller 1, then cancels its context while Caller 1 holds the lock.
	ctxCancel, cancel := context.WithCancel(context.Background())
	canceledDone := make(chan resolveResult, 1)
	go func() {
		rec, err := fabric.Bindings.ResolveByConversation(ctxCancel, ref)
		canceledDone <- resolveResult{rec: rec, err: err}
	}()
	waitForLockPoolRefs(t, locks, key, 2)
	cancel()

	select {
	case res := <-canceledDone:
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("canceled waiter err = %v, want context.Canceled", res.err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("canceled waiter blocked behind held binding lock instead of returning context.Canceled")
	}
	waitForLockPoolRefs(t, locks, key, 1)

	// Caller 2b queues with a short deadline and must return context.DeadlineExceeded while held.
	ctxTimeout, cancelTimeout := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelTimeout()
	timeoutDone := make(chan resolveResult, 1)
	go func() {
		rec, err := fabric.Bindings.ResolveByConversation(ctxTimeout, ref)
		timeoutDone <- resolveResult{rec: rec, err: err}
	}()
	select {
	case res := <-timeoutDone:
		if !errors.Is(res.err, context.DeadlineExceeded) {
			t.Fatalf("deadline waiter err = %v, want context.DeadlineExceeded", res.err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("deadline waiter blocked behind held binding lock instead of returning context.DeadlineExceeded")
	}
	waitForLockPoolRefs(t, locks, key, 1)

	// Caller 3 waits with a live context and must acquire the lock once Caller 1 releases.
	waiterDone := make(chan resolveResult, 1)
	go func() {
		rec, err := fabric.Bindings.ResolveByConversation(context.Background(), ref)
		waiterDone <- resolveResult{rec: rec, err: err}
	}()
	waitForLockPoolRefs(t, locks, key, 2)

	releaseHolder()

	select {
	case res := <-holderDone:
		if res.err != nil || res.rec == nil || res.rec.SessionID != "sess-a" {
			t.Fatalf("holder result = (%#v, %v), want sess-a", res.rec, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for holder to finish")
	}
	select {
	case res := <-waiterDone:
		if res.err != nil || res.rec == nil || res.rec.SessionID != "sess-a" {
			t.Fatalf("waiting caller result = (%#v, %v), want sess-a", res.rec, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for queued waiter to acquire lock after release")
	}
	waitForLockPoolRefs(t, locks, key, 0)
}
