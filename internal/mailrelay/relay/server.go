// Package relay serves sealed mail and signed public keys for configured city pairs.
//
// A post past a queue limit (the recipient's whole queue, the sender's share
// of it, or the part listed peers may fill together) is refused 429 queue
// before the post rate and the mail ID's length are checked, as a city past
// its share of the hub's queue always was.
package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity/internal/citywriteauth"
	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

const (
	// MaxHeaderBytes bounds request metadata before a grant can be decoded.
	MaxHeaderBytes = 16 << 10
	grantHeader    = "X-GC-Relay-Grant"
	// GenerationHeader identifies the store that assigned the queue numbers.
	GenerationHeader = "X-GC-Relay-Generation"
	// LimitHeader distinguishes exhausted queue space from the post rate limit.
	LimitHeader    = "X-GC-Relay-Limit"
	maxTokenBytes  = 4096
	maxWaitCeiling = 300 * time.Second
)

// Config describes one relay. All processes serving it must share the same store.
// The optional allowed-pairs file lists the city pairs, besides the hub's, that
// may exchange mail and keys: two whitespace-separated city IDs per line, in
// either order, and lines starting with # are comments. Replace it atomically.
// Open and each trust reload read it before they read any signing key and
// again after they have read them all, pinned and registry; Open, which
// copies the registry after the pins, also reads it between the two. A pair
// opens only when every read lists it, so one change of the list, the keys
// directory or the registry while the relay reads them opens no pair that
// neither the state before the change nor the state after it permits. Right
// after the pin scan the keys directory's own list is also read from the
// directory the pins came from, its links resolved, so a keys directory link
// switched around the pin scan never joins one release's list to another's
// pins.
// Not closed: changes made in place in one keys directory during the reads,
// such as its list emptied and a pin written, then both put back; the keys
// directory is the operator's own, and the deployed image carries it
// read-only.
type Config struct {
	Hub, KeysDir, StorePath string
	// AllowedPairs is the allowed-pairs file's path. Empty means the file
	// allowed-pairs in KeysDir. A path of its own lets a deploy keep the list
	// writable while the keys directory stays read-only. Either path is used
	// as given, so the system resolves its links before any ".."; a path
	// that ends in a separator names no file and is a bad copy.
	AllowedPairs            string
	MaxWait, ReloadInterval time.Duration
	PostsPerMinute          int
	// RegistryURL is the key registry's list of city signing keys: https, or
	// http to a loopback host. Empty means the relay signs in pinned cities
	// only. The list is copied once at Open and after each ReloadInterval.
	RegistryURL string
	// RegistryKey signs every read of the registry; nil leaves them unsigned.
	RegistryKey ed25519.PrivateKey
	// RegistryAllowEmpty lets an empty list remove every registry key. Without
	// it an empty list is a bad copy and changes nothing.
	RegistryAllowEmpty bool
	// RegistryTransport carries registry reads; nil means http.DefaultTransport.
	RegistryTransport http.RoundTripper
}

// DefaultConfig supplies operational limits. The hub, store and trust directory
// are required; the registry is off.
func DefaultConfig() Config {
	return Config{MaxWait: 25 * time.Second, ReloadInterval: time.Minute, PostsPerMinute: 60}
}

// trust holds the signing keys and pair permissions for a request.
// It is immutable once published.
type trust struct {
	keys     cityKeys
	verifier *envelope.GrantVerifier
	pairs    map[cityPair]bool
}

// Server is a relay HTTP handler. Close it after its HTTP and maintenance callers exit.
type Server struct {
	config  Config
	store   *store
	trusted atomic.Pointer[trust]
	logger  *log.Logger
	now     func() time.Time
	mu      sync.Mutex
	waiting map[string]chan struct{}
	// A backup can restore the generation along with an earlier counter.
	// Evidence that this process offered a batch must not survive a restore.
	offered map[string]int64

	// keyMu serializes trust reloads. staged is the key set built from
	// pinned and fromRegistry, the keys from each source: a reload stages
	// its keys and publishes staged with its pairs when it ends, so between
	// reloads staged holds the keys in force. missing holds pins absent
	// from the immediately preceding valid scan.
	keyMu        sync.Mutex
	pins         pinSource
	registry     keySource // nil when no registry address is set
	staged       *trust
	pinned       cityKeys
	fromRegistry cityKeys
	missing      map[string]bool
	// pairsAt is where the allowed-pairs file is read.
	pairsAt pairsLocation
	// pairsLogged and heldLogged are the state of the allowed-pairs file and
	// the held pairs that the last pair line logged; a good copy in the same
	// state that changes nothing is silent.
	pairsLogged pairsFile
	heldLogged  map[cityPair]bool
	// pending holds the lines a reload logs about its reads until
	// publishStaged puts the set they report in force.
	pending []string
	// published, when set, sees every trust set as it is published. Tests
	// use it to check each snapshot a reload makes.
	published func(*trust)
}

// publish makes set the trust of every request that follows. After Open the
// caller holds keyMu.
func (s *Server) publish(set *trust) {
	s.trusted.Store(set)
	if s.published != nil {
		s.published(set)
	}
}

// Open validates settings, opens the durable store and loads the initial
// trusted keys. The hub must have a pinned key, which is checked before any
// registry request. With a registry address set it logs whether its reads are
// signed and copies the registry once; a bad copy leaves the relay on pinned
// keys.
func Open(cfg Config, out io.Writer) (*Server, error) {
	return openServer(cfg, out, keysDirectory(cfg.KeysDir))
}

// openServer is Open with pins as the pinned key source, the keys directory
// for Open. A test wraps it to change the inputs between Open's reads.
func openServer(cfg Config, out io.Writer, pins pinSource) (*Server, error) {
	switch {
	case !envelope.ValidCityID(cfg.Hub):
		return nil, errors.New("a valid hub city is required")
	case cfg.StorePath == "" || cfg.KeysDir == "":
		return nil, errors.New("store path and keys directory are required")
	case cfg.PostsPerMinute <= 0 || cfg.ReloadInterval <= 0 || cfg.MaxWait <= 0 || cfg.MaxWait > maxWaitCeiling:
		return nil, errors.New("post rate and reload interval must be positive and maximum wait must be in (0, 300s]")
	}
	registry, err := newRegistryCopy(cfg.RegistryURL, cfg.RegistryKey, cfg.RegistryTransport)
	if err != nil {
		return nil, err
	}
	st, err := openStore(cfg.StorePath)
	if err != nil {
		return nil, fmt.Errorf("open relay store: %w", err)
	}
	s := &Server{config: cfg, store: st, now: time.Now, logger: log.New(out, "", log.LstdFlags|log.LUTC), waiting: make(map[string]chan struct{}), pins: pins, pairsAt: pairsLocationOf(cfg)}
	s.offered = make(map[string]int64)
	if registry != nil {
		s.registry = registry
	}
	// The list is read on both sides of the pin scan, after it also from the
	// directory the pins came from (readAfterPins), and again after the
	// registry copy, so that, for one change of state during the reads, the
	// pairs that open match the pins and the registry keys (openPairs). The
	// hub check needs only the pins, so it refuses to start before any
	// registry request.
	pairsBefore := readPairs(s.pairsAt)
	keysRead, err := s.reloadKeys()
	if err != nil {
		return nil, errors.Join(err, st.db.Close())
	}
	pairsAfterPins := s.readAfterPins(keysRead)
	if s.pinned[cfg.Hub] == nil {
		return nil, errors.Join(fmt.Errorf("hub city %q has no pinned signing key in the keys directory", cfg.Hub), st.db.Close())
	}
	if registry != nil {
		s.logger.Print(registry.signing())
	}
	listed, readErr := s.readRegistry(context.Background())
	s.copyRegistry(context.Background(), listed, readErr, true)
	s.openPairs(pairsBefore, append(pairsAfterPins, readPairs(s.pairsAt))...)
	if err := st.sweep(context.Background(), s.now()); err != nil {
		return nil, errors.Join(err, st.db.Close())
	}
	return s, nil
}

// Close releases the store.
func (s *Server) Close() error { return s.store.db.Close() }

// reloadKeys requires two consecutive valid scans to retire each pin.
// During an unconfirmed absence only confirmed removals may take effect.
// It returns the keys directory the pin scan read, its links resolved, or ""
// when the scan could not resolve it.
func (s *Server) reloadKeys() (string, error) {
	previous := s.missing
	s.missing = nil
	pinned, keysRead, err := s.pins.read(context.Background())
	if err != nil {
		return keysRead, err
	}
	registry, _ := s.unpinned(s.fromRegistry, pinned)
	set, err := s.keySet(pinned, registry)
	if err != nil {
		return keysRead, &pinReadError{reason: "verifier refused the pinned keys", err: err}
	}
	missing := make(map[string]bool)
	for city := range s.pinned {
		if pinned[city] == nil && !previous[city] {
			missing[city] = true
		}
	}
	if len(missing) > 0 {
		kept := maps.Clone(s.pinned)
		for city := range previous {
			if pinned[city] == nil {
				delete(kept, city)
			}
		}
		set, err = s.keySet(kept, s.fromRegistry)
		if err != nil {
			return keysRead, &pinReadError{reason: "verifier refused the retained keys", err: err}
		}
		s.stageKeys(set, kept, s.fromRegistry)
		s.missing = missing
		return keysRead, &pinReadError{reason: fmt.Sprintf("%d pinned key files missing since the last good read", len(missing))}
	}
	s.stageKeys(set, pinned, registry)
	return keysRead, nil
}

// refreshKeys returns the keys directory the pin scan read, as reloadKeys
// does, and reports whether the scan was whole. New registry keys need it
// whole; new pairs need it and a whole registry copy (refreshTrust).
func (s *Server) refreshKeys() (string, bool) {
	keysRead, err := s.reloadKeys()
	if err == nil {
		return keysRead, true
	}
	reason := "pinned keys could not be read"
	var notWhole *pinReadError
	if errors.As(err, &notWhole) {
		reason = notWhole.reason
	}
	s.logAfterPublish("trusted key reload failed; only removals allowed reason=%q", reason)
	return keysRead, false
}

// logAfterPublish holds one line about a reload's reads until publishStaged
// has put the set it reports in force, so a log write that stalls never
// reports a change the relay has not made. The caller holds keyMu after Open.
func (s *Server) logAfterPublish(format string, args ...any) {
	s.pending = append(s.pending, fmt.Sprintf(format, args...))
}

// Maintain refreshes trust and removes expired records until ctx ends.
func (s *Server) Maintain(ctx context.Context) {
	reload := time.NewTicker(s.config.ReloadInterval)
	sweep := time.NewTicker(time.Minute)
	defer reload.Stop()
	defer sweep.Stop()
	s.maintain(ctx, reload.C, sweep.C)
}

// maintain does Maintain's work on the given clock. Each reload tick re-reads
// the pair list, the registry, the pinned keys and the pair list again
// (refreshTrust).
func (s *Server) maintain(ctx context.Context, reload, sweep <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-reload:
			s.refreshTrust(ctx)
		case <-sweep:
			if err := s.store.sweep(ctx, s.now()); err != nil && ctx.Err() == nil {
				s.logger.Print("store sweep failed")
			}
		}
	}
}

type reply struct {
	status      int
	generation  string
	limit       string
	body        []byte
	contentType string
	diagnostic  string
}

func status(code int) reply { return reply{status: code} }

func requestSize(r *http.Request) int {
	n := len(r.Method) + len(r.RequestURI) + len(r.Proto) + len(r.Host) + 16
	for name, values := range r.Header {
		for _, v := range values {
			n += len(name) + len(v) + 4
		}
	}
	return n
}

// ServeHTTP authenticates requests before dispatching any city operation.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	caller, call := "-", "unknown"
	size := 0
	var result reply
	switch {
	case requestSize(r) > MaxHeaderBytes:
		result = status(http.StatusRequestHeaderFieldsTooLarge)
	case r.Method == "GET" && r.URL.EscapedPath() == "/healthz":
		call = "health"
		result = reply{status: 200, body: []byte("ok"), contentType: "text/plain; charset=utf-8"}
	case r.ContentLength > envelope.MaxEnvelopeSize:
		result = status(http.StatusRequestEntityTooLarge)
	default:
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, envelope.MaxEnvelopeSize))
		size = len(body)
		if err != nil {
			result = status(http.StatusBadRequest)
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				result = status(http.StatusRequestEntityTooLarge)
			}
		} else {
			caller, call, result = s.authorize(r, body)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	if result.generation != "" {
		w.Header().Set(GenerationHeader, result.generation)
	}
	if result.limit != "" {
		w.Header().Set(LimitHeader, result.limit)
	}
	if result.contentType != "" {
		w.Header().Set("Content-Type", result.contentType)
	}
	w.WriteHeader(result.status)
	if len(result.body) > 0 {
		if _, err := w.Write(result.body); err != nil {
			result.diagnostic = "write"
		}
	}
	// Only internal category names enter the access log. Driver errors may contain data.
	if result.diagnostic != "" {
		s.logger.Printf("caller=%s call=%s status=%d size=%d error=%s", caller, call, result.status, size, result.diagnostic)
	} else {
		s.logger.Printf("caller=%s call=%s status=%d size=%d", caller, call, result.status, size)
	}
}

func (s *Server) authorize(r *http.Request, body []byte) (string, string, reply) {
	set := s.trusted.Load()
	req := envelope.RequestFromURL(r.Method, r.URL, body)
	tokens := r.Header.Values(grantHeader)
	// Endpoints contain only literal ASCII city IDs and fixed path segments.
	// Reject escapes, including encoded dots or slashes, before interpreting the route.
	tail, ok := strings.CutPrefix(req.Path, "/v1/city/")
	city, route, slash := strings.Cut(tail, "/")
	if !ok || !slash || strings.ContainsAny(req.Path, "%.") || len(tokens) != 1 || len(tokens[0]) > maxTokenBytes || set.verifier == nil {
		return "-", "unknown", status(http.StatusUnauthorized)
	}
	if err := set.verifier.Verify(tokens[0], req); err != nil {
		refusal := status(http.StatusUnauthorized)
		if errors.Is(err, citywriteauth.ErrReplayUnavailable) && !errors.Is(err, citywriteauth.ErrMalformed) {
			refusal.diagnostic = "storage"
		}
		return "-", "verify", refusal
	}
	ctx := r.Context()
	switch {
	case r.Method == "POST" && route == "envelopes" && r.URL.RawQuery == "":
		return city, "post", s.post(ctx, set, city, body)
	case r.Method == "PUT" && route == "key" && r.URL.RawQuery == "":
		stmt, err := envelope.ParseStatement(body)
		if err != nil {
			return city, "publish", status(400)
		}
		if stmt.Verify(city, set.keys[city]) != nil {
			return city, "publish", status(403)
		}
		return city, "publish", dbReply(s.store.publish(ctx, stmt, body, set.keys[city]))
	case r.Method == "PUT" && route == "layouts" && r.URL.RawQuery == "":
		rec, err := envelope.ParseLayoutRecord(body)
		if err != nil {
			return city, "publish-layouts", status(400)
		}
		if rec.Verify(city, set.keys[city]) != nil {
			return city, "publish-layouts", status(403)
		}
		if !rec.Live(s.now()) {
			return city, "publish-layouts", status(400)
		}
		return city, "publish-layouts", dbReply(s.store.publishLayouts(ctx, rec, body, set.keys[city]))
	case r.Method == "GET" && route == "queue" && len(body) == 0:
		result := s.heldRead(ctx, r.URL, city, set.keys[city])
		// Distinguish a refused cursor from a legacy relay rejecting the
		// generation query parameter during rollback.
		if result.status == http.StatusBadRequest {
			result.generation = s.store.generation
		}
		return city, "read", result
	case r.Method == "GET" && strings.HasPrefix(route, "keys/") && len(body) == 0 && r.URL.RawQuery == "":
		return city, "key", s.key(ctx, set, city, strings.TrimPrefix(route, "keys/"))
	case r.Method == "GET" && strings.HasPrefix(route, "layouts/") && len(body) == 0 && r.URL.RawQuery == "":
		return city, "layouts", s.layouts(ctx, set, city, strings.TrimPrefix(route, "layouts/"))
	default:
		return city, "unknown", status(404)
	}
}

func (s *Server) pair(set *trust, caller, peer string) bool {
	return caller != peer && set.keys[caller] != nil && set.keys[peer] != nil &&
		(caller == s.config.Hub || peer == s.config.Hub || set.pairs[unorderedPair(caller, peer)])
}

func dbReply(err error) reply {
	switch {
	case err == nil:
		return status(204)
	case errors.Is(err, errConflict), errors.Is(err, envelope.ErrStaleKey), errors.Is(err, envelope.ErrStaleLayouts):
		return status(409)
	case errors.Is(err, errRate):
		return reply{status: 429, limit: "rate"}
	case errors.Is(err, errQueueFull):
		return reply{status: 429, limit: "queue"}
	case errors.Is(err, errCursor), errors.Is(err, envelope.ErrAddress):
		return status(400)
	case errors.Is(err, sql.ErrNoRows):
		return status(404)
	default:
		return reply{status: 500, diagnostic: "storage"}
	}
}

func (s *Server) post(ctx context.Context, set *trust, city string, body []byte) reply {
	env, err := envelope.ParseEnvelope(body)
	if err != nil {
		return status(400)
	}
	if env.Label.From != city || !s.pair(set, city, env.Label.To) {
		return status(403)
	}
	if err := s.store.post(ctx, env.Label, body, s.config, s.now()); err != nil {
		return dbReply(err)
	}
	s.mu.Lock()
	if wake := s.waiting[env.Label.To]; wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	s.mu.Unlock()
	return status(204)
}

func (s *Server) key(ctx context.Context, set *trust, city, peer string) reply {
	if !s.pair(set, city, peer) {
		return status(403)
	}
	var wire []byte
	if err := s.store.db.QueryRowContext(ctx, "SELECT wire FROM statements WHERE city=?", peer).Scan(&wire); err != nil {
		return dbReply(err)
	}
	stmt, err := envelope.ParseStatement(wire)
	if err != nil {
		return status(500)
	}
	if stmt.Verify(peer, set.keys[peer]) != nil {
		return status(404)
	}
	return reply{status: 200, body: wire, contentType: "application/octet-stream"}
}

// layouts answers a peer's layout record. A record that has run out, that the
// peer's current key did not sign or that this relay cannot read, such as one
// a newer relay stored, is none: the peer then gets the layout every agent reads.
func (s *Server) layouts(ctx context.Context, set *trust, city, peer string) reply {
	if !s.pair(set, city, peer) {
		return status(403)
	}
	var wire []byte
	if err := s.store.db.QueryRowContext(ctx, "SELECT wire FROM layout_records WHERE city=?", peer).Scan(&wire); err != nil {
		return dbReply(err)
	}
	rec, err := envelope.ParseLayoutRecord(wire)
	if err != nil || rec.Verify(peer, set.keys[peer]) != nil || !rec.Live(s.now()) {
		return status(404)
	}
	return reply{status: 200, body: wire, contentType: "application/octet-stream"}
}

func readParams(u *url.URL, maxWait time.Duration, generation string) (int64, time.Duration, error) {
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return 0, 0, err
	}
	values := u.Query()
	var after int64
	wait := maxWait
	var err error
	for name, vs := range values {
		if len(vs) != 1 {
			return 0, 0, errCursor
		}
		switch name {
		case "after":
			after, err = strconv.ParseInt(vs[0], 10, 64)
		case "wait":
			wait, err = time.ParseDuration(vs[0])
		case "generation":
			// Only pre-generation agents omit this signed parameter.
			if vs[0] != generation {
				return 0, 0, errCursor
			}
		default:
			return 0, 0, errCursor
		}
		if err != nil {
			return 0, 0, err
		}
	}
	if after < 0 || wait < 0 {
		return 0, 0, errCursor
	}
	return after, min(wait, maxWait), nil
}

func (s *Server) heldRead(ctx context.Context, u *url.URL, city string, key ed25519.PublicKey) reply {
	after, wait, err := readParams(u, s.config.MaxWait, s.store.generation)
	if err != nil {
		return status(400)
	}
	wake := make(chan struct{}, 1)
	s.mu.Lock()
	if s.waiting[city] != nil {
		s.mu.Unlock()
		return status(409)
	}
	s.waiting[city] = wake
	offered := s.offered[city]
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.waiting, city); s.mu.Unlock() }()
	if err := s.store.acknowledge(ctx, city, after, offered); err != nil {
		return dbReply(err)
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	// A second process can publish through the same store without a local wake.
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	for {
		if !bytes.Equal(key, s.trusted.Load().keys[city]) {
			return status(401)
		}
		batch, err := s.store.read(ctx, city, after)
		if err != nil {
			return dbReply(err)
		}
		if len(batch) > 0 || wait == 0 {
			b, err := json.Marshal(batch)
			if err != nil {
				return status(500)
			}
			if len(batch) > 0 {
				s.mu.Lock()
				s.offered[city] = batch[len(batch)-1].Number
				s.mu.Unlock()
			}
			return reply{status: 200, body: b, contentType: "application/json", generation: s.store.generation}
		}
		select {
		case <-deadline.C:
			wait = 0
		case <-ctx.Done():
			return status(408)
		case <-poll.C:
		case <-wake:
		}
	}
}
