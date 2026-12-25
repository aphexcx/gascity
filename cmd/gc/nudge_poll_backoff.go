package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/nudgequeue"
)

const (
	// defaultNudgePollSlowStoreThreshold is the single-call store latency
	// above which the nudge poller treats the store as slow and backs off its
	// idle poll interval. On a healthy store a point lookup finishes in
	// milliseconds; calls at or above 2s indicate contention well before
	// external HTTP read deadlines expire.
	defaultNudgePollSlowStoreThreshold = 2 * time.Second

	// defaultNudgePollMaxBackoff bounds the backed-off idle poll interval so
	// dead-session checks still run promptly while the store stays slow.
	defaultNudgePollMaxBackoff = 30 * time.Second
)

var (
	// Test seams for cmdNudgePoll timing and backoff. Tests replacing these
	// package variables must stay serial.
	nudgePollClock              clock.Clock = clock.Real{}
	nudgePollSlowStoreThreshold             = defaultNudgePollSlowStoreThreshold
	nudgePollMaxBackoff                     = defaultNudgePollMaxBackoff
	nudgePollWaitFunc                       = waitNudgePollSleep
)

func nudgePollNow() time.Time {
	if nudgePollClock != nil {
		return nudgePollClock.Now()
	}
	return time.Now()
}

// nudgePollBackoff tracks the idle poll interval as store latency degrades and
// recovers. Slow store calls double the idle interval up to max; a fast store
// call returns it to base immediately.
type nudgePollBackoff struct {
	mu        sync.Mutex
	base      time.Duration
	max       time.Duration
	threshold time.Duration
	current   time.Duration
}

func newNudgePollBackoff(base, maxBackoff, threshold time.Duration) *nudgePollBackoff {
	if base <= 0 {
		base = defaultNudgePollInterval
	}
	if maxBackoff < base {
		maxBackoff = base
	}
	if threshold <= 0 {
		threshold = defaultNudgePollSlowStoreThreshold
	}
	return &nudgePollBackoff{
		base:      base,
		max:       maxBackoff,
		threshold: threshold,
		current:   base,
	}
}

func (b *nudgePollBackoff) RecordDuration(d time.Duration) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if d >= b.threshold {
		next := b.current * 2
		if next < b.base*2 {
			next = b.base * 2
		}
		if next > b.max {
			next = b.max
		}
		b.current = next
		return
	}
	b.current = b.base
}

func (b *nudgePollBackoff) Current() time.Duration {
	if b == nil {
		return defaultNudgePollInterval
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.current
}

func (b *nudgePollBackoff) BackedOff() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.current > b.base
}

// nudgePollStoreTimer captures the maximum single-call store duration across
// one poll tick so a slow read followed by a fast call in the same tick cannot
// prematurely reset backoff, and idle ticks with zero store calls leave backoff
// state unchanged.
type nudgePollStoreTimer struct {
	clk    clock.Clock
	mu     sync.Mutex
	saw    bool
	maxDur time.Duration
}

func newNudgePollStoreTimer(clk clock.Clock) *nudgePollStoreTimer {
	if clk == nil {
		clk = clock.Real{}
	}
	return &nudgePollStoreTimer{clk: clk}
}

func (t *nudgePollStoreTimer) BeginTick() {
	t.mu.Lock()
	t.saw = false
	t.maxDur = 0
	t.mu.Unlock()
}

func (t *nudgePollStoreTimer) record(start time.Time) {
	d := t.clk.Now().Sub(start)
	if d < 0 {
		d = 0
	}
	t.mu.Lock()
	t.saw = true
	if d > t.maxDur {
		t.maxDur = d
	}
	t.mu.Unlock()
}

func (t *nudgePollStoreTimer) EndTick() (bool, time.Duration) {
	t.mu.Lock()
	saw, d := t.saw, t.maxDur
	t.saw = false
	t.maxDur = 0
	t.mu.Unlock()
	return saw, d
}

// timedBeadStore wraps a beads.Store to record each call's duration into a
// nudgePollStoreTimer without altering store semantics.
type timedBeadStore struct {
	beads.Store
	timer *nudgePollStoreTimer
}

func wrapTimedBeadStore(store beads.Store, timer *nudgePollStoreTimer) beads.Store {
	if store == nil || timer == nil {
		return store
	}
	return &timedBeadStore{Store: store, timer: timer}
}

func (s *timedBeadStore) start() time.Time {
	return s.timer.clk.Now()
}

func (s *timedBeadStore) Create(b beads.Bead) (beads.Bead, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.Create(b)
}

func (s *timedBeadStore) Get(id string) (beads.Bead, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.Get(id)
}

func (s *timedBeadStore) Update(id string, opts beads.UpdateOpts) error {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.Update(id, opts)
}

func (s *timedBeadStore) Close(id string) error {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.Close(id)
}

func (s *timedBeadStore) Reopen(id string) error {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.Reopen(id)
}

func (s *timedBeadStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.CloseAll(ids, metadata)
}

func (s *timedBeadStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.List(query)
}

func (s *timedBeadStore) ListOpen(status ...string) ([]beads.Bead, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.ListOpen(status...)
}

func (s *timedBeadStore) Ready(query ...beads.ReadyQuery) ([]beads.Bead, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.Ready(query...)
}

func (s *timedBeadStore) Children(parentID string, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.Children(parentID, opts...)
}

func (s *timedBeadStore) ListByLabel(label string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.ListByLabel(label, limit, opts...)
}

func (s *timedBeadStore) ListByAssignee(assignee, status string, limit int) ([]beads.Bead, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.ListByAssignee(assignee, status, limit)
}

func (s *timedBeadStore) ListByMetadata(filters map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.ListByMetadata(filters, limit, opts...)
}

func (s *timedBeadStore) SetMetadata(id, key, value string) error {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.SetMetadata(id, key, value)
}

func (s *timedBeadStore) SetMetadataBatch(id string, kvs map[string]string) error {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.SetMetadataBatch(id, kvs)
}

func (s *timedBeadStore) SetLocalString(id, key, value string) error {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.SetLocalString(id, key, value)
}

func (s *timedBeadStore) GetLocalString(id, key string) (string, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.GetLocalString(id, key)
}

func (s *timedBeadStore) Tx(commitMsg string, fn func(tx beads.Tx) error) error {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.Tx(commitMsg, fn)
}

func (s *timedBeadStore) Delete(id string) error {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.Delete(id)
}

func (s *timedBeadStore) Ping() error {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.Ping()
}

func (s *timedBeadStore) DepAdd(issueID, dependsOnID, depType string) error {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.DepAdd(issueID, dependsOnID, depType)
}

func (s *timedBeadStore) DepRemove(issueID, dependsOnID string) error {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.DepRemove(issueID, dependsOnID)
}

func (s *timedBeadStore) DepList(id, direction string) ([]beads.Dep, error) {
	t0 := s.start()
	defer func() { s.timer.record(t0) }()
	return s.Store.DepList(id, direction)
}

func (s *timedBeadStore) CloseStore() error {
	return closeBeadStoreHandle(s.Store)
}

type nudgePollQueue struct {
	target             nudgeTarget
	stderr             io.Writer
	reportedHoldsError bool
}

// status keeps idle ticks queue-only. A due item needs a readable holds
// snapshot before it can be claimed. Report a persistent failure just once.
func (q *nudgePollQueue) status(now time.Time) (hasDue bool, nextDueAt time.Time) {
	state, err := nudgequeue.LoadQueueOnly(q.target.cityPath)
	if err != nil {
		return false, time.Time{}
	}
	due := func() (bool, time.Time) {
		err := nudgequeue.CheckHolds(q.target.cityPath)
		if err != nil && !q.reportedHoldsError {
			fmt.Fprintf(q.stderr, "gc nudge poll: %v\n", err) //nolint:errcheck
		}
		q.reportedHoldsError = err != nil
		return err == nil, time.Time{}
	}
	updateNext := func(at time.Time) {
		if !at.After(now) {
			return
		}
		if nextDueAt.IsZero() || at.Before(nextDueAt) {
			nextDueAt = at
		}
	}
	for _, item := range state.Pending {
		if !q.target.matchesQueueAgent(item.Agent) {
			continue
		}
		if item.DeliverAfter.IsZero() || !item.DeliverAfter.After(now) {
			return due()
		}
		updateNext(item.DeliverAfter)
	}
	for _, item := range state.InFlight {
		if !q.target.matchesQueueAgent(item.Agent) {
			continue
		}
		if item.LeaseUntil.IsZero() {
			continue
		}
		if item.LeaseUntil.Before(now) {
			return due()
		}
		updateNext(item.LeaseUntil)
	}
	return false, nextDueAt
}

// nudgePollIdleSleepDuration bounds an idle sleep so a future-dated nudge
// queued during backoff still wakes on time rather than waiting for the full
// backed-off interval. Remaining time is evaluated against now (after any
// runtime observation) so observation latency does not extend the deadline;
// a deadline already reached returns 0.
func nudgePollIdleSleepDuration(idleInterval time.Duration, nextDueAt, now time.Time) time.Duration {
	if !nextDueAt.IsZero() {
		remaining := nextDueAt.Sub(now)
		if remaining <= 0 {
			return 0
		}
		if remaining < idleInterval {
			return remaining
		}
	}
	return idleInterval
}

// nudgePollIdleObserveCadence returns the wall-clock ceiling between runtime
// liveness observations for an idle poller: nudgePollIdleObserveEvery
// configured intervals, or one backed-off interval when slow-store backoff
// exceeds that window.
func nudgePollIdleObserveCadence(interval, backoffInterval time.Duration) time.Duration {
	cadence := time.Duration(nudgePollIdleObserveEvery) * interval
	if backoffInterval > cadence {
		return backoffInterval
	}
	return cadence
}

// startNudgeQueueWatcher watches the city's nudges runtime directory so a
// poller sleeping in a backed-off idle interval wakes immediately when
// state.json (or holds.json) is atomically rewritten.
func startNudgeQueueWatcher(cityPath string) (<-chan struct{}, func()) {
	statePath := nudgequeue.StatePath(cityPath)
	dir := filepath.Dir(statePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, func() {}
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, func() {}
	}
	if err := watcher.Add(dir); err != nil {
		_ = watcher.Close()
		return nil, func() {}
	}
	lockBase := filepath.Base(nudgequeue.LockPath(cityPath))
	wakeSockBase := filepath.Base(nudgequeue.WakeSocketPath(cityPath))
	wakeCh := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		forwardNudgeQueueWatchEvents(watcher.Events, watcher.Errors, lockBase, wakeSockBase, wakeCh)
	}()
	stop := func() {
		_ = watcher.Close()
		<-done
	}
	return wakeCh, stop
}

func forwardNudgeQueueWatchEvents(events <-chan fsnotify.Event, errs <-chan error, lockBase, wakeSockBase string, wakeCh chan<- struct{}) {
	signalWake := func() {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	}
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return
			}
			base := filepath.Base(ev.Name)
			if base == lockBase || base == wakeSockBase {
				continue
			}
			// Wake on create/write/rename/remove inside the nudges
			// directory: atomic WriteFileAtomic creates a temp file and
			// renames it over state.json, which on kqueue can surface as a
			// temp-file remove/rename after replacement completes.
			if ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename|fsnotify.Remove) == 0 {
				continue
			}
			signalWake()
		case _, ok := <-errs:
			if !ok {
				return
			}
			// A watcher error (such as an inotify queue overflow) means an
			// event may have been dropped; wake so the poller re-checks the
			// queue instead of waiting out the full backoff interval.
			signalWake()
		}
	}
}

func drainNudgeWake(wakeCh <-chan struct{}) {
	if wakeCh == nil {
		return
	}
	for {
		select {
		case <-wakeCh:
		default:
			return
		}
	}
}

type nudgeQueueFileSig struct {
	info    os.FileInfo
	exists  bool
	modUnix int64
	size    int64
}

func (s nudgeQueueFileSig) equal(other nudgeQueueFileSig) bool {
	if s.exists != other.exists {
		return false
	}
	if !s.exists {
		return true
	}
	if s.info != nil && other.info != nil && !os.SameFile(s.info, other.info) {
		return false
	}
	return s.modUnix == other.modUnix && s.size == other.size
}

func nudgeQueueFileSignature(path string) nudgeQueueFileSig {
	info, err := os.Stat(path)
	if err != nil {
		return nudgeQueueFileSig{}
	}
	return nudgeQueueFileSig{
		info:    info,
		exists:  true,
		modUnix: info.ModTime().UnixNano(),
		size:    info.Size(),
	}
}

func waitNudgePollSleep(waitDur time.Duration, wakeCh <-chan struct{}, fallbackInterval time.Duration, statePath string, prevSig nudgeQueueFileSig) bool {
	if waitDur <= 0 {
		return false
	}
	checkStat := fallbackInterval > 0 && statePath != ""
	if checkStat && !nudgeQueueFileSignature(statePath).equal(prevSig) {
		return true
	}
	stepDur := waitDur
	if checkStat && fallbackInterval < stepDur {
		stepDur = fallbackInterval
	}
	remaining := waitDur
	for remaining > 0 {
		step := stepDur
		if remaining < step {
			step = remaining
		}
		timer := time.NewTimer(step)
		if wakeCh != nil {
			select {
			case <-wakeCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return true
			case <-timer.C:
			}
		} else {
			<-timer.C
		}
		remaining -= step
		if remaining > 0 && checkStat && !nudgeQueueFileSignature(statePath).equal(prevSig) {
			return true
		}
	}
	return false
}
