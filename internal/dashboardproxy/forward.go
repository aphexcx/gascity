package dashboardproxy

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
)

// newForwarder passes each admitted request to the API at target over
// transport. The API sees what gc's own clients send: its own Host and, when
// the browser sent an Origin, its own origin; the proxy's cookie and the
// browser's Referer stay behind. Responses, streams included, are flushed to
// the browser as they are written.
func newForwarder(target *url.URL, transport http.RoundTripper, logf func(string, ...any)) http.Handler {
	upstreamOrigin := target.Scheme + "://" + target.Host
	var down atomic.Bool
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Referer")
			if _, ok := pr.In.Header["Origin"]; ok {
				pr.Out.Header.Set("Origin", upstreamOrigin)
			}
		},
		Transport:     transport,
		FlushInterval: -1,
		ModifyResponse: func(*http.Response) error {
			down.Store(false)
			return nil
		},
		// One line when the API stops answering, not one per request; the
		// next answer re-arms it.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if down.CompareAndSwap(false, true) {
				logf("gc dashboard: the API did not answer %s %s: %v; requests fail until it answers again", r.Method, r.URL.Path, err)
			}
			http.Error(w, "gc dashboard: the gc API did not answer", http.StatusBadGateway)
		},
	}
}
