package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

type apiCountingStore struct {
	beads.Store
	gets       atomic.Int64
	lists      atomic.Int64
	cachedHits atomic.Int64
}

func (s *apiCountingStore) Get(id string) (beads.Bead, error) {
	s.gets.Add(1)
	return s.Store.Get(id)
}

func (s *apiCountingStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.lists.Add(1)
	return s.Store.List(q)
}

func (s *apiCountingStore) CachedList(q beads.ListQuery) ([]beads.Bead, bool) {
	if cs, ok := s.Store.(cachedListStore); ok {
		rows, hit := cs.CachedList(q)
		if hit {
			s.cachedHits.Add(1)
		}
		return rows, hit
	}
	return nil, false
}

func (s *apiCountingStore) reset() {
	s.gets.Store(0)
	s.lists.Store(0)
	s.cachedHits.Store(0)
}

func seedActiveSessionsForLoadTest(t *testing.T, count int, warmCache bool) (*fakeState, *apiCountingStore, *apiCountingStore, string) {
	t.Helper()
	fs := newSessionFakeState(t)
	backingCity := beads.NewMemStore()
	backingRig := beads.NewMemStore()

	// Seed 1 route target ("mayor") and count-1 worker sessions.
	var mayorSessionName string
	for i := 0; i < count; i++ {
		template := "worker"
		alias := fmt.Sprintf("worker-%03d", i)
		title := fmt.Sprintf("Worker %03d", i)
		if i == 0 {
			template = "mayor"
			alias = "mayor"
			title = "Mayor"
		}
		sessName := fmt.Sprintf("s-%s", alias)
		if i == 0 {
			mayorSessionName = sessName
		}
		_, err := backingCity.Create(beads.Bead{
			Title:  title,
			Type:   session.BeadType,
			Status: "open",
			Labels: []string{session.LabelSession, "template:" + template},
			Metadata: map[string]string{
				"session_name": sessName,
				"alias":        alias,
				"template":     template,
				"agent_name":   template,
				"provider":     "claude",
				"state":        string(session.StateActive),
				"work_dir":     t.TempDir(),
			},
		})
		if err != nil {
			t.Fatalf("Create session %d: %v", i, err)
		}
		if err := fs.sp.Start(context.Background(), sessName, runtime.Config{}); err != nil {
			t.Fatalf("sp.Start(%s): %v", sessName, err)
		}
	}

	var cityUnderlying beads.Store = backingCity
	var rigUnderlying beads.Store = backingRig
	if warmCache {
		cityCache := beads.NewCachingStoreForTest(backingCity, nil)
		if err := cityCache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime city cache: %v", err)
		}
		rigCache := beads.NewCachingStoreForTest(backingRig, nil)
		if err := rigCache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime rig cache: %v", err)
		}
		cityUnderlying = cityCache
		rigUnderlying = rigCache
	}

	cityCount := &apiCountingStore{Store: cityUnderlying}
	rigCount := &apiCountingStore{Store: rigUnderlying}
	fs.cityBeadStore = cityCount
	fs.stores = map[string]beads.Store{"rig1": rigCount}
	fs.sp.Calls = nil
	return fs, cityCount, rigCount, mayorSessionName
}

type probeSummary struct {
	total           int
	isRunning       int
	isAttached      int
	getLastActivity int
	peek            int
	other           int
	probedSessions  map[string]int
}

func summarizeRuntimeProbes(calls []runtime.Call) probeSummary {
	s := probeSummary{probedSessions: make(map[string]int)}
	for _, c := range calls {
		s.total++
		if c.Name != "" {
			s.probedSessions[c.Name]++
		}
		switch c.Method {
		case "IsRunning":
			s.isRunning++
		case "IsAttached":
			s.isAttached++
		case "GetLastActivity":
			s.getLastActivity++
		case "Peek":
			s.peek++
		default:
			s.other++
		}
	}
	return s
}

func TestSessionListMeasureStoreAndRuntimeProbes(t *testing.T) {
	for _, warm := range []bool{false, true} {
		mode := "cold"
		if warm {
			mode = "warm_cache"
		}
		for _, n := range []int{1, 20, 200} {
			fs, cityCount, rigCount, _ := seedActiveSessionsForLoadTest(t, n, warm)
			h := newTestCityHandler(t, fs)

			for _, tc := range []struct {
				label string
				query string
			}{
				{"default", "/sessions?state=active"},
				{"bare", "/sessions?state=active&bare=true"},
			} {
				cityCount.reset()
				rigCount.reset()
				fs.sp.Calls = nil

				w := httptest.NewRecorder()
				r := httptest.NewRequest("GET", cityURL(fs, tc.query), nil)
				h.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("%s n=%d %s status=%d: %s", mode, n, tc.label, w.Code, w.Body.String())
				}
				var resp struct {
					Items []sessionResponse `json:"items"`
					Total int               `json:"total"`
				}
				if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
					t.Fatalf("decode: %v", err)
				}
				probes := summarizeRuntimeProbes(fs.sp.SnapshotCalls())
				t.Logf("MEASURE sessions[%s n=%d %s]: items=%d total=%d city_list=%d city_get=%d city_cache_hits=%d rig_list=%d runtime_probes=%d (IsRunning=%d IsAttached=%d GetLastActivity=%d Peek=%d distinct_sessions=%d)",
					mode, n, tc.label, len(resp.Items), resp.Total,
					cityCount.lists.Load(), cityCount.gets.Load(), cityCount.cachedHits.Load(),
					rigCount.lists.Load(), probes.total,
					probes.isRunning, probes.isAttached, probes.getLastActivity, probes.peek, len(probes.probedSessions))
			}
		}
	}
}

func TestSessionList200SessionsFilterAndPageAvoidOffPageProbes(t *testing.T) {
	fs, cityCount, rigCount, mayorSessionName := seedActiveSessionsForLoadTest(t, 200, false)
	h := newTestCityHandler(t, fs)

	cases := []struct {
		name           string
		query          string
		wantItems      int
		wantTotal      int
		wantZeroProbes bool
		onlySession    string
	}{
		{
			name:        "template_filter_1_of_200",
			query:       "/sessions?state=active&template=mayor",
			wantItems:   1,
			wantTotal:   1,
			onlySession: mayorSessionName,
		},
		{
			name:        "alias_filter_1_of_200",
			query:       "/sessions?state=active&alias=mayor",
			wantItems:   1,
			wantTotal:   1,
			onlySession: mayorSessionName,
		},
		{
			name:      "limit_1_of_200",
			query:     "/sessions?state=active&limit=1",
			wantItems: 1,
			wantTotal: 200,
		},
		{
			name:           "bare_template_filter_1_of_200",
			query:          "/sessions?state=active&template=mayor&bare=true",
			wantItems:      1,
			wantTotal:      1,
			wantZeroProbes: true,
		},
		{
			name:           "bare_alias_filter_1_of_200",
			query:          "/sessions?state=active&alias=mayor&bare=true",
			wantItems:      1,
			wantTotal:      1,
			wantZeroProbes: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cityCount.reset()
			rigCount.reset()
			fs.sp.Calls = nil

			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", cityURL(fs, tc.query), nil)
			h.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d: %s", w.Code, w.Body.String())
			}
			var resp struct {
				Items []sessionResponse `json:"items"`
				Total int               `json:"total"`
			}
			if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			probes := summarizeRuntimeProbes(fs.sp.SnapshotCalls())
			t.Logf("MEASURE %s: items=%d total=%d city_list=%d city_get=%d rig_list=%d runtime_probes=%d (IsRunning=%d IsAttached=%d GetLastActivity=%d distinct_sessions=%d)",
				tc.name, len(resp.Items), resp.Total,
				cityCount.lists.Load(), cityCount.gets.Load(), rigCount.lists.Load(),
				probes.total, probes.isRunning, probes.isAttached, probes.getLastActivity, len(probes.probedSessions))

			if len(resp.Items) != tc.wantItems || resp.Total != tc.wantTotal {
				t.Errorf("items/total = %d/%d, want %d/%d", len(resp.Items), resp.Total, tc.wantItems, tc.wantTotal)
			}
			if tc.wantZeroProbes {
				if probes.total != 0 {
					t.Errorf("runtime probes = %d, want 0 for bare list", probes.total)
				}
				if rigCount.lists.Load() != 0 {
					t.Errorf("rig store lists = %d, want 0 for bare list", rigCount.lists.Load())
				}
			} else {
				if len(probes.probedSessions) > tc.wantItems {
					t.Errorf("distinct probed sessions = %d, want <= %d (off-page or non-matching sessions must not be probed)", len(probes.probedSessions), tc.wantItems)
				}
				if tc.onlySession != "" {
					for sess := range probes.probedSessions {
						if sess != tc.onlySession {
							t.Errorf("probed non-matching session %q (want only %q)", sess, tc.onlySession)
						}
					}
				}
			}
		})
	}
}

func TestSessionListBareModePreservesReadModelFieldsAndSkipsPeek(t *testing.T) {
	fs, cityCount, rigCount, mayorSessionName := seedActiveSessionsForLoadTest(t, 5, true)
	fs.sp.SetAttached(mayorSessionName, true)
	h := newTestCityHandler(t, fs)

	cityCount.reset()
	rigCount.reset()
	fs.sp.Calls = nil

	// Even with peek=true, bare=true stays strictly read-model-only.
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", cityURL(fs, "/sessions?state=active&alias=mayor&bare=true&peek=true"), nil)
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []sessionResponse `json:"items"`
		Total int               `json:"total"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 1 || resp.Total != 1 {
		t.Fatalf("items/total = %d/%d, want 1/1", len(resp.Items), resp.Total)
	}
	got := resp.Items[0]
	if got.Alias != "mayor" || got.Template != "mayor" || got.SessionName != mayorSessionName || got.State != "active" || got.ID == "" {
		t.Fatalf("bare item missing read-model fields: %+v", got)
	}
	// Bare mode skips runtime probes, so required runtime booleans stay false
	// (unobserved) even for a running, attached session; non-bare reports true.
	if got.Running || got.Attached {
		t.Fatalf("bare item unexpectedly reported runtime state: running=%v attached=%v", got.Running, got.Attached)
	}
	if got.LastOutput != "" || got.ActiveBead != "" {
		t.Fatalf("bare item unexpectedly enriched: last_output=%q active_bead=%q", got.LastOutput, got.ActiveBead)
	}
	if calls := fs.sp.SnapshotCalls(); len(calls) != 0 {
		t.Fatalf("runtime calls = %d, want 0 in bare mode: %+v", len(calls), calls)
	}
	if cityCount.lists.Load() != 0 || cityCount.gets.Load() != 0 || rigCount.lists.Load() != 0 {
		t.Fatalf("warm-cache bare store calls: city_list=%d city_get=%d rig_list=%d, want 0/0/0",
			cityCount.lists.Load(), cityCount.gets.Load(), rigCount.lists.Load())
	}

	// Non-bare list probes the live runtime and reports running=true, attached=true.
	fw := httptest.NewRecorder()
	fr := httptest.NewRequest("GET", cityURL(fs, "/sessions?state=active&alias=mayor"), nil)
	h.ServeHTTP(fw, fr)
	if fw.Code != http.StatusOK {
		t.Fatalf("full status=%d: %s", fw.Code, fw.Body.String())
	}
	var fullResp struct {
		Items []sessionResponse `json:"items"`
	}
	if err := json.NewDecoder(fw.Body).Decode(&fullResp); err != nil {
		t.Fatalf("full decode: %v", err)
	}
	if len(fullResp.Items) != 1 || !fullResp.Items[0].Running || !fullResp.Items[0].Attached {
		t.Fatalf("full item = %+v, want running=true attached=true", fullResp.Items)
	}

	// Legacy /v0/sessions handler mirrors alias, bare, and page-only overlay.
	srv := New(fs)
	cityCount.reset()
	rigCount.reset()
	fs.sp.Calls = nil
	lw := httptest.NewRecorder()
	lr := httptest.NewRequest("GET", "/v0/sessions?state=active&alias=mayor&bare=true", nil)
	srv.handleSessionList(lw, lr)
	if lw.Code != http.StatusOK {
		t.Fatalf("legacy status=%d: %s", lw.Code, lw.Body.String())
	}
	var legacyResp struct {
		Items []sessionResponse `json:"items"`
		Total int               `json:"total"`
	}
	if err := json.NewDecoder(lw.Body).Decode(&legacyResp); err != nil {
		t.Fatalf("legacy decode: %v", err)
	}
	if len(legacyResp.Items) != 1 || legacyResp.Total != 1 || legacyResp.Items[0].Alias != "mayor" {
		t.Fatalf("legacy bare alias response = %+v, want 1 mayor item", legacyResp)
	}
	if calls := fs.sp.SnapshotCalls(); len(calls) != 0 {
		t.Fatalf("legacy bare runtime calls = %d, want 0", len(calls))
	}
}
