package api

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/cityinit"
	"github.com/gastownhall/gascity/internal/citywriteauth"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// A registered city's key, loaded from the hardened listener's trusted
// directory, delivers mail to the city and does nothing else: its write grant
// is admitted on the mail POST alone. Every other write it signs is refused at
// the gate, before any handler runs. The listener's own inline write key is an
// operator's key and may make every per-city mutation.

const (
	// inlineWriteKid is the hardened listener's own inline write key.
	inlineWriteKid = "operator"

	// mailDeliveryPattern is the one operation a directory key may write.
	mailDeliveryPattern = "POST /v0/city/{cityName}/mail"

	// wantScopeRefusalBody is the gate's answer to a directory key's write
	// on any other operation.
	wantScopeRefusalBody = `{"status":403,"title":"Forbidden","detail":"this key may only deliver mail on this listener"}`
)

// pinWriteAuthEnv clears every environment control the write and read
// verifiers consult, so no test depends on an ambient key, epoch floor or
// city id.
func pinWriteAuthEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"GC_CITY_WRITE_PUBKEY", "GC_CITY_WRITE_REQUIRED", "GC_CITY_WRITE_EPOCH_FLOOR", "GC_CITY_WRITE_CID", "GC_CITY_WRITE_ALLOW_UNVERIFIED",
		"GC_CITY_READ_PUBKEY", "GC_CITY_READ_REQUIRED", "GC_CITY_READ_EPOCH_FLOOR",
	} {
		t.Setenv(name, "")
	}
}

type writeScopeKeys struct {
	dirPub, inlinePub   ed25519.PublicKey
	dirPriv, inlinePriv ed25519.PrivateKey
}

func newWriteScopeKeys(t *testing.T) writeScopeKeys {
	t.Helper()
	var k writeScopeKeys
	k.dirPub, k.dirPriv = mustKeypair(t)
	k.inlinePub, k.inlinePriv = mustKeypair(t)
	return k
}

// writeScopeListener is a hardened listener over a mux that serves
// directoryProbeCity, with directoryKid in its trusted directory and
// inlineWriteKid as its inline write key.
type writeScopeListener struct {
	h     *HardenedAuth
	sm    *SupervisorMux
	state *fakeState
	dir   string
}

func newWriteScopeListener(t *testing.T, keys writeScopeKeys, logf func(string, ...any)) writeScopeListener {
	t.Helper()
	pinWriteAuthEnv(t)
	if logf == nil {
		logf = t.Logf
	}
	dir := t.TempDir()
	writeTrustedKey(t, dir, directoryKid, keys.dirPub)
	state := newFakeState(t)
	sm := newTestSupervisorMux(t, map[string]*fakeState{directoryProbeCity: state}).WithAnyHostAllowed()
	cfg := supervisor.Section{Hardened: supervisor.HardenedListener{
		Port: 8447, TrustedKeysDir: dir, TrustedKeysReloadInterval: "0",
		WriteAuthVerifyKey: inlineWriteKid + ":" + base64.StdEncoding.EncodeToString(keys.inlinePub),
	}}
	h, err := NewHardenedAuth(sm, cfg, logf)
	if err != nil {
		t.Fatalf("NewHardenedAuth: %v", err)
	}
	return writeScopeListener{h: h, sm: sm, state: state, dir: dir}
}

type cityWriteRoute struct {
	method, pattern, path string
}

// perCityWriteRoutes lists every operation the per-city API registers whose
// method is not GET or HEAD, read from the registered operations themselves so
// an operation added later is walked with no edit here. It fails the test when
// the walk does not hold the send-mail operation.
func perCityWriteRoutes(t *testing.T, sm *SupervisorMux) []cityWriteRoute {
	t.Helper()
	const cityRoot = "/v0/city/{cityName}"
	var routes []cityWriteRoute
	for pattern, item := range sm.humaAPI.OpenAPI().Paths {
		if pattern != cityRoot && !strings.HasPrefix(pattern, cityRoot+"/") {
			continue
		}
		path := pathParam.ReplaceAllStringFunc(pattern, func(param string) string {
			if param == "{cityName}" {
				return directoryProbeCity
			}
			return "probe"
		})
		for _, op := range []struct {
			method string
			set    bool
		}{
			{http.MethodPost, item.Post != nil},
			{http.MethodPut, item.Put != nil},
			{http.MethodPatch, item.Patch != nil},
			{http.MethodDelete, item.Delete != nil},
		} {
			if op.set {
				routes = append(routes, cityWriteRoute{op.method, op.method + " " + pattern, path})
			}
		}
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].pattern < routes[j].pattern })
	var sawMail bool
	for _, r := range routes {
		sawMail = sawMail || r.pattern == mailDeliveryPattern
	}
	if !sawMail {
		t.Fatalf("registered per-city writes (%d) lack %s; the walk is not reading the registered operations", len(routes), mailDeliveryPattern)
	}
	return routes
}

// writeWalkExtras are the requests the write gate examines that no registered
// operation names: the raw hook route, a path no handler serves, and the mail
// POST's path spelled four other ways.
func writeWalkExtras() []cityWriteRoute {
	city := "/v0/city/" + directoryProbeCity
	return []cityWriteRoute{
		{http.MethodPost, "POST /v0/city/{cityName}/hook/{name} (raw hook route)", city + "/hook/probe"},
		{http.MethodPost, "POST /v0/city/{cityName}/no-handler-serves-this-write (no handler)", city + "/no-handler-serves-this-write"},
		{http.MethodPost, "POST /v0/city/{cityName}/mail/ (trailing slash)", city + "/mail/"},
		{http.MethodPost, "POST /v0/city/{cityName}%2Fmail (encoded slash)", city + "%2Fmail"},
		{http.MethodPost, "POST /v0/city/{cityName}/./mail (dot segment)", city + "/./mail"},
		{http.MethodPost, "POST /v0/city/{cityName}//mail (doubled slash)", city + "//mail"},
	}
}

// signedWrite builds route's request with body, carrying the anti-forgery
// header and a write grant signed by kid with priv, bound to exactly that
// method, path and body.
func signedWrite(t *testing.T, route cityWriteRoute, body []byte, priv ed25519.PrivateKey, kid, jti string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(route.method, route.path, bytes.NewReader(body))
	r.Header.Set(csrfHeaderName, "true")
	if len(body) != 0 {
		r.Header.Set("Content-Type", "application/json")
	}
	g := grantFor(time.Now(), directoryProbeCity, route.method, r.URL.Path, body, jti)
	g.Kid = kid
	r.Header.Set(writeAuthHeader, mintToken(t, priv, g))
	return r
}

func isScopeRefusal(status int, body string) bool {
	return status == http.StatusForbidden && body == wantScopeRefusalBody
}

// isWriteGateAnswer reports whether status and body are one of the write
// gate's own answers, as opposed to a handler's.
func isWriteGateAnswer(status int, body string) bool {
	if isScopeRefusal(status, body) {
		return true
	}
	for _, p := range []problemBody{
		problemWriteAuthMissingGrant, problemWriteAuthRejected, problemWriteAuthCSRF, problemWriteAuthReadOnly,
		problemWriteAuthBadBody, problemWriteAuthBodyTooLarge, problemWriteAuthBadPath, problemWriteAuthServiceGated,
	} {
		if status == p.status && body == string(p.body) {
			return true
		}
	}
	return false
}

// A1. A directory key's write grant is refused at the gate on every write
// operation the per-city API registers but the mail POST, and on every other
// request the gate examines. Each operation gets a fresh listener, so no
// earlier request's effect shapes a later answer.
func TestHardenedDirectoryKeyWriteRefusedOnEveryOperation(t *testing.T) {
	keys := newWriteScopeKeys(t)
	routes := perCityWriteRoutes(t, newWriteScopeListener(t, keys, nil).sm)
	routes = append(routes, writeWalkExtras()...)
	var refused int
	for i, route := range routes {
		if route.pattern == mailDeliveryPattern {
			continue // A3: the one operation a directory key may write.
		}
		l := newWriteScopeListener(t, keys, func(string, ...any) {})
		status, body := probeRead(l.h, signedWrite(t, route, nil, keys.dirPriv, directoryKid, fmt.Sprintf("dir-walk-%d", i)))
		ok := isScopeRefusal(status, body)
		if ok {
			refused++
		}
		t.Logf("a1 %s -> %d scope-refusal=%t", route.pattern, status, ok)
		if !ok {
			t.Errorf("%s (%s): directory key write answered %d %q, want the scope refusal", route.pattern, route.path, status, body)
		}
	}
	t.Logf("a1 refused %d of %d", refused, len(routes)-1)
}

// A5. The listener's own inline write key is admitted on every operation: the
// answer is the handler's own (or the mux's), never one of the gate's.
func TestHardenedInlineKeyWriteAdmittedOnEveryOperation(t *testing.T) {
	keys := newWriteScopeKeys(t)
	routes := perCityWriteRoutes(t, newWriteScopeListener(t, keys, nil).sm)
	routes = append(routes, writeWalkExtras()...)
	for i, route := range routes {
		l := newWriteScopeListener(t, keys, func(string, ...any) {})
		status, body := probeRead(l.h, signedWrite(t, route, nil, keys.inlinePriv, inlineWriteKid, fmt.Sprintf("inline-walk-%d", i)))
		gate := isWriteGateAnswer(status, body)
		t.Logf("a5 %s -> %d", route.pattern, status)
		if gate || status == 0 {
			t.Errorf("%s (%s): inline key write answered %d %q, want the handler's own answer", route.pattern, route.path, status, body)
		}
	}
}

// serveSigned serves one write to h signed by kid with priv, bound to city
// and to exactly r's method, path, query and body, and returns the answer.
func serveSigned(t *testing.T, h http.Handler, city, method, target string, body []byte, priv ed25519.PrivateKey, kid, jti string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, bytes.NewReader(body))
	r.Header.Set(csrfHeaderName, "true")
	if len(body) != 0 {
		r.Header.Set("Content-Type", "application/json")
	}
	if priv != nil {
		g := grantForQuery(time.Now(), city, method, r.URL.Path, r.URL.RawQuery, body, jti)
		g.Kid = kid
		r.Header.Set(writeAuthHeader, mintToken(t, priv, g))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// namedWriteFixture is a city on which each named write of A2 succeeds: a
// mutable state, a bead, a running session, a stored mail, a formula, a no-op
// sling runner and an initializer that records an unregister.
type namedWriteFixture struct {
	h       *HardenedAuth
	state   *fakeMutatorState
	init    *fakeInitializer
	slung   int
	bead    beads.Bead
	sling   beads.Bead
	session session.Info
	mail    mail.Message
}

const namedStoredSubject = "stored-subject-marker"

// newNamedWriteFixture builds the fixture. Its version 2 formula compiles
// because the city's config leaves formula_v2 at its default, on, and New
// applies it.
func newNamedWriteFixture(t *testing.T, keys writeScopeKeys) *namedWriteFixture {
	t.Helper()
	pinWriteAuthEnv(t)
	f := &namedWriteFixture{state: newFakeMutatorState(t)}
	f.state.cfg.Rigs[0].Prefix = "gc"
	f.state.cityBeadStore = beads.NewMemStore()
	formulaDir := t.TempDir()
	f.state.cfg.FormulaLayers.City = []string{formulaDir}
	writeTestFormula(t, formulaDir, "mol-preview", `
description = "Preview {{issue}}"
formula = "mol-preview"
version = 2

[vars]
[vars.issue]
description = "Issue bead ID"
required = true

[[steps]]
id = "prep"
title = "Prep {{issue}}"
`)
	store := f.state.stores["myrig"]
	var err error
	if f.bead, err = store.Create(beads.Bead{Title: "original title", Type: "task"}); err != nil {
		t.Fatal(err)
	}
	if f.sling, err = store.Create(beads.Bead{Title: "sling me", Type: "task"}); err != nil {
		t.Fatal(err)
	}
	if f.mail, err = f.state.cityMailProv.Send("scribe", "human", namedStoredSubject, "stored body"); err != nil {
		t.Fatal(err)
	}
	f.session = createTestSession(t, f.state.cityBeadStore, f.state.sp, "Listener")
	srv := New(f.state)
	srv.SlingRunnerFunc = func(string, string, map[string]string) (string, error) {
		f.slung++
		return "", nil
	}
	f.init = &fakeInitializer{unregisterResult: &cityinit.UnregisterResult{CityName: f.state.CityName(), CityPath: f.state.CityPath()}}
	sm := NewSupervisorMux(&stateCityResolver{state: f.state}, f.init, false, "test", "", time.Now()).WithAnyHostAllowed()
	sm.cacheMu.Lock()
	sm.cache[f.state.CityName()] = cachedCityServer{state: f.state, srv: srv}
	sm.cacheMu.Unlock()
	dir := t.TempDir()
	writeTrustedKey(t, dir, directoryKid, keys.dirPub)
	if f.h, err = NewHardenedAuth(sm, supervisor.Section{Hardened: supervisor.HardenedListener{
		Port: 8447, TrustedKeysDir: dir, TrustedKeysReloadInterval: "0",
		WriteAuthVerifyKey: inlineWriteKid + ":" + base64.StdEncoding.EncodeToString(keys.inlinePub),
	}}, t.Logf); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *namedWriteFixture) messageCount(t *testing.T) int {
	t.Helper()
	msgs, err := f.state.stores["myrig"].List(beads.ListQuery{Type: "message", TierMode: beads.TierBoth, IncludeClosed: true})
	if err != nil {
		t.Fatal(err)
	}
	return len(msgs)
}

func (f *namedWriteFixture) sessionTraffic() int {
	return len(f.state.sp.SnapshotCalls()) + len(f.state.eventProv.(*events.Fake).Events)
}

// A2. Writes that change the city or answer with its stored data, each on a
// fixture where the inline key's same write succeeds: a directory key's grant
// is refused at the gate, the answer holds none of the stored text, and the
// store is unchanged.
func TestHardenedDirectoryKeyNamedWritesRefused(t *testing.T) {
	keys := newWriteScopeKeys(t)
	for _, tc := range []struct {
		name   string
		write  func(f *namedWriteFixture) (method, path, body string)
		stored string // stored text a successful answer carries
		effect func(t *testing.T, f *namedWriteFixture) string
	}{
		{
			name: "sling",
			write: func(f *namedWriteFixture) (string, string, string) {
				return http.MethodPost, "/sling", `{"target":"myrig/worker","bead":"` + f.sling.ID + `"}`
			},
			effect: func(t *testing.T, f *namedWriteFixture) string {
				b, err := f.state.stores["myrig"].Get(f.sling.ID)
				if err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("routed_to=%q runner_calls=%d", b.Metadata["gc.routed_to"], f.slung)
			},
		},
		{
			name: "session message",
			write: func(f *namedWriteFixture) (string, string, string) {
				return http.MethodPost, "/session/" + f.session.ID + "/messages", `{"message":"hello"}`
			},
			effect: func(_ *testing.T, f *namedWriteFixture) string {
				return fmt.Sprintf("session_traffic=%d", f.sessionTraffic())
			},
		},
		{
			name: "ticket update",
			write: func(f *namedWriteFixture) (string, string, string) {
				return http.MethodPatch, "/bead/" + f.bead.ID, `{"title":"changed by the write"}`
			},
			effect: func(t *testing.T, f *namedWriteFixture) string {
				b, err := f.state.stores["myrig"].Get(f.bead.ID)
				if err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("title=%q", b.Title)
			},
		},
		{
			name: "city PATCH",
			write: func(*namedWriteFixture) (string, string, string) {
				return http.MethodPatch, "", `{"suspended":true}`
			},
			effect: func(_ *testing.T, f *namedWriteFixture) string {
				return fmt.Sprintf("suspended=%t", f.state.cfg.Workspace.Suspended)
			},
		},
		{
			name: "unregister",
			write: func(*namedWriteFixture) (string, string, string) {
				return http.MethodPost, "/unregister", ""
			},
			effect: func(_ *testing.T, f *namedWriteFixture) string {
				return fmt.Sprintf("unregistered=%q", f.init.unregisterReq.CityName)
			},
		},
		{
			name: "formula preview",
			write: func(*namedWriteFixture) (string, string, string) {
				return http.MethodPost, "/formulas/mol-preview/preview", `{"scope_kind":"city","scope_ref":"test-city","target":"worker","vars":{"issue":"BD-123"}}`
			},
			stored: "Prep BD-123",
		},
		{
			name: "reply to a mail the key did not write",
			write: func(f *namedWriteFixture) (string, string, string) {
				return http.MethodPost, "/mail/" + f.mail.ID + "/reply", `{"from":"beta/mayor","body":"an answer"}`
			},
			stored: namedStoredSubject,
			effect: func(t *testing.T, f *namedWriteFixture) string {
				original, err := f.state.cityMailProv.Get(f.mail.ID)
				if err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("messages=%d original_read=%t", f.messageCount(t), original.Read)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			send := func(f *namedWriteFixture, priv ed25519.PrivateKey, kid, jti string) *httptest.ResponseRecorder {
				method, sub, body := tc.write(f)
				return serveSigned(t, f.h, f.state.CityName(), method, cityURL(f.state, sub), []byte(body), priv, kid, jti)
			}
			// The fixture makes the write succeed for the operator's key.
			operator := newNamedWriteFixture(t, keys)
			if w := send(operator, keys.inlinePriv, inlineWriteKid, "named-inline"); w.Code < 200 || w.Code > 299 || (tc.stored != "" && !strings.Contains(w.Body.String(), tc.stored)) {
				t.Fatalf("inline key %s: %d %s, want success", tc.name, w.Code, w.Body.String())
			}

			f := newNamedWriteFixture(t, keys)
			var before string
			if tc.effect != nil {
				before = tc.effect(t, f)
			}
			w := send(f, keys.dirPriv, directoryKid, "named-dir")
			leak := tc.stored != "" && strings.Contains(w.Body.String(), tc.stored)
			t.Logf("a2 %s: directory key -> %d stored-text-in-answer=%t", tc.name, w.Code, leak)
			if !isScopeRefusal(w.Code, w.Body.String()) {
				t.Errorf("directory key %s: %d %s, want the scope refusal", tc.name, w.Code, w.Body.String())
			}
			if leak {
				t.Errorf("directory key %s: answer carries the stored %q", tc.name, tc.stored)
			}
			if tc.effect != nil {
				after := tc.effect(t, f)
				t.Logf("a2 %s: before %s, after %s", tc.name, before, after)
				if after != before {
					t.Errorf("directory key %s changed the city: before %s, after %s", tc.name, before, after)
				}
			}
		})
	}
}

// A3. A directory key's mail POST is delivered as before: 201, in the
// recipient's mailbox, with the same answer; an Idempotency-Key repeated with
// the same body returns the first message and with another body the mismatch.
func TestHardenedDirectoryKeyDeliversMail(t *testing.T) {
	keys := newWriteScopeKeys(t)
	l := newWriteScopeListener(t, keys, nil)
	mailPath := "/v0/city/" + directoryProbeCity + "/mail"
	body := []byte(`{"from":"beta/mayor","to":"human","subject":"from beta","body":"hello"}`)
	w := serveSigned(t, l.h, directoryProbeCity, http.MethodPost, mailPath, body, keys.dirPriv, directoryKid, "a3-send")
	if w.Code != http.StatusCreated {
		t.Fatalf("directory key mail POST = %d %s, want 201", w.Code, w.Body.String())
	}
	var sent mail.Message
	if err := json.Unmarshal(w.Body.Bytes(), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.From != "beta/mayor" || sent.To != "human" || sent.Subject != "from beta" || sent.Body != "hello" || sent.ThreadID == "" {
		t.Fatalf("delivered message = %+v", sent)
	}
	inbox, err := l.state.cityMailProv.Inbox("human")
	if err != nil || len(inbox) != 1 || inbox[0].ID != sent.ID {
		t.Fatalf("recipient inbox = %+v, %v; want the delivered message", inbox, err)
	}

	keyed := func(body []byte, jti string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, mailPath, bytes.NewReader(body))
		r.Header.Set(csrfHeaderName, "true")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", "a3-retry")
		g := grantFor(time.Now(), directoryProbeCity, http.MethodPost, mailPath, body, jti)
		g.Kid = directoryKid
		r.Header.Set(writeAuthHeader, mintToken(t, keys.dirPriv, g))
		rec := httptest.NewRecorder()
		l.h.ServeHTTP(rec, r)
		return rec
	}
	first, repeat := keyed(body, "a3-keyed-1"), keyed(body, "a3-keyed-2")
	if first.Code != http.StatusCreated || repeat.Code != http.StatusCreated {
		t.Fatalf("keyed send and repeat = %d %s, %d %s", first.Code, first.Body.String(), repeat.Code, repeat.Body.String())
	}
	var a, b mail.Message
	if err := json.Unmarshal(first.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(repeat.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if a.ID == "" || a.ID != b.ID {
		t.Fatalf("repeat answered %q, want the first message %q", b.ID, a.ID)
	}
	if other := keyed([]byte(`{"from":"beta/mayor","to":"human","subject":"another body"}`), "a3-keyed-3"); other.Code != http.StatusUnprocessableEntity {
		t.Fatalf("same Idempotency-Key, other body = %d %s, want 422", other.Code, other.Body.String())
	}
}

// nonMailWrite is a write no directory key may make: marking a stored mail
// read. The operator's key reaches the handler, which answers 404 for an id
// it does not hold.
func nonMailWrite(city string) string { return "/v0/city/" + city + "/mail/probe/read" }

// A6. The refusal is given only after the grant verified in full, so a caller
// without a registered key learns nothing of which key ids are registered.
func TestHardenedScopeRefusalRules(t *testing.T) {
	keys := newWriteScopeKeys(t)
	l := newWriteScopeListener(t, keys, nil)
	target := nonMailWrite(directoryProbeCity)
	_, strangerPriv := mustKeypair(t)

	if w := serveSigned(t, l.h, directoryProbeCity, http.MethodPost, target, nil, nil, "", ""); w.Code != problemWriteAuthMissingGrant.status || w.Body.String() != string(problemWriteAuthMissingGrant.body) {
		t.Errorf("(a) unsigned non-mail write = %d %s, want the gate's 401", w.Code, w.Body.String())
	}
	for _, tc := range []struct {
		what string
		priv ed25519.PrivateKey
		kid  string
	}{
		{"a key the listener does not hold", strangerPriv, "gamma"},
		{"a directory key id signed by another key", strangerPriv, directoryKid},
	} {
		if w := serveSigned(t, l.h, directoryProbeCity, http.MethodPost, target, nil, tc.priv, tc.kid, "a6-"+tc.kid); w.Code != problemWriteAuthRejected.status || w.Body.String() != string(problemWriteAuthRejected.body) {
			t.Errorf("(b) %s = %d %s, want the old 403", tc.what, w.Code, w.Body.String())
		}
	}

	r := httptest.NewRequest(http.MethodPost, target, nil)
	g := grantFor(time.Now(), directoryProbeCity, http.MethodPost, target, nil, "a6-spent")
	g.Kid = directoryKid
	token := mintToken(t, keys.dirPriv, g)
	same := func() *httptest.ResponseRecorder {
		r := r.Clone(r.Context())
		r.Header.Set(csrfHeaderName, "true")
		r.Header.Set(writeAuthHeader, token)
		w := httptest.NewRecorder()
		l.h.ServeHTTP(w, r)
		return w
	}
	if w := same(); !isScopeRefusal(w.Code, w.Body.String()) {
		t.Errorf("(c) directory key non-mail write = %d %s, want the scope refusal", w.Code, w.Body.String())
	}
	if w := same(); w.Code != problemWriteAuthRejected.status || w.Body.String() != string(problemWriteAuthRejected.body) {
		t.Errorf("(c) the same grant again = %d %s, want the old 403", w.Code, w.Body.String())
	}
	if w := serveSigned(t, l.h, directoryProbeCity, http.MethodPost, target, nil, keys.dirPriv, directoryKid, "a6-fresh"); !isScopeRefusal(w.Code, w.Body.String()) {
		t.Errorf("(c) a fresh grant = %d %s, want the scope refusal", w.Code, w.Body.String())
	}
	for i := range 5 {
		serveSigned(t, l.h, directoryProbeCity, http.MethodPost, target, nil, keys.dirPriv, directoryKid, fmt.Sprintf("a6-more-%d", i))
	}
	mailPath := "/v0/city/" + directoryProbeCity + "/mail"
	body := []byte(`{"from":"beta/mayor","to":"human","subject":"still delivered"}`)
	if w := serveSigned(t, l.h, directoryProbeCity, http.MethodPost, mailPath, body, keys.dirPriv, directoryKid, "a6-mail"); w.Code != http.StatusCreated {
		t.Errorf("(d) mail POST after refusals = %d %s, want 201", w.Code, w.Body.String())
	}
	if w := serveSigned(t, l.h, "elsewhere", http.MethodPost, mailPath, body, keys.dirPriv, directoryKid, "a6-other-city"); w.Code != problemWriteAuthRejected.status || w.Body.String() != string(problemWriteAuthRejected.body) {
		t.Errorf("(e) a grant for another city = %d %s, want the old 403", w.Code, w.Body.String())
	}
}

// probeKeyClass sends a mail POST and a non-mail write under kid and reports
// whether each was admitted (the handler's answer) or refused, and how.
func probeKeyClass(t *testing.T, h http.Handler, priv ed25519.PrivateKey, kid, jti string) (mailStatus int, nonMail string) {
	t.Helper()
	body := []byte(`{"from":"` + kid + `/mayor","to":"human","subject":"probe"}`)
	mailStatus = serveSigned(t, h, directoryProbeCity, http.MethodPost, "/v0/city/"+directoryProbeCity+"/mail", body, priv, kid, jti+"-mail").Code
	w := serveSigned(t, h, directoryProbeCity, http.MethodPost, nonMailWrite(directoryProbeCity), nil, priv, kid, jti+"-other")
	switch {
	case isScopeRefusal(w.Code, w.Body.String()):
		nonMail = "scope"
	case w.Code == problemWriteAuthRejected.status && w.Body.String() == string(problemWriteAuthRejected.body):
		nonMail = "rejected"
	case isWriteGateAnswer(w.Code, w.Body.String()):
		nonMail = "gate"
	default:
		nonMail = "admitted"
	}
	return mailStatus, nonMail
}

// A7. A key's class holds across reloads: no directory key is ever wide, and
// the inline key never stops being wide.
func TestHardenedKeyClassAcrossReloads(t *testing.T) {
	keys := newWriteScopeKeys(t)
	l := newWriteScopeListener(t, keys, nil)
	assertClass := func(stage string, priv ed25519.PrivateKey, kid string, wantMail int, wantOther string) {
		t.Helper()
		gotMail, gotOther := probeKeyClass(t, l.h, priv, kid, stage+"-"+kid)
		if gotMail != wantMail || gotOther != wantOther {
			t.Errorf("%s: key %s mail=%d non-mail=%s, want mail=%d non-mail=%s", stage, kid, gotMail, gotOther, wantMail, wantOther)
		}
	}
	gammaPub, gammaPriv := mustKeypair(t)
	assertClass("boot", keys.dirPriv, directoryKid, http.StatusCreated, "scope")
	assertClass("boot", keys.inlinePriv, inlineWriteKid, http.StatusCreated, "admitted")

	writeTrustedKey(t, l.dir, "gamma", gammaPub)
	if err := l.h.Reload(); err != nil {
		t.Fatal(err)
	}
	assertClass("added", gammaPriv, "gamma", http.StatusCreated, "scope")

	if err := os.Remove(filepath.Join(l.dir, "gamma.pub")); err != nil {
		t.Fatal(err)
	}
	if err := l.h.Reload(); err != nil {
		t.Fatal(err)
	}
	assertClass("removed", gammaPriv, "gamma", http.StatusForbidden, "rejected")

	if err := os.WriteFile(filepath.Join(l.dir, "bad.pub"), []byte("malformed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.h.Reload(); err == nil {
		t.Fatal("malformed directory file reloaded")
	}
	assertClass("failed-reload", keys.dirPriv, directoryKid, http.StatusCreated, "scope")
	assertClass("failed-reload", keys.inlinePriv, inlineWriteKid, http.StatusCreated, "admitted")
	if err := os.Remove(filepath.Join(l.dir, "bad.pub")); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(l.dir, directoryKid+".pub")); err != nil {
		t.Fatal(err)
	}
	if err := l.h.Reload(); err != nil {
		t.Fatal(err)
	}
	assertClass("emptied", keys.dirPriv, directoryKid, http.StatusForbidden, "rejected")
	assertClass("emptied", keys.inlinePriv, inlineWriteKid, http.StatusCreated, "admitted")

	writeTrustedKey(t, l.dir, directoryKid, keys.dirPub)
	if err := l.h.Reload(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for n := range 4 {
		wg.Go(func() {
			for i := range 15 {
				jti := fmt.Sprintf("loop-%d-%d", n, i)
				if _, other := probeKeyClass(t, l.h, keys.dirPriv, directoryKid, jti+"-dir"); other != "scope" {
					t.Errorf("directory key non-mail write during reloads: %s", other)
				}
				if _, other := probeKeyClass(t, l.h, keys.inlinePriv, inlineWriteKid, jti+"-inline"); other != "admitted" {
					t.Errorf("inline key write during reloads: %s", other)
				}
			}
		})
	}
	for range 20 {
		if err := l.h.Reload(); err != nil {
			t.Error(err)
		}
	}
	wg.Wait()
}

// A7. One public key written both as a directory file and inline under another
// key id is wide through the inline id and narrow through the file's: the
// operator granted the inline id on purpose.
func TestHardenedSamePublicKeyInlineAndInDirectory(t *testing.T) {
	pinWriteAuthEnv(t)
	pub, priv := mustKeypair(t)
	dir := t.TempDir()
	writeTrustedKey(t, dir, "filed", pub)
	sm := newTestSupervisorMux(t, map[string]*fakeState{directoryProbeCity: newFakeState(t)}).WithAnyHostAllowed()
	h, err := NewHardenedAuth(sm, supervisor.Section{Hardened: supervisor.HardenedListener{
		Port: 8447, TrustedKeysDir: dir, TrustedKeysReloadInterval: "0",
		WriteAuthVerifyKey: "inlined:" + base64.StdEncoding.EncodeToString(pub),
	}}, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if _, other := probeKeyClass(t, h, priv, "inlined", "inlined"); other != "admitted" {
		t.Errorf("through the inline key id: %s, want admitted", other)
	}
	if _, other := probeKeyClass(t, h, priv, "filed", "filed"); other != "scope" {
		t.Errorf("through the directory key id: %s, want scope", other)
	}
}

// logCapture collects the lines a hardened listener logs.
type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *logCapture) logf(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, fmt.Sprintf(format, args...))
}

// take returns the record lines logged since the last call.
func (c *logCapture) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, line := range c.lines {
		if strings.HasPrefix(line, "hardened write: ") {
			out = append(out, line)
		}
	}
	c.lines = nil
	return out
}

// A9. Every write the gate decides with a grant writes exactly one record
// line, with the key that signed it, and nothing of the request.
func TestHardenedWriteRecord(t *testing.T) {
	keys := newWriteScopeKeys(t)
	capture := &logCapture{}
	l := newWriteScopeListener(t, keys, capture.logf)
	capture.take()
	const markerSubject, markerBody, markerFrom, markerQuery, markerID = "subject-marker", "body-marker", "from-marker", "query-marker", "pathid-marker"
	mailPath := "/v0/city/" + directoryProbeCity + "/mail"
	mailBody := []byte(`{"from":"` + markerFrom + `","to":"human","subject":"` + markerSubject + `","body":"` + markerBody + `"}`)

	type sent struct {
		what  string
		w     *httptest.ResponseRecorder
		token string
		want  string // the exact record line, req_id appended from the answer
	}
	var all []sent
	send := func(what, method, target string, body []byte, g *citywriteauth.Grant, priv ed25519.PrivateKey, want string) {
		t.Helper()
		r := httptest.NewRequest(method, target, bytes.NewReader(body))
		r.Header.Set(csrfHeaderName, "true")
		if len(body) != 0 {
			r.Header.Set("Content-Type", "application/json")
		}
		token := ""
		if g != nil {
			token = mintToken(t, priv, *g)
			r.Header.Set(writeAuthHeader, token)
		}
		w := httptest.NewRecorder()
		l.h.ServeHTTP(w, r)
		all = append(all, sent{what, w, token, want})
	}
	grant := func(method, target string, body []byte, kid, jti string) *citywriteauth.Grant {
		u := httptest.NewRequest(method, target, nil).URL
		g := grantForQuery(time.Now(), directoryProbeCity, method, u.Path, u.RawQuery, body, jti)
		g.Kid = kid
		return &g
	}
	mailOp := `op="POST /v0/city/{cityName}/mail"`
	readOp := `op="POST /v0/city/{cityName}/mail/{id}/read"`
	city := `city="` + directoryProbeCity + `"`

	send("delivery", http.MethodPost, mailPath+"?q="+markerQuery, mailBody, grant(http.MethodPost, mailPath+"?q="+markerQuery, mailBody, directoryKid, "rec-deliver"), keys.dirPriv,
		`decision=admitted kid="beta" key=directory `+mailOp+` `+city+` status=201 reason=ok`)
	readPath := "/v0/city/" + directoryProbeCity + "/mail/" + markerID + "/read"
	send("scope refusal", http.MethodPost, readPath, nil, grant(http.MethodPost, readPath, nil, directoryKid, "rec-scope"), keys.dirPriv,
		`decision=refused kid="beta" key=directory `+readOp+` `+city+` status=403 reason=scope`)
	send("inline key, handler error", http.MethodPost, readPath, nil, grant(http.MethodPost, readPath, nil, inlineWriteKid, "rec-inline-404"), keys.inlinePriv,
		`decision=admitted kid="operator" key=inline `+readOp+` `+city+` status=404 reason=ok`)
	send("inline key, delivered", http.MethodPost, mailPath, mailBody, grant(http.MethodPost, mailPath, mailBody, inlineWriteKid, "rec-inline-201"), keys.inlinePriv,
		`decision=admitted kid="operator" key=inline `+mailOp+` `+city+` status=201 reason=ok`)
	_, strangerPriv := mustKeypair(t)
	send("bad signature", http.MethodPost, mailPath, mailBody, grant(http.MethodPost, mailPath, mailBody, directoryKid, "rec-badsig"), strangerPriv,
		`decision=refused kid="" key=none `+mailOp+` `+city+` status=403 reason=bad-signature`)
	expired := grant(http.MethodPost, mailPath, mailBody, directoryKid, "rec-expired")
	expired.IAT, expired.Exp = time.Now().Add(-2*time.Minute).Unix(), time.Now().Add(-time.Minute).Unix()
	send("expired", http.MethodPost, mailPath, mailBody, expired, keys.dirPriv,
		`decision=refused kid="" key=none `+mailOp+` `+city+` status=403 reason=expired`)
	replayed := grant(http.MethodPost, mailPath, mailBody, directoryKid, "rec-deliver")
	send("replay", http.MethodPost, mailPath, mailBody, replayed, keys.dirPriv,
		`decision=refused kid="" key=none `+mailOp+` `+city+` status=403 reason=replay`)

	lines := capture.take()
	for i, s := range all {
		if i >= len(lines) {
			t.Errorf("%s: no record line", s.what)
			continue
		}
		want := "hardened write: " + s.want + " req_id=" + s.w.Header().Get("X-GC-Request-Id")
		if s.w.Header().Get("X-GC-Request-Id") == "" {
			t.Errorf("%s: no request id on the answer", s.what)
		}
		if lines[i] != want {
			t.Errorf("%s: record line\n  %q\nwant\n  %q", s.what, lines[i], want)
		}
		for _, forbidden := range []string{markerSubject, markerBody, markerFrom, markerQuery, markerID, s.token, base64.StdEncoding.EncodeToString(keys.dirPub), base64.StdEncoding.EncodeToString(keys.inlinePub), "rec-", "\n"} {
			if forbidden != "" && strings.Contains(lines[i], forbidden) {
				t.Errorf("%s: record line %q holds %q", s.what, lines[i], forbidden)
			}
		}
	}
	if len(lines) != len(all) {
		t.Errorf("%d record lines for %d writes: %q", len(lines), len(all), lines)
	}
	if w := serveSigned(t, l.h, directoryProbeCity, http.MethodPost, mailPath, mailBody, nil, "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned write = %d", w.Code)
	}
	if lines := capture.take(); len(lines) != 0 {
		t.Errorf("unsigned write logged %q, want no record line", lines)
	}
}

// A9. A key id with a space or a quote stays inside its quotes.
func TestHardenedWriteRecordQuotesTheKeyID(t *testing.T) {
	pinWriteAuthEnv(t)
	pub, priv := mustKeypair(t)
	const kid = `ops "night" shift`
	capture := &logCapture{}
	sm := newTestSupervisorMux(t, map[string]*fakeState{directoryProbeCity: newFakeState(t)}).WithAnyHostAllowed()
	h, err := NewHardenedAuth(sm, supervisor.Section{Hardened: supervisor.HardenedListener{
		Port: 8447, WriteAuthVerifyKey: kid + ":" + base64.StdEncoding.EncodeToString(pub),
	}}, capture.logf)
	if err != nil {
		t.Fatal(err)
	}
	capture.take()
	w := serveSigned(t, h, directoryProbeCity, http.MethodPost, nonMailWrite(directoryProbeCity), nil, priv, kid, "quoted")
	lines := capture.take()
	if len(lines) != 1 || !strings.Contains(lines[0], " kid="+strconv.Quote(kid)+" key=inline ") || !strings.Contains(lines[0], fmt.Sprintf(" status=%d ", w.Code)) {
		t.Fatalf("record lines %q for kid %q", lines, kid)
	}
}

const (
	opAllowed = "allowed"
	opRefused = "refused"
)

// directoryKeyWriteDecisions holds one row for each registered per-city
// operation that is not GET or HEAD: what a directory key's write grant gets
// there. An operation added later fails TestHardenedDirectoryKeyWriteDecisions
// until it has a row; the gate refuses it for a directory key meanwhile.
var directoryKeyWriteDecisions = []struct{ op, decision string }{
	{"DELETE /v0/city/{cityName}/agent/{base}", opRefused},
	{"DELETE /v0/city/{cityName}/agent/{dir}/{base}", opRefused},
	{"DELETE /v0/city/{cityName}/bead/{id}", opRefused},
	{"DELETE /v0/city/{cityName}/convoy/{id}", opRefused},
	{"DELETE /v0/city/{cityName}/extmsg/adapters", opRefused},
	{"DELETE /v0/city/{cityName}/extmsg/participants", opRefused},
	{"DELETE /v0/city/{cityName}/formulas/{name}", opRefused},
	{"DELETE /v0/city/{cityName}/mail/{id}", opRefused},
	{"DELETE /v0/city/{cityName}/packs/{name}", opRefused},
	{"DELETE /v0/city/{cityName}/patches/agent/{base}", opRefused},
	{"DELETE /v0/city/{cityName}/patches/agent/{dir}/{base}", opRefused},
	{"DELETE /v0/city/{cityName}/patches/provider/{name}", opRefused},
	{"DELETE /v0/city/{cityName}/patches/rig/{name}", opRefused},
	{"DELETE /v0/city/{cityName}/provider/{name}", opRefused},
	{"DELETE /v0/city/{cityName}/rig/{name}", opRefused},
	{"DELETE /v0/city/{cityName}/workflow/{workflow_id}", opRefused},
	{"PATCH /v0/city/{cityName}", opRefused},
	{"PATCH /v0/city/{cityName}/agent/{base}", opRefused},
	{"PATCH /v0/city/{cityName}/agent/{dir}/{base}", opRefused},
	{"PATCH /v0/city/{cityName}/bead/{id}", opRefused},
	{"PATCH /v0/city/{cityName}/provider/{name}", opRefused},
	{"PATCH /v0/city/{cityName}/rig/{name}", opRefused},
	{"PATCH /v0/city/{cityName}/session/{id}", opRefused},
	{"POST /v0/city/{cityName}/agent/{base}/{action}", opRefused},
	{"POST /v0/city/{cityName}/agent/{dir}/{base}/{action}", opRefused},
	{"POST /v0/city/{cityName}/agents", opRefused},
	{"POST /v0/city/{cityName}/bead/{id}/assign", opRefused},
	{"POST /v0/city/{cityName}/bead/{id}/close", opRefused},
	{"POST /v0/city/{cityName}/bead/{id}/reopen", opRefused},
	{"POST /v0/city/{cityName}/bead/{id}/update", opRefused},
	{"POST /v0/city/{cityName}/beads", opRefused},
	{"POST /v0/city/{cityName}/convoy/{id}/add", opRefused},
	{"POST /v0/city/{cityName}/convoy/{id}/close", opRefused},
	{"POST /v0/city/{cityName}/convoy/{id}/remove", opRefused},
	{"POST /v0/city/{cityName}/convoys", opRefused},
	{"POST /v0/city/{cityName}/events", opRefused},
	{"POST /v0/city/{cityName}/events/rotate", opRefused},
	{"POST /v0/city/{cityName}/extmsg/adapters", opRefused},
	{"POST /v0/city/{cityName}/extmsg/bind", opRefused},
	{"POST /v0/city/{cityName}/extmsg/groups", opRefused},
	{"POST /v0/city/{cityName}/extmsg/inbound", opRefused},
	{"POST /v0/city/{cityName}/extmsg/outbound", opRefused},
	{"POST /v0/city/{cityName}/extmsg/participants", opRefused},
	{"POST /v0/city/{cityName}/extmsg/transcript/ack", opRefused},
	{"POST /v0/city/{cityName}/extmsg/unbind", opRefused},
	{"POST /v0/city/{cityName}/formulas/{name}/preview", opRefused},
	{"POST /v0/city/{cityName}/formulas/{name}/validate", opRefused},
	{"POST /v0/city/{cityName}/mail", opAllowed},
	{"POST /v0/city/{cityName}/mail/{id}/archive", opRefused},
	{"POST /v0/city/{cityName}/mail/{id}/mark-unread", opRefused},
	{"POST /v0/city/{cityName}/mail/{id}/read", opRefused},
	{"POST /v0/city/{cityName}/mail/{id}/reply", opRefused},
	{"POST /v0/city/{cityName}/maintenance/dolt-gc", opRefused},
	{"POST /v0/city/{cityName}/order/{name}/disable", opRefused},
	{"POST /v0/city/{cityName}/order/{name}/enable", opRefused},
	{"POST /v0/city/{cityName}/order/{name}/run", opRefused},
	{"POST /v0/city/{cityName}/packs", opRefused},
	{"POST /v0/city/{cityName}/providers", opRefused},
	{"POST /v0/city/{cityName}/rig/{name}/{action}", opRefused},
	{"POST /v0/city/{cityName}/rigs", opRefused},
	{"POST /v0/city/{cityName}/runs/{run_id}/cancel", opRefused},
	{"POST /v0/city/{cityName}/service/{name}/restart", opRefused},
	{"POST /v0/city/{cityName}/session/{id}/close", opRefused},
	{"POST /v0/city/{cityName}/session/{id}/kill", opRefused},
	{"POST /v0/city/{cityName}/session/{id}/messages", opRefused},
	{"POST /v0/city/{cityName}/session/{id}/permission-mode", opRefused},
	{"POST /v0/city/{cityName}/session/{id}/rename", opRefused},
	{"POST /v0/city/{cityName}/session/{id}/respond", opRefused},
	{"POST /v0/city/{cityName}/session/{id}/stop", opRefused},
	{"POST /v0/city/{cityName}/session/{id}/submit", opRefused},
	{"POST /v0/city/{cityName}/session/{id}/suspend", opRefused},
	{"POST /v0/city/{cityName}/session/{id}/wake", opRefused},
	{"POST /v0/city/{cityName}/sessions", opRefused},
	{"POST /v0/city/{cityName}/sling", opRefused},
	{"POST /v0/city/{cityName}/unregister", opRefused},
	{"PUT /v0/city/{cityName}/formulas/{name}", opRefused},
	{"PUT /v0/city/{cityName}/patches/agents", opRefused},
	{"PUT /v0/city/{cityName}/patches/providers", opRefused},
	{"PUT /v0/city/{cityName}/patches/rigs", opRefused},
}

// A8. Every registered write operation has a decision, every decision names a
// registered operation, and the operations marked allowed are exactly the
// gate's allow table: the send-mail operation, under the pattern the mux
// itself returns for a plain mail POST.
func TestHardenedDirectoryKeyWriteDecisions(t *testing.T) {
	keys := newWriteScopeKeys(t)
	sm := newWriteScopeListener(t, keys, nil).sm
	registered := map[string]bool{}
	for _, route := range perCityWriteRoutes(t, sm) {
		registered[route.pattern] = true
	}
	decided := map[string]string{}
	for _, row := range directoryKeyWriteDecisions {
		if _, dup := decided[row.op]; dup {
			t.Errorf("operation %q has two rows", row.op)
		}
		if row.decision != opAllowed && row.decision != opRefused {
			t.Errorf("operation %q: decision %q, want %s or %s", row.op, row.decision, opAllowed, opRefused)
		}
		decided[row.op] = row.decision
		if !registered[row.op] {
			t.Errorf("row %q names no registered operation", row.op)
		}
	}
	for op := range registered {
		if _, ok := decided[op]; !ok {
			t.Errorf("registered operation %q has no row: decide whether a registered city's key may make it", op)
		}
	}
	allowed := map[string]bool{}
	for op, decision := range decided {
		if decision == opAllowed {
			allowed[op] = true
		}
	}
	if len(allowed) != len(directoryKeyWriteOperations) {
		t.Errorf("allowed rows %v, allow table %v", allowed, directoryKeyWriteOperations)
	}
	for op := range directoryKeyWriteOperations {
		if !allowed[op] {
			t.Errorf("allow table entry %q is not an allowed row", op)
		}
	}
	t.Logf("a8 %d registered write operations, %d allowed for a directory key", len(registered), len(allowed))

	sendMail := sm.humaAPI.OpenAPI().Paths["/v0/city/{cityName}/mail"]
	if sendMail == nil || sendMail.Post == nil || sendMail.Post.OperationID != "send-mail" {
		t.Fatalf("the mail POST is not the send-mail operation: %+v", sendMail)
	}
	if _, ok := directoryKeyWriteOperations[mailDeliveryPattern]; !ok || len(directoryKeyWriteOperations) != 1 {
		t.Fatalf("allow table %v, want exactly %q", directoryKeyWriteOperations, mailDeliveryPattern)
	}
	_, pattern := sm.humaMux.Handler(httptest.NewRequest(http.MethodPost, "/v0/city/"+directoryProbeCity+"/mail", nil))
	if pattern != mailDeliveryPattern {
		t.Fatalf("the mux returns pattern %q for a plain mail POST, want %q", pattern, mailDeliveryPattern)
	}
	if string(problemWriteAuthScope.body) != wantScopeRefusalBody || problemWriteAuthScope.status != http.StatusForbidden {
		t.Fatalf("scope refusal = %d %s, want 403 %s", problemWriteAuthScope.status, problemWriteAuthScope.body, wantScopeRefusalBody)
	}
}
