package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sessionlog"
	"github.com/gastownhall/gascity/internal/transcriptmeta"
)

func setupTranscriptBenchSession(tb testing.TB, targetBytes int) (*fakeState, http.Handler, session.Info, string) {
	tb.Helper()
	fs := newFakeState(tb)
	fs.cityBeadStore = beads.NewMemStore()
	searchBase := tb.TempDir()
	srv := New(fs)
	srv.sessionLogSearchPaths = []string{searchBase}

	sm := NewSupervisorMux(&stateCityResolver{state: fs}, nil, false, "test", "", time.Now())
	sm.cacheMu.Lock()
	sm.cache[fs.CityName()] = cachedCityServer{state: fs, srv: srv}
	sm.cacheMu.Unlock()
	h := wrapTestSupervisorMiddleware(sm)

	mgr := session.NewManagerWithOptions(fs.cityBeadStore, fs.sp)
	workDir := tb.TempDir()
	info, err := mgr.CreateSession(context.Background(), session.CreateOptions{
		Template: "myrig/worker",
		Title:    "Chat",
		Command:  "claude",
		WorkDir:  workDir,
		Provider: "claude",
		Resume: session.ProviderResume{
			ResumeFlag:    "--resume",
			ResumeStyle:   "flag",
			SessionIDFlag: "--session-id",
		},
		Hints:     runtime.Config{},
		ExtraMeta: map[string]string{"session_origin": "manual"},
	})
	if err != nil {
		tb.Fatalf("CreateSession: %v", err)
	}

	slug := sessionlog.ProjectSlug(workDir)
	dir := filepath.Join(searchBase, slug)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		tb.Fatalf("mkdir transcript dir: %v", err)
	}
	path := filepath.Join(dir, info.SessionKey+".jsonl")
	f, err := os.Create(path)
	if err != nil {
		tb.Fatalf("create transcript: %v", err)
	}

	payload := strings.Repeat("transcript body content segment ", 64) // ~2 KiB per line
	written := 0
	count := 0
	parent := ""
	for written < targetBytes {
		count++
		id := fmt.Sprintf("msg-%06d", count)
		role := "assistant"
		if count%2 == 1 {
			role = "user"
		}
		line := fmt.Sprintf(
			`{"uuid":%q,"parentUuid":%q,"type":%q,"message":{"role":%q,"content":%q},"timestamp":"2026-06-01T12:00:00Z"}`+"\n",
			id, parent, role, role, payload,
		)
		n, err := f.WriteString(line)
		if err != nil {
			_ = f.Close()
			tb.Fatalf("write transcript line %d: %v", count, err)
		}
		written += n
		parent = id
	}
	// Add two compact boundaries followed by a realistic active tail so ?tail=1
	// slices to a small tail while the on-disk transcript remains large.
	for bIdx := 1; bIdx <= 2; bIdx++ {
		count++
		id := fmt.Sprintf("cb-%02d", bIdx)
		line := fmt.Sprintf(
			`{"uuid":%q,"parentUuid":%q,"type":"system","subtype":"compact_boundary","message":{"role":"system","content":"Context compacted"},"timestamp":"2026-06-01T12:01:00Z"}`+"\n",
			id, parent,
		)
		if _, err := f.WriteString(line); err != nil {
			_ = f.Close()
			tb.Fatalf("write compact boundary %d: %v", bIdx, err)
		}
		parent = id
		for j := 0; j < 4; j++ {
			count++
			msgID := fmt.Sprintf("tail-%02d-%02d", bIdx, j)
			role := "user"
			if j%2 == 1 {
				role = "assistant"
			}
			tline := fmt.Sprintf(
				`{"uuid":%q,"parentUuid":%q,"type":%q,"message":{"role":%q,"content":"recent turn %d"},"timestamp":"2026-06-01T12:02:00Z"}`+"\n",
				msgID, parent, role, role, j,
			)
			if _, err := f.WriteString(tline); err != nil {
				_ = f.Close()
				tb.Fatalf("write tail line: %v", err)
			}
			parent = msgID
		}
	}
	if err := f.Close(); err != nil {
		tb.Fatalf("close transcript: %v", err)
	}
	return fs, h, info, path
}

func TestHandleSessionTranscriptUnchangedAvoidsReparse(t *testing.T) {
	const fileSize = 2 * 1024 * 1024
	fs, h, info, _ := setupTranscriptBenchSession(t, fileSize)
	url := cityURL(fs, "/session/") + info.ID + "/transcript?tail=1"

	// First request warms the cache.
	w1 := httptest.NewRecorder()
	h.ServeHTTP(w1, httptest.NewRequest("GET", url, nil))
	if w1.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200; body=%s", w1.Code, w1.Body.String())
	}

	var before, after goruntime.MemStats
	goruntime.ReadMemStats(&before)
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, httptest.NewRequest("GET", url, nil))
	goruntime.ReadMemStats(&after)

	if w2.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200; body=%s", w2.Code, w2.Body.String())
	}
	if w1.Body.String() != w2.Body.String() {
		t.Fatalf("cached response body differed from initial response")
	}

	allocDelta := after.TotalAlloc - before.TotalAlloc
	t.Logf("unchanged GET /transcript?tail=1 on %d-byte JSONL allocated %d bytes (response %d bytes)", fileSize, allocDelta, w2.Body.Len())
	if allocDelta > uint64(fileSize/4) {
		t.Fatalf("unchanged GET /transcript?tail=1 allocated %d bytes (> %d); transcript was re-parsed", allocDelta, fileSize/4)
	}
}

func TestHandleSessionTranscriptStructuredTailSkipsOldPayloads(t *testing.T) {
	const fileSize = 2 << 20
	fs, h, info, path := setupTranscriptBenchSession(t, fileSize)
	url := cityURL(fs, "/session/") + info.ID + "/transcript?format=structured&tail=1"
	request := func() {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
	}
	request()
	// Invalidate only the answer cache. The parse cache should still
	// supply the page without copying all the off-page message bodies.
	appendTranscriptTurn(t, path, "tail-02-03", "last")
	var before, after goruntime.MemStats
	goruntime.ReadMemStats(&before)
	request()
	goruntime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= fileSize {
		t.Fatalf("structured tail allocated %d bytes for %d-byte history", allocated, fileSize)
	}
}

func TestHandleSessionTranscriptCacheInvalidatesOnAppendRotateTruncate(t *testing.T) {
	fs, h, info, path := setupTranscriptBenchSession(t, 64*1024)
	baseURL := cityURL(fs, "/session/") + info.ID + "/transcript"

	queries := []string{
		"?tail=1",
		"?format=raw&tail=1",
		"?format=structured&tail=1",
	}

	// Warm all three formats.
	for _, q := range queries {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", baseURL+q, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("warm %s: status=%d body=%s", q, w.Code, w.Body.String())
		}
	}

	// Append a new turn to the tail and verify all three formats observe it.
	appendedMarker := "newly appended sentinel turn"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open for append: %v", err)
	}
	appendLine := fmt.Sprintf(
		`{"uuid":"tail-append-01","parentUuid":"tail-02-03","type":"assistant","message":{"role":"assistant","content":%q},"timestamp":"2026-06-01T12:03:00Z"}`+"\n",
		appendedMarker,
	)
	if _, err := f.WriteString(appendLine); err != nil {
		_ = f.Close()
		t.Fatalf("append write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close appended: %v", err)
	}

	for _, q := range queries {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", baseURL+q, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("after append %s: status=%d body=%s", q, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), appendedMarker) {
			t.Fatalf("after append %s: missing appended turn %q in body", q, appendedMarker)
		}
	}

	// Atomically rotate the transcript file to a new inode.
	rotatedMarker := "rotated transcript content"
	tmpPath := path + ".rotated"
	rotatedLine := fmt.Sprintf(
		`{"uuid":"rot-01","parentUuid":"","type":"user","message":{"role":"user","content":%q},"timestamp":"2026-06-01T13:00:00Z"}`+"\n",
		rotatedMarker,
	)
	if err := os.WriteFile(tmpPath, []byte(rotatedLine), 0o600); err != nil {
		t.Fatalf("write rotated: %v", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		t.Fatalf("rename rotated: %v", err)
	}

	for _, q := range queries {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", baseURL+q, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("after rotate %s: status=%d body=%s", q, w.Code, w.Body.String())
		}
		body := w.Body.String()
		if !strings.Contains(body, rotatedMarker) {
			t.Fatalf("after rotate %s: missing rotated content %q", q, rotatedMarker)
		}
		if strings.Contains(body, appendedMarker) {
			t.Fatalf("after rotate %s: stale pre-rotation content still present", q)
		}
	}

	// Truncate to a shorter file in place.
	truncMarker := "short"
	truncLine := fmt.Sprintf(
		`{"uuid":"tr-01","parentUuid":"","type":"user","message":{"role":"user","content":%q},"timestamp":"2026-06-01T14:00:00Z"}`+"\n",
		truncMarker,
	)
	if err := os.WriteFile(path, []byte(truncLine), 0o600); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	for _, q := range queries {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", baseURL+q, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("after truncate %s: status=%d body=%s", q, w.Code, w.Body.String())
		}
		body := w.Body.String()
		if !strings.Contains(body, truncMarker) || strings.Contains(body, rotatedMarker) {
			t.Fatalf("after truncate %s: unexpected body %s", q, body)
		}
	}
}

func TestTranscriptCacheCountsNestedToolPayloads(t *testing.T) {
	payload := strings.Repeat("x", 1<<20)
	messages := []SessionStructuredMessage{{Blocks: []SessionStructuredBlock{
		{Type: "tool_use", Input: &SessionStructuredToolInput{Command: payload}},
		{Type: "tool_result", Structured: &SessionStructuredToolResult{Command: payload}},
	}}}
	resp := sessionTranscriptGetResponse{StructuredMessages: &messages}
	if got := estimateTranscriptResponseBytes(resp); got < 2*len(payload) {
		t.Fatalf("charged %d bytes for %d bytes of nested payloads", got, 2*len(payload))
	}
}

func TestStructuredTranscriptCachesWorkdirOnlyProvider(t *testing.T) {
	enabled := transcriptmeta.Enabled()
	transcriptmeta.SetEnabled(true)
	t.Cleanup(func() { transcriptmeta.SetEnabled(enabled) })

	fs := newSessionFakeState(t)
	srv := New(fs)
	h := newTestCityHandlerWith(t, fs, srv)
	root := t.TempDir()
	srv.sessionLogSearchPaths = []string{root}
	mgr := session.NewManagerWithOptions(fs.cityBeadStore, fs.sp)
	info, err := mgr.CreateSession(t.Context(), session.CreateOptions{
		Template: "myrig/worker", Command: "gemini", Provider: "gemini", WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	const key = "gemini-error-message"
	if err := mgr.PersistSessionKey(info.ID, key); err != nil {
		t.Fatal(err)
	}
	writeStructuredGeminiErrorFixture(t, root, info.WorkDir, key)
	url := cityURL(fs, "/session/") + info.ID + "/transcript?format=structured"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Gemini stream interrupted") {
		t.Fatalf("expected structured history, got %d: %s", w.Code, w.Body.String())
	}
	if len(srv.transcriptCache.entries) != 1 {
		t.Fatal("workdir-only structured history was not cached")
	}
}

func TestHandleSessionTranscriptRetriesSidecar(t *testing.T) {
	enabled := transcriptmeta.Enabled()
	transcriptmeta.SetEnabled(true)
	t.Cleanup(func() { transcriptmeta.SetEnabled(enabled) })
	fs, h, info, path := setupTranscriptBenchSession(t, 4096)
	sidecar := path + transcriptmeta.Suffix
	if err := os.Mkdir(sidecar, 0o700); err != nil {
		t.Fatal(err)
	}
	url := cityURL(fs, "/session/") + info.ID + "/transcript?format=structured"
	request := func() {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
	}
	request()
	if err := os.Remove(sidecar); err != nil {
		t.Fatal(err)
	}
	request()
	data, err := os.ReadFile(sidecar)
	if err != nil || strings.TrimSpace(string(data)) != info.ID {
		t.Fatalf("second request did not restore session correlation: %q, %v", data, err)
	}
}

func BenchmarkStructuredTranscriptFullHistoryMiss(b *testing.B) {
	const size = 8 << 20
	fs, h, info, path := setupTranscriptBenchSession(b, size)
	url := cityURL(fs, "/session/") + info.ID + "/transcript?format=structured"
	request := func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
		if w.Code != http.StatusOK || w.Body.Len() < size/2 {
			b.Fatalf("expected full history, got %d (%d bytes)", w.Code, w.Body.Len())
		}
	}
	request()
	parent := "tail-02-03"
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		b.StopTimer()
		id := fmt.Sprintf("next-%d", i)
		appendTranscriptTurn(b, path, parent, id)
		parent = id
		b.StartTimer()
		request()
	}
}

func BenchmarkSessionTranscript50MB(b *testing.B) {
	benchmarkSessionTranscript(b, false)
}

func BenchmarkSessionTranscript50MBAfterAppend(b *testing.B) {
	benchmarkSessionTranscript(b, true)
}

func appendTranscriptTurn(tb testing.TB, path, parent, id string) {
	tb.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		tb.Fatal(err)
	}
	_, err = fmt.Fprintf(f, `{"uuid":%q,"parentUuid":%q,"type":"user","message":{"role":"user","content":"next"},"timestamp":"2026-06-01T12:03:00Z"}`+"\n", id, parent)
	if closeErr := f.Close(); closeErr != nil {
		tb.Fatal(closeErr)
	}
	if err != nil {
		tb.Fatal(err)
	}
}

func benchmarkSessionTranscript(b *testing.B, growing bool) {
	fs, h, info, path := setupTranscriptBenchSession(b, 50*1024*1024)
	parent := "tail-02-03"
	turn := 0

	cases := []struct {
		name  string
		query string
	}{
		{name: "conversation_tail1", query: "?tail=1"},
		{name: "structured_tail1", query: "?format=structured&tail=1"},
		{name: "raw_tail1", query: "?format=raw&tail=1"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			url := cityURL(fs, "/session/") + info.ID + "/transcript" + tc.query
			warm := httptest.NewRecorder()
			h.ServeHTTP(warm, httptest.NewRequest("GET", url, nil))
			if warm.Code != http.StatusOK {
				b.Fatalf("warmup status = %d, want 200; body=%s", warm.Code, warm.Body.String())
			}
			var check map[string]any
			if err := json.Unmarshal(warm.Body.Bytes(), &check); err != nil {
				b.Fatalf("decode warmup: %v", err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if growing {
					b.StopTimer()
					turn++
					id := fmt.Sprintf("new-%d", turn)
					appendTranscriptTurn(b, path, parent, id)
					parent = id
					b.StartTimer()
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest("GET", url, nil))
				if w.Code != http.StatusOK {
					b.Fatalf("status = %d, want 200", w.Code)
				}
			}
		})
	}
}
