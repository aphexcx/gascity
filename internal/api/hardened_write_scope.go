package api

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"path"

	"github.com/gastownhall/gascity/internal/citywriteauth"
)

// The hardened listener's write gate tells an operator's key from a registered
// city's. An inline write key, set in the listener's own settings, is an
// operator's key and may make every per-city mutation. Any other key, in
// practice one loaded from the trusted directory, proves the right to deliver
// mail to this city and nothing else: its grant is admitted on the operations
// of directoryKeyWriteOperations alone and refused at the gate everywhere else.

// directoryKeyWriteOperations is the allow table: the mux patterns a write
// grant signed by a key that is not an inline write key may reach. The default
// is refuse, so an operation added later is refused for such a key until it is
// listed here.
var directoryKeyWriteOperations = map[string]struct{}{
	"POST /v0/city/{cityName}/mail": {},
}

// problemWriteAuthScope refuses a registered city's key a write it may not
// make. It is given only after the grant verified in full, so only the holder
// of a registered key ever sees it.
var problemWriteAuthScope = problemBody{
	status: http.StatusForbidden,
	body:   []byte(`{"status":403,"title":"Forbidden","detail":"this key may only deliver mail on this listener"}`),
}

// Record line fields: the class of the key that signed a decided write.
const (
	writeKeyInline    = "inline"
	writeKeyDirectory = "directory"
	writeKeyNone      = "none"
)

// hardenedWriteScope narrows the hardened listener's write gate by key and
// records every write the gate decides with a grant.
type hardenedWriteScope struct {
	// inline holds the inline write key ids, fixed at startup. A key id
	// cannot be both inline and in the directory.
	inline map[string]struct{}
	// mux is the mux that dispatches every request the gate passes on.
	mux *http.ServeMux
	// logf is the listener's own log.
	logf func(string, ...any)
}

func newHardenedWriteScope(inline map[string]ed25519.PublicKey, mux *http.ServeMux, logf func(string, ...any)) *hardenedWriteScope {
	kids := make(map[string]struct{}, len(inline))
	for kid := range inline {
		kids[kid] = struct{}{}
	}
	return &hardenedWriteScope{inline: kids, mux: mux, logf: logf}
}

// operation returns the pattern the mux will dispatch r to, and whether r is
// one of the allow table's operations. The mux is asked, not the path parsed:
// a request is allowed only when its path is already the mux's canonical form
// (the mux answers any other spelling with a redirect, and names the pattern
// the redirect would reach) and the pattern the mux returns is in the table.
func (s *hardenedWriteScope) operation(r *http.Request) (pattern string, allowed bool) {
	_, pattern = s.mux.Handler(r)
	escaped := r.URL.EscapedPath()
	if path.Clean(escaped) != escaped {
		return pattern, false
	}
	_, allowed = directoryKeyWriteOperations[pattern]
	return pattern, allowed
}

// serve passes on r, whose grant verified under kid, or refuses it. An inline
// key is admitted on every operation. Any other key is admitted on an allowed
// operation only, and the key id goes on with the request as a delivery's. Each
// decision writes one record line.
func (s *hardenedWriteScope) serve(w http.ResponseWriter, r *http.Request, city, kid string, next http.Handler) {
	op, allowed := s.operation(r)
	class := writeKeyInline
	if _, inline := s.inline[kid]; !inline {
		class = writeKeyDirectory
		if !allowed {
			s.record(w, "refused", kid, class, op, city, problemWriteAuthScope.status, "scope")
			problemWriteAuthScope.writeTo(w)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), deliveringKidKey{}, kid))
	}
	rw := &responseWriter{ResponseWriter: w, status: http.StatusOK}
	answered := false
	defer func() {
		status := rw.status
		if !answered {
			status = http.StatusInternalServerError // a panic, answered by withRecovery
		}
		s.record(w, "admitted", kid, class, op, city, status, "ok")
	}()
	next.ServeHTTP(rw, r)
	answered = true
}

// recordRejected writes the record line of a grant that did not verify. It
// names no key: only a key that verifiably signed is ever named.
func (s *hardenedWriteScope) recordRejected(w http.ResponseWriter, r *http.Request, city string, err error) {
	op, _ := s.operation(r)
	s.record(w, "refused", "", writeKeyNone, op, city, problemWriteAuthRejected.status, writeGrantRefusalReason(err))
}

// record writes one line on the listener's log. It holds the key id and
// nothing of the grant, the request or a mail; req_id joins it to the request
// log's line for the same request.
func (s *hardenedWriteScope) record(w http.ResponseWriter, decision, kid, class, op, city string, status int, reason string) {
	s.logf("hardened write: decision=%s kid=%q key=%s op=%q city=%q status=%d reason=%s req_id=%s",
		decision, kid, class, op, city, status, reason, w.Header().Get("X-GC-Request-Id"))
}

// writeGrantRefusalReasons maps the verifier's sentinels to the record line's
// fixed words. Replay-unavailable is matched before replay.
var writeGrantRefusalReasons = []struct {
	err  error
	word string
}{
	{citywriteauth.ErrMalformed, "malformed"},
	{citywriteauth.ErrUnknownKey, "unknown-key"},
	{citywriteauth.ErrBadSignature, "bad-signature"},
	{citywriteauth.ErrAudience, "audience"},
	{citywriteauth.ErrExpired, "expired"},
	{citywriteauth.ErrNotYetValid, "not-yet-valid"},
	{citywriteauth.ErrBadWindow, "bad-window"},
	{citywriteauth.ErrTTLTooLong, "ttl"},
	{citywriteauth.ErrEpoch, "epoch"},
	{citywriteauth.ErrMissingClaim, "missing-claim"},
	{citywriteauth.ErrCityMismatch, "city"},
	{citywriteauth.ErrCIDMismatch, "cid"},
	{citywriteauth.ErrReqMismatch, "request"},
	{citywriteauth.ErrReplayUnavailable, "replay-unavailable"},
	{citywriteauth.ErrReplay, "replay"},
}

func writeGrantRefusalReason(err error) string {
	for _, r := range writeGrantRefusalReasons {
		if errors.Is(err, r.err) {
			return r.word
		}
	}
	return "rejected"
}

// deliveringKidKey is the context key under which the hardened listener's gate
// passes on the key id of a delivery: a write it admitted under a key that is
// not an inline write key. Only the gate sets it, and only the mail POST's
// handler reads it.
type deliveringKidKey struct{}

// deliveringKid returns the key id of the delivery this request is, or "" for
// a request that is not one: an inline key's, the primary listener's, a local
// one. Nothing a caller sends can set it.
func deliveringKid(ctx context.Context) string {
	kid, _ := ctx.Value(deliveringKidKey{}).(string)
	return kid
}
