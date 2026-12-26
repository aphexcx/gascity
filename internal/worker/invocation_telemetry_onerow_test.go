package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/pricing"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sessionlog"
	"github.com/gastownhall/gascity/internal/usage"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// The tests in this file pin "one model request is one row in usage.jsonl".
// They count RAW rows in the sink file, never usage.ReadFacts: ReadFacts
// collapses repeats by IdempotencyKey, so it cannot see a duplicate row, and
// every other reader of the file counts each row it finds.

// oneRowFixture is a started keyed claude session whose prompt-op seam and
// live-lane sweep both write to one LocalSink, the shape of an awake named
// session that receives prompt ops while the controller sweeps it.
type oneRowFixture struct {
	factory  *Factory
	handle   *SessionHandle
	store    beads.Store
	id       string
	slugDir  string
	sinkPath string
	live     liveLaneSim
}

func newOneRowFixture(t *testing.T) *oneRowFixture {
	t.Helper()
	searchBase := t.TempDir()
	workDir := t.TempDir()
	sinkPath := filepath.Join(t.TempDir(), "usage.jsonl")

	store := beads.NewMemStore()
	factory, err := NewFactory(FactoryConfig{
		Store:       store,
		Provider:    runtime.NewFake(),
		SearchPaths: []string{searchBase},
		UsageSink:   usage.NewLocalSink(sinkPath),
		// The keyed start's stale-key probe has nothing to detect on the fake runtime.
		StaleKeyDetectionWaiter: func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	h, err := factory.Session(SessionSpec{
		Profile:  ProfileClaudeTmuxCLI,
		Template: "probe",
		Title:    "Probe",
		Command:  "claude",
		WorkDir:  workDir,
		Provider: "claude",
		// Generate & Pass: the session gets a provider session key at create,
		// the way gc launches claude with --session-id.
		Resume:   sessionpkg.ProviderResume{ResumeFlag: "--resume", ResumeStyle: "flag", SessionIDFlag: "--session-id"},
		Metadata: map[string]string{"agent_name": "probe"},
	})
	if err != nil {
		t.Fatalf("Session: %v", err)
	}
	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if b, err := store.Get(h.sessionID); err != nil || b.Metadata["session_key"] == "" {
		t.Fatalf("fixture session must carry a session_key (err=%v)", err)
	}
	slugDir := filepath.Join(searchBase, sessionlog.ProjectSlug(workDir))
	if err := os.MkdirAll(slugDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", slugDir, err)
	}
	fx := &oneRowFixture{
		factory:  factory,
		handle:   h,
		store:    store,
		id:       h.sessionID,
		slugDir:  slugDir,
		sinkPath: sinkPath,
	}
	fx.live = liveLaneSim{factory: factory, store: store, id: h.sessionID}
	return fx
}

// sessionKey returns the provider session key the bead carries now.
func (fx *oneRowFixture) sessionKey(t *testing.T) string {
	t.Helper()
	b, err := fx.store.Get(fx.id)
	if err != nil {
		t.Fatal(err)
	}
	return b.Metadata["session_key"]
}

// transcript returns the path of the transcript a provider session key names.
func (fx *oneRowFixture) transcript(key string) string {
	return filepath.Join(fx.slugDir, key+".jsonl")
}

// rotateConversation stamps a new provider session key on the bead, as a
// restart into a fresh conversation does, BEFORE the provider has written that
// conversation's transcript.
func (fx *oneRowFixture) rotateConversation(t *testing.T, newKey string) {
	t.Helper()
	if err := fx.store.SetMetadata(fx.id, "session_key", newKey); err != nil {
		t.Fatal(err)
	}
}

// promptOp runs one prompt operation; its return path records the
// prompt-op seam's model usage.
func (fx *oneRowFixture) promptOp(t *testing.T) {
	t.Helper()
	if _, err := fx.handle.Message(context.Background(), MessageRequest{Text: "next"}); err != nil {
		t.Fatalf("Message: %v", err)
	}
}

// liveLaneSim drives the controller's live model-usage lane the way
// cmd/gc's sweepLiveSessionModelUsage does: it resolves the transcript once per
// conversation (memo keyed by the bead's session_key), keeps that path until
// the key changes, and sweeps the memoized path on every pass. An unresolved
// discovery leaves the memo empty so a later pass rediscovers.
type liveLaneSim struct {
	factory *Factory
	store   beads.Store
	id      string
	memoKey string
	path    string
}

func (l *liveLaneSim) pass(t *testing.T) {
	t.Helper()
	b, err := l.store.Get(l.id)
	if err != nil {
		t.Fatal(err)
	}
	if key := b.Metadata["session_key"]; key != l.memoKey {
		l.memoKey, l.path = key, ""
	}
	now := time.Now().UTC()
	if l.path == "" {
		l.path, _ = l.factory.DiscoverSweepTranscript(l.id, b.Metadata, now)
	}
	if l.path == "" {
		return
	}
	if _, _, err := l.factory.SweepSessionModelUsageAtPath(context.Background(), l.id, b.Metadata, l.path, now); err != nil {
		t.Fatalf("SweepSessionModelUsageAtPath: %v", err)
	}
}

// rawModelRows reads the sink file line by line and returns the model rows per
// IdempotencyKey plus the total model-row count, counting every physical row.
func rawModelRows(t *testing.T, sinkPath string) (perKey map[string]int, total int) {
	t.Helper()
	perKey = make(map[string]int)
	file, err := os.Open(sinkPath)
	if os.IsNotExist(err) {
		return perKey, 0
	}
	if err != nil {
		t.Fatalf("open %s: %v", sinkPath, err)
	}
	defer file.Close() //nolint:errcheck // read-only test handle
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		var f usage.Fact
		if err := json.Unmarshal(scanner.Bytes(), &f); err != nil {
			t.Fatalf("malformed sink row %q: %v", scanner.Text(), err)
		}
		if f.Kind != usage.KindModel {
			continue
		}
		perKey[f.IdempotencyKey]++
		total++
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan %s: %v", sinkPath, err)
	}
	return perKey, total
}

// assertOneRowPerRequest fails when the sink holds any request more than once
// or a row count other than want.
func assertOneRowPerRequest(t *testing.T, sinkPath string, want int) {
	t.Helper()
	perKey, total := rawModelRows(t, sinkPath)
	for key, n := range perKey {
		if n != 1 {
			t.Errorf("idempotency_key %s written %d times, want 1", key, n)
		}
	}
	if total != want || len(perKey) != want {
		t.Fatalf("usage.jsonl holds %d model rows for %d requests, want %d rows for %d requests", total, len(perKey), want, want)
	}
}

// TestUsageLogRescanAfterConversationRotationWritesNoRow is the regression for
// the named session's ~3.8 rows per request. A restart into a fresh
// conversation stamps the new session_key before the provider writes that
// conversation's transcript. The live lane resolved the transcript in that gap,
// got the workdir's newest file — the PREVIOUS conversation — and kept it for
// the whole awake epoch. The prompt-op seam meanwhile resolved the new keyed
// transcript and moved the shared cursor into it. Every live pass then found a
// cursor that its pinned file did not contain, re-swept that whole
// already-recorded file, and moved the cursor back, so the next prompt op found
// a foreign cursor too: each alternation re-wrote every request of the previous
// conversation.
func TestUsageLogRescanAfterConversationRotationWritesNoRow(t *testing.T) {
	fx := newOneRowFixture(t)
	first := fx.sessionKey(t)
	writeWorkerTestJSONL(t, fx.transcript(first), []map[string]any{
		usageEntryWithMessageID("a1", "msg-a1", 100, 10, 0, 0),
		usageEntryWithMessageID("a2", "msg-a2", 100, 20, 0, 0),
		usageEntryWithMessageID("a3", "msg-a3", 100, 30, 0, 0),
	})
	fx.live.pass(t)
	assertOneRowPerRequest(t, fx.sinkPath, 3)

	// Restart into a fresh conversation; its transcript does not exist yet.
	second := "22222222-2222-4222-8222-222222222222"
	fx.rotateConversation(t, second)
	fx.live.pass(t)

	// The new conversation's first response lands and a prompt op runs.
	writeWorkerTestJSONL(t, fx.transcript(second), []map[string]any{
		usageEntryWithMessageID("b1", "msg-b1", 100, 40, 0, 0),
	})
	fx.promptOp(t)
	fx.live.pass(t)

	writeWorkerTestJSONL(t, fx.transcript(second), []map[string]any{
		usageEntryWithMessageID("b1", "msg-b1", 100, 40, 0, 0),
		usageEntryWithMessageID("b2", "msg-b2", 100, 50, 0, 0),
	})
	fx.promptOp(t)
	fx.live.pass(t)

	writeWorkerTestJSONL(t, fx.transcript(second), []map[string]any{
		usageEntryWithMessageID("b1", "msg-b1", 100, 40, 0, 0),
		usageEntryWithMessageID("b2", "msg-b2", 100, 50, 0, 0),
		usageEntryWithMessageID("b3", "msg-b3", 100, 60, 0, 0),
	})
	fx.live.pass(t)
	fx.promptOp(t)

	// a1..a3 and b1..b3: six requests, six rows.
	assertOneRowPerRequest(t, fx.sinkPath, 6)
}

// A sweep can hold session metadata older than the store: the reconcile tick
// loads its rows once, and a prompt op that lands before the sweep records the
// same invocations and moves the cursor. The token counters carry no
// idempotency key, so what the sweep adds again stays counted twice.
func TestSweepWithOutdatedMetadataCountsEachInvocationOnce(t *testing.T) {
	reader := setupInvocationMetricsReader(t)
	fx := newOneRowFixture(t)
	path := fx.transcript(fx.sessionKey(t))
	recorded := []map[string]any{
		usageEntryWithMessageID("a1", "msg-a1", 100, 10, 0, 0),
		usageEntryWithMessageID("a2", "msg-a2", 200, 20, 0, 0),
	}
	writeWorkerTestJSONL(t, path, recorded)
	outdated, err := fx.store.Get(fx.id)
	if err != nil {
		t.Fatal(err)
	}
	fx.promptOp(t)

	// Nothing new since the prompt op: the sweep has nothing to add.
	emitted, settled, err := fx.factory.SweepSessionModelUsage(t.Context(), fx.id, outdated.Metadata, time.Now())
	if emitted != 0 || !settled || err != nil {
		t.Errorf("sweep behind the prompt op = (%d, %t, %v), want (0, true, nil)", emitted, settled, err)
	}
	// One more invocation: the sweep adds that one alone.
	writeWorkerTestJSONL(t, path, append(recorded, usageEntryWithMessageID("a3", "msg-a3", 400, 40, 0, 0)))
	emitted, settled, err = fx.factory.SweepSessionModelUsage(t.Context(), fx.id, outdated.Metadata, time.Now())
	if emitted != 1 || !settled || err != nil {
		t.Errorf("sweep of one new invocation = (%d, %t, %v), want (1, true, nil)", emitted, settled, err)
	}

	out := collectInvocationMetrics(t, reader)
	if got, _ := invocationInt64Total(out, "gc.agent.tokens.input"); got != 700 {
		t.Errorf("gc.agent.tokens.input = %d, want 700 (100+200+400, each once)", got)
	}
	if got, _ := invocationInt64Total(out, "gc.agent.tokens.output"); got != 70 {
		t.Errorf("gc.agent.tokens.output = %d, want 70 (10+20+40, each once)", got)
	}
	assertOneRowPerRequest(t, fx.sinkPath, 3)
}

// The stored cursor is no guide to a conversation the session has left: it
// names a message of the new transcript, and reading it against the old one
// would bill that whole file again. The other way round, a cursor of the old
// conversation in the record would bill the new one again.
func TestSweepOfAFormerConversationKeepsTheCursorsApart(t *testing.T) {
	fx := newOneRowFixture(t)
	first := fx.transcript(fx.sessionKey(t))
	writeWorkerTestJSONL(t, first, []map[string]any{
		usageEntryWithMessageID("a1", "msg-a1", 100, 10, 0, 0),
	})
	fx.promptOp(t)
	outdated, err := fx.store.Get(fx.id)
	if err != nil {
		t.Fatal(err)
	}
	writeWorkerTestJSONL(t, first, []map[string]any{
		usageEntryWithMessageID("a1", "msg-a1", 100, 10, 0, 0),
		usageEntryWithMessageID("a2", "msg-a2", 100, 20, 0, 0),
	})
	second := "22222222-2222-4222-8222-222222222222"
	fx.rotateConversation(t, second)
	writeWorkerTestJSONL(t, fx.transcript(second), []map[string]any{
		usageEntryWithMessageID("b1", "msg-b1", 100, 40, 0, 0),
	})
	fx.promptOp(t)

	if _, _, err := fx.factory.SweepSessionModelUsageAtPath(t.Context(), fx.id, outdated.Metadata, first, time.Now()); err != nil {
		t.Fatalf("SweepSessionModelUsageAtPath: %v", err)
	}
	assertOneRowPerRequest(t, fx.sinkPath, 3)

	fx.live.pass(t)
	assertOneRowPerRequest(t, fx.sinkPath, 3)
}

// getErrStore fails Get once armed, standing in for a transient store fault.
type getErrStore struct {
	beads.Store
	err error
}

func (s *getErrStore) Get(id string) (beads.Bead, error) {
	if s.err != nil {
		return beads.Bead{}, s.err
	}
	return s.Store.Get(id)
}

// Without the stored cursor the sweep cannot tell new from recorded, so it
// records nothing and leaves the batch to a later pass. A record that is gone
// has no later cursor and no later pass.
func TestSweepWhenTheStoredCursorCannotBeRead(t *testing.T) {
	for name, tc := range map[string]struct {
		err         error
		wantEmitted int
	}{
		"store-fault": {errors.New("injected get failure"), 0},
		"record-gone": {beads.ErrNotFound, 1},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newOneRowFixture(t)
			path := fx.transcript(fx.sessionKey(t))
			writeWorkerTestJSONL(t, path, []map[string]any{
				usageEntryWithMessageID("a1", "msg-a1", 100, 10, 0, 0),
			})
			b, err := fx.store.Get(fx.id)
			if err != nil {
				t.Fatal(err)
			}
			factory, err := NewFactory(FactoryConfig{
				Store:       &getErrStore{Store: fx.store, err: tc.err},
				Provider:    runtime.NewFake(),
				SearchPaths: fx.factory.searchPaths,
				UsageSink:   usage.NewLocalSink(fx.sinkPath),
			})
			if err != nil {
				t.Fatalf("NewFactory: %v", err)
			}
			emitted, settled, err := factory.SweepSessionModelUsageAtPath(t.Context(), fx.id, b.Metadata, path, time.Now())
			fault := tc.wantEmitted == 0
			if emitted != tc.wantEmitted || settled == fault || (err != nil) != fault {
				t.Fatalf("sweep = (%d, %t, %v), want %d emitted, settled=%t", emitted, settled, err, tc.wantEmitted, !fault)
			}
			assertOneRowPerRequest(t, fx.sinkPath, tc.wantEmitted)
		})
	}
}

type cancelAfterRecordSink struct {
	usage.Sink
	cancel context.CancelFunc
}

func (s cancelAfterRecordSink) Record(ctx context.Context, fact usage.Fact) error {
	err := s.Sink.Record(ctx, fact)
	s.cancel()
	return err
}

func TestUsageLogFirstSweepResumesAfterCancellation(t *testing.T) {
	fx := newOneRowFixture(t)
	writeWorkerTestJSONL(t, fx.transcript(fx.sessionKey(t)), []map[string]any{
		usageEntryWithMessageID("a", "msg-a", 100, 10, 0, 0),
		usageEntryWithMessageID("b", "msg-b", 100, 20, 0, 0),
		usageEntryWithMessageID("c", "msg-c", 100, 30, 0, 0),
	})
	b, err := fx.store.Get(fx.id)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sink := fx.factory.usageSink
	fx.factory.usageSink = cancelAfterRecordSink{Sink: sink, cancel: cancel}
	n, settled, err := fx.factory.SweepSessionModelUsage(ctx, fx.id, b.Metadata, time.Now())
	if n != 1 || settled || !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted sweep = (%d, %t, %v), want one row, unsettled, canceled", n, settled, err)
	}
	b, err = fx.store.Get(fx.id)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Metadata[sessionpkg.MetadataKeyInvocationUsageCursor]; got != "msg-a" {
		t.Fatalf("cursor after cancellation = %q, want msg-a", got)
	}
	fx.factory.usageSink = sink
	n, settled, err = fx.factory.SweepSessionModelUsage(t.Context(), fx.id, b.Metadata, time.Now())
	if n != 2 || !settled || err != nil {
		t.Fatalf("resumed sweep = (%d, %t, %v), want two rows, settled, nil", n, settled, err)
	}
	assertOneRowPerRequest(t, fx.sinkPath, 3)
}

// TestPromptOpKeyedClaudeFirstBurst pins the shared cursor across both read
// orders. The first reader must bill even the response outside the 64 KiB
// tail, and the second must append nothing, including after key rotation.
func TestPromptOpKeyedClaudeFirstBurst(t *testing.T) {
	for _, scenario := range []string{"fresh", "sweep-first", "rotated"} {
		t.Run(scenario, func(t *testing.T) {
			fx := newOneRowFixture(t)
			want := 3
			if scenario == "rotated" {
				writeWorkerTestJSONL(t, fx.transcript(fx.sessionKey(t)), []map[string]any{
					usageEntryWithMessageID("old", "msg-old", 100, 10, 0, 0),
				})
				fx.promptOp(t)
				fx.rotateConversation(t, "22222222-2222-4222-8222-222222222222")
				want++
			}
			writeWorkerTestJSONL(t, fx.transcript(fx.sessionKey(t)), []map[string]any{
				usageEntryWithMessageID("a", "msg-a", 100, 10, 0, 0),
				{"type": "user", "content": strings.Repeat("x", 64*1024)},
				usageEntryWithMessageID("b", "msg-b", 100, 20, 0, 0),
				usageEntryWithMessageID("c", "msg-c", 100, 30, 0, 0),
			})
			first, second := fx.promptOp, fx.live.pass
			if scenario == "sweep-first" {
				first, second = second, first
			}
			first(t)
			assertOneRowPerRequest(t, fx.sinkPath, want)
			second(t)
			assertOneRowPerRequest(t, fx.sinkPath, want)
		})
	}
}

// TestUsageLogResponseSplitAcrossContentBlocksWritesOneRow pins that one API
// response, which Claude writes as one transcript entry per content block (all
// sharing message.id), is one row — including when its blocks straddle a live
// pass and a prompt op.
func TestUsageLogResponseSplitAcrossContentBlocksWritesOneRow(t *testing.T) {
	fx := newOneRowFixture(t)
	key := fx.sessionKey(t)
	writeWorkerTestJSONL(t, fx.transcript(key), []map[string]any{
		usageEntryWithMessageID("u1-text", "msg-1", 100, 50, 0, 0),
		usageEntryWithMessageID("u1-tool", "msg-1", 100, 50, 0, 0),
	})
	fx.live.pass(t)
	writeWorkerTestJSONL(t, fx.transcript(key), []map[string]any{
		usageEntryWithMessageID("u1-text", "msg-1", 100, 50, 0, 0),
		usageEntryWithMessageID("u1-tool", "msg-1", 100, 50, 0, 0),
		usageEntryWithMessageID("u1-tool2", "msg-1", 100, 50, 0, 0),
	})
	fx.promptOp(t)
	fx.live.pass(t)

	assertOneRowPerRequest(t, fx.sinkPath, 1)
}

// TestUsageLogTwoRequestsWriteTwoRows pins that the one-row rule does not merge
// distinct requests: two responses are two rows with two keys.
func TestUsageLogTwoRequestsWriteTwoRows(t *testing.T) {
	fx := newOneRowFixture(t)
	key := fx.sessionKey(t)
	writeWorkerTestJSONL(t, fx.transcript(key), []map[string]any{
		usageEntryWithMessageID("u1", "msg-1", 100, 50, 0, 0),
	})
	fx.promptOp(t)
	writeWorkerTestJSONL(t, fx.transcript(key), []map[string]any{
		usageEntryWithMessageID("u1", "msg-1", 100, 50, 0, 0),
		usageEntryWithMessageID("u2", "msg-2", 200, 60, 0, 0),
	})
	fx.live.pass(t)
	fx.promptOp(t)
	fx.live.pass(t)

	assertOneRowPerRequest(t, fx.sinkPath, 2)
}

// TestDiscoverSweepTranscriptKeyedClaudeWaitsForItsOwnTranscript pins the live
// lane's resolution rule: a session that carries a provider session key is
// billed only from the transcript that key names. Before that transcript
// exists, discovery reports an unsettled miss (retry later) instead of the
// workdir's newest transcript, which belongs to another conversation.
func TestDiscoverSweepTranscriptKeyedClaudeWaitsForItsOwnTranscript(t *testing.T) {
	fx := newOneRowFixture(t)
	other := fx.transcript("11111111-1111-4111-8111-111111111111")
	writeWorkerTestJSONL(t, other, []map[string]any{
		usageEntryWithMessageID("x1", "msg-x1", 100, 10, 0, 0),
	})
	b, err := fx.store.Get(fx.id)
	if err != nil {
		t.Fatal(err)
	}
	if b.Metadata["session_key"] == "" {
		t.Fatal("fixture session must carry a session_key")
	}

	path, settled := fx.factory.DiscoverSweepTranscript(fx.id, b.Metadata, time.Now().UTC())
	if path != "" {
		t.Fatalf("DiscoverSweepTranscript = %q, want \"\" until the session's own keyed transcript exists", path)
	}
	if settled {
		t.Fatal("a keyed transcript that is not written yet must be an unsettled miss so the live lane retries")
	}
	emitted, settled, err := fx.factory.SweepSessionModelUsage(t.Context(), fx.id, b.Metadata, time.Now().UTC())
	if err != nil || settled || emitted != 0 {
		t.Errorf("terminal sweep before flush = (%d, %v, %v), want (0, false, nil)", emitted, settled, err)
	}
	assertOneRowPerRequest(t, fx.sinkPath, 0)

	own := fx.transcript(b.Metadata["session_key"])
	writeWorkerTestJSONL(t, own, []map[string]any{
		usageEntryWithMessageID("y1", "msg-y1", 100, 10, 0, 0),
	})
	path, settled = fx.factory.DiscoverSweepTranscript(fx.id, b.Metadata, time.Now().UTC())
	if path != own || !settled {
		t.Fatalf("DiscoverSweepTranscript = (%q, %v), want (%q, true) once the keyed transcript exists", path, settled, own)
	}
	emitted, settled, err = fx.factory.SweepSessionModelUsage(t.Context(), fx.id, b.Metadata, time.Now().UTC())
	if err != nil || !settled || emitted != 1 {
		t.Fatalf("terminal sweep after flush = (%d, %v, %v), want (1, true, nil)", emitted, settled, err)
	}
	assertOneRowPerRequest(t, fx.sinkPath, 1)
}

// TestPromptOpKeyedClaudeDoesNotBillAnotherConversation pins the prompt-op
// seam's half of the rule: before a keyed session's own transcript exists, a
// prompt op bills nothing, rather than the newest entry of whatever other
// transcript shares the workdir.
func TestPromptOpKeyedClaudeDoesNotBillAnotherConversation(t *testing.T) {
	fx := newOneRowFixture(t)
	writeWorkerTestJSONL(t, fx.transcript("11111111-1111-4111-8111-111111111111"), []map[string]any{
		usageEntryWithMessageID("x1", "msg-x1", 100, 10, 0, 0),
		usageEntryWithMessageID("x2", "msg-x2", 100, 20, 0, 0),
	})

	fx.promptOp(t)

	if _, total := rawModelRows(t, fx.sinkPath); total != 0 {
		t.Fatalf("prompt op wrote %d model rows from another conversation's transcript, want 0", total)
	}
	b, err := fx.store.Get(fx.id)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Metadata[sessionpkg.MetadataKeyInvocationUsageCursor]; got != "" {
		t.Fatalf("invocation_usage_cursor = %q, want unset: no entry of this session's transcript was recorded", got)
	}
}

// firstOpFixture is a started session that has no usage cursor, of a kind whose
// first prompt operation used to record the newest invocation alone.
type firstOpFixture struct {
	oneRowFixture
	provider string
	workDir  string
	pricing  *pricing.Registry
	// path is the transcript of the session's current conversation.
	path string
}

const firstOpConversation = "019d9845-aaaa-7000-8000-0000000000f1"

func newFirstOpFixture(t *testing.T, provider string, keyed bool) *firstOpFixture {
	t.Helper()
	searchBase, workDir := t.TempDir(), t.TempDir()
	sinkPath := filepath.Join(t.TempDir(), "usage.jsonl")
	// The shipped registry prices the claude model; codex needs a price of its own.
	registry := pricing.BuildRegistry([]pricing.ModelPricing{{
		Provider: "codex",
		Model:    "gpt-5.5",
		Tier:     pricing.Tier{PromptUSDPer1M: 2, CompletionUSDPer1M: 8},
	}}, nil)
	store := beads.NewMemStore()
	factory, err := NewFactory(FactoryConfig{
		Store:       store,
		Provider:    runtime.NewFake(),
		SearchPaths: []string{searchBase},
		UsageSink:   usage.NewLocalSink(sinkPath),
		Pricing:     registry,
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	profile := ProfileClaudeTmuxCLI
	if provider == "codex" {
		profile = ProfileCodexTmuxCLI
	}
	h, err := factory.Session(SessionSpec{
		Profile:  profile,
		Template: "probe",
		Title:    "Probe",
		Command:  provider,
		WorkDir:  workDir,
		Provider: provider,
		Metadata: map[string]string{"agent_name": "probe"},
	})
	if err != nil {
		t.Fatalf("Session: %v", err)
	}
	if err := h.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	now := time.Now()
	stamps := map[string]string{"awake_started_at": now.UTC().Format(time.RFC3339)}
	if keyed {
		stamps["session_key"] = firstOpConversation
	}
	if err := store.SetMetadataBatch(h.sessionID, stamps); err != nil {
		t.Fatal(err)
	}
	fx := &firstOpFixture{
		oneRowFixture: oneRowFixture{
			factory: factory, handle: h, store: store, id: h.sessionID, sinkPath: sinkPath,
			slugDir: filepath.Join(searchBase, sessionlog.ProjectSlug(workDir)),
		},
		provider: provider, workDir: workDir, pricing: registry,
	}
	if got := fx.sessionKey(t) != ""; got != keyed {
		t.Fatalf("fixture session carries a session_key: %t, want %t", got, keyed)
	}
	if provider == "codex" {
		fx.path = codexWorkerRolloutPathWithID(t, searchBase, now, firstOpConversation)
		return fx
	}
	if err := os.MkdirAll(fx.slugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fx.path = fx.transcript(firstOpConversation)
	return fx
}

// firstOpCall is one finished invocation. A gap puts a line longer than the
// fixed tail window in front of it.
type firstOpCall struct {
	total, input, output int
	gap                  bool
}

func (fx *firstOpFixture) write(t *testing.T, calls ...firstOpCall) {
	t.Helper()
	var lines []map[string]any
	if fx.provider == "codex" {
		lines = append(lines, codexWorkerSessionMeta(fx.workDir), codexWorkerTurnContext())
	}
	for i, c := range calls {
		if c.gap {
			lines = append(lines, map[string]any{"type": "user", "content": strings.Repeat("x", 80*1024)})
		}
		if fx.provider == "codex" {
			lines = append(lines, codexWorkerTokenCount(fmt.Sprintf("2026-06-12T10:00:%02d.000Z", i+1), c.total, c.input, 0, c.output))
			continue
		}
		id := fmt.Sprintf("total-%d", c.total)
		lines = append(lines, usageEntryWithMessageID("u-"+id, id, c.input, c.output, 0, 0))
	}
	writeWorkerTestJSONL(t, fx.path, lines)
}

// record returns a copy of the session's metadata, as a reconcile tick loads it.
func (fx *firstOpFixture) record(t *testing.T) map[string]string {
	t.Helper()
	b, err := fx.store.Get(fx.id)
	if err != nil {
		t.Fatal(err)
	}
	return b.Metadata
}

// sweep runs the usage pass with a copy of the record taken earlier.
func (fx *firstOpFixture) sweep(t *testing.T, meta map[string]string) {
	t.Helper()
	if _, settled, err := fx.factory.SweepSessionModelUsage(t.Context(), fx.id, meta, time.Now()); err != nil || !settled {
		t.Fatalf("SweepSessionModelUsage: settled=%t err=%v, want settled", settled, err)
	}
}

// assertEachCallOnce wants one sink row per call, and each call's tokens and
// cost once in the counters.
func (fx *firstOpFixture) assertEachCallOnce(t *testing.T, out metricdata.ResourceMetrics, calls ...firstOpCall) {
	t.Helper()
	model := "claude-opus-4-7"
	if fx.provider == "codex" {
		model = "gpt-5.5"
	}
	var input, output int64
	var cost float64
	for _, c := range calls {
		input, output = input+int64(c.input), output+int64(c.output)
		one, priced := fx.pricing.Estimate(fx.provider, model, pricing.Usage{PromptTokens: c.input, CompletionTokens: c.output})
		if !priced {
			t.Fatalf("the fixture has no price for %s %s", fx.provider, model)
		}
		cost += one
	}
	if got, _ := invocationInt64Total(out, "gc.agent.tokens.input"); got != input {
		t.Errorf("gc.agent.tokens.input = %d, want %d (each call once)", got, input)
	}
	if got, _ := invocationInt64Total(out, "gc.agent.tokens.output"); got != output {
		t.Errorf("gc.agent.tokens.output = %d, want %d (each call once)", got, output)
	}
	if got, _ := invocationCostTotal(out); math.Abs(got-cost) > 1e-9 {
		t.Errorf("gc.agent.invocation.cost_usd = %v, want %v (each call once)", got, cost)
	}
	assertOneRowPerRequest(t, fx.sinkPath, len(calls))
}

// The usage pass takes the stored cursor to mean that every earlier invocation
// is recorded. So the prompt operation that writes the first cursor must have
// recorded them all: a pass that loaded its rows before the delivery finds that
// cursor in the store and records nothing older.
func TestSweepAfterTheFirstPromptOpMissesNoInvocation(t *testing.T) {
	for name, tc := range map[string]struct {
		provider string
		keyed    bool
	}{
		"codex-keyed":    {"codex", true},
		"codex-keyless":  {"codex", false},
		"claude-keyless": {"claude", false},
	} {
		t.Run(name, func(t *testing.T) {
			reader := setupInvocationMetricsReader(t)
			fx := newFirstOpFixture(t, tc.provider, tc.keyed)
			calls := []firstOpCall{{total: 150, input: 100, output: 50}, {total: 450, input: 200, output: 100}}
			fx.write(t, calls...)
			outdated := fx.record(t)
			fx.promptOp(t)
			fx.sweep(t, outdated)
			fx.assertEachCallOnce(t, collectInvocationMetrics(t, reader), calls...)
		})
	}
}

// A cursor that names nothing in the transcript window says that nothing in the
// window is recorded: it scrolled out, or it belongs to an earlier conversation.
// The next prompt operation must not step over the older part of that window.
func TestSweepAfterAPromptOpWithAForeignCursorMissesNoInvocation(t *testing.T) {
	first := firstOpCall{total: 150, input: 100, output: 50}
	second := firstOpCall{total: 450, input: 200, output: 100}
	third := firstOpCall{total: 1050, input: 400, output: 200}
	for name, tc := range map[string]struct {
		provider string
		keyed    bool
		proceed  func(t *testing.T, fx *firstOpFixture)
	}{
		"codex-cursor-scrolled-out": {"codex", true, func(t *testing.T, fx *firstOpFixture) {
			gapped := second
			gapped.gap = true
			fx.write(t, first, gapped, third)
		}},
		"claude-keyless-new-conversation": {"claude", false, func(t *testing.T, fx *firstOpFixture) {
			past := time.Now().Add(-time.Hour)
			if err := os.Chtimes(fx.path, past, past); err != nil {
				t.Fatal(err)
			}
			fx.path = fx.transcript("019d9845-aaaa-7000-8000-0000000000f2")
			fx.write(t, second, third)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			reader := setupInvocationMetricsReader(t)
			fx := newFirstOpFixture(t, tc.provider, tc.keyed)
			fx.write(t, first)
			fx.promptOp(t)
			tc.proceed(t, fx)
			outdated := fx.record(t)
			fx.promptOp(t)
			fx.sweep(t, outdated)
			fx.assertEachCallOnce(t, collectInvocationMetrics(t, reader), first, second, third)
		})
	}
}

// The controller reads session rows from a cache that sees another gc process's
// write late. A nudge it delivers in that time holds a row without the cursor,
// so it must not take the whole transcript window as unrecorded unasked.
func TestPromptOpBehindACachedRowCountsEachInvocationOnce(t *testing.T) {
	calls := []firstOpCall{{total: 150, input: 100, output: 50}, {total: 450, input: 200, output: 100}}
	for name, tc := range map[string]struct {
		// behind changes the store after the controller cached the row.
		behind func(t *testing.T, fx *firstOpFixture, backing *getErrStore)
		want   []firstOpCall
		cursor string
	}{
		"recorded-by-another-process": {
			func(t *testing.T, fx *firstOpFixture, _ *getErrStore) { fx.promptOp(t) }, calls, "total:450",
		},
		"moved-to-another-conversation": {
			func(t *testing.T, fx *firstOpFixture, _ *getErrStore) {
				fx.rotateConversation(t, "019d9845-aaaa-7000-8000-0000000000f2")
			}, nil, "",
		},
		"store-fault": {
			func(_ *testing.T, _ *firstOpFixture, backing *getErrStore) {
				backing.err = errors.New("injected get failure")
			}, nil, "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			reader := setupInvocationMetricsReader(t)
			fx := newFirstOpFixture(t, "codex", true)
			backing := &getErrStore{Store: fx.store}
			cache := beads.NewCachingStore(backing, nil)
			if err := cache.Prime(t.Context()); err != nil {
				t.Fatalf("Prime: %v", err)
			}
			controller, err := NewFactory(FactoryConfig{
				Store:       cache,
				Provider:    fx.factory.provider,
				SearchPaths: fx.factory.searchPaths,
				UsageSink:   usage.NewLocalSink(fx.sinkPath),
				Pricing:     fx.pricing,
			})
			if err != nil {
				t.Fatalf("NewFactory: %v", err)
			}
			h, err := controller.SessionByID(fx.id)
			if err != nil {
				t.Fatalf("SessionByID: %v", err)
			}
			fx.write(t, calls...)
			tc.behind(t, fx, backing)

			nudge := NudgeRequest{Text: "next", Delivery: NudgeDeliveryImmediate, Wake: NudgeWakeLiveOnly}
			if _, err := h.Nudge(t.Context(), nudge); err != nil {
				t.Fatalf("Nudge: %v", err)
			}
			fx.assertEachCallOnce(t, collectInvocationMetrics(t, reader), tc.want...)
			if got := fx.record(t)[sessionpkg.MetadataKeyInvocationUsageCursor]; got != tc.cursor {
				t.Errorf("invocation_usage_cursor = %q, want %q", got, tc.cursor)
			}
		})
	}
}
