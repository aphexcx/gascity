package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"
)

// maxFaults bounds the faults the status keeps, newest last.
const maxFaults = 32

// Status is what the agent's health path reports.
type Status struct {
	City     string     `json:"city"`
	Place    int64      `json:"place"`
	SetAside int        `json:"set_aside,omitempty"`
	Degraded string     `json:"degraded,omitempty"`
	LastAsk  *AskRecord `json:"last_ask,omitempty"`
	Faults   []Fault    `json:"faults"`
	// PeerLayouts is what the agent's last look at the relay, at most 15
	// minutes ago, found of each pinned peer's layout record.
	PeerLayouts []PeerLayouts `json:"peer_layouts,omitempty"`
}

// PeerLayouts is one pinned peer's layout record as last seen, or why the
// peer has no live one.
type PeerLayouts struct {
	Peer        string    `json:"peer"`
	Live        bool      `json:"live"`
	Reason      string    `json:"reason,omitempty"`
	Expires     time.Time `json:"expires,omitzero"`
	MaxEnvelope uint32    `json:"max_envelope,omitempty"`
	Layouts     []string  `json:"layouts,omitempty"`
}

// AskRecord is the last relay read and how it ended.
type AskRecord struct {
	Began   time.Time `json:"began"`
	Ended   time.Time `json:"ended"`
	Outcome string    `json:"outcome"`
}

// Fault is one mail the agent could not file or tell about, or a reuse of
// an id with other content. It never carries a subject or body.
type Fault struct {
	At     time.Time `json:"at"`
	Kind   string    `json:"kind"`
	Number int64     `json:"number,omitempty"`
	From   string    `json:"from,omitempty"`
	ID     string    `json:"id,omitempty"`
	Detail string    `json:"detail,omitempty"`
}

// board holds the status the health path serves.
type board struct {
	mu sync.Mutex
	s  Status
}

func newBoard(city string, place int64) *board {
	return &board{s: Status{City: city, Place: place, Faults: []Fault{}}}
}

func (b *board) update(fn func(*Status)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fn(&b.s)
}

func (b *board) snapshot() Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.s
	if s.SetAside > 0 {
		if s.Degraded != "" {
			s.Degraded += " / "
		}
		s.Degraded += "mail set aside awaiting filing"
	}
	s.Faults = append([]Fault{}, b.s.Faults...)
	s.PeerLayouts = slices.Clone(b.s.PeerLayouts)
	for i, p := range s.PeerLayouts {
		if p.Live && !time.Now().Before(p.Expires) {
			s.PeerLayouts[i].Live, s.PeerLayouts[i].Reason = false, "the layout record has run out since the last look"
		}
	}
	if b.s.LastAsk != nil {
		last := *b.s.LastAsk
		s.LastAsk = &last
	}
	return s
}

func (b *board) fault(f Fault) {
	b.update(func(s *Status) {
		s.Faults = append(s.Faults, f)
		if len(s.Faults) > maxFaults {
			s.Faults = s.Faults[len(s.Faults)-maxFaults:]
		}
	})
}

func (b *board) degrade(reason string) { b.update(func(s *Status) { s.Degraded = reason }) }

// serveHealth answers gc's health probe on a Unix socket. The answer is 200
// with the status; while the agent cannot reach the relay or file mail it
// adds gc's advisory degraded headers. Nothing else listens.
func serveHealth(path string, b *board) (func() error, error) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("removing stale health socket: %w", err)
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("health socket: %w", err)
	}
	if err := os.Chmod(path, privateFileMode); err != nil {
		return nil, errors.Join(fmt.Errorf("health socket: %w", err), l.Close())
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		s := b.snapshot()
		if s.Degraded != "" {
			w.Header().Set("X-GC-Health", "degraded")
			w.Header().Set("X-GC-Health-Reason", s.Degraded)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(s)
	})
	return serve(l, &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}), nil
}

// serve serves srv on l until the returned stop is called. Stop waits up to
// five seconds for requests in flight, then closes every connection still
// open, and returns only once no handler runs, so none outlives the run.
func serve(l net.Listener, srv *http.Server) func() error {
	handlers := &handlerGate{next: srv.Handler}
	srv.Handler = handlers
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	return func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := srv.Shutdown(ctx)
		if err != nil {
			err = errors.Join(err, srv.Close())
		}
		if serveErr := <-served; !errors.Is(serveErr, http.ErrServerClosed) {
			err = errors.Join(err, serveErr)
		}
		handlers.close()
		return err
	}
}

// handlerGate counts the handlers running so serve's stop can wait for the
// last one, and turns away a request that reaches it after the stop.
type handlerGate struct {
	next    http.Handler
	mu      sync.Mutex
	closed  bool
	running sync.WaitGroup
}

func (g *handlerGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	g.running.Add(1)
	g.mu.Unlock()
	defer g.running.Done()
	g.next.ServeHTTP(w, r)
}

// close turns away every later request and waits for the handlers running.
func (g *handlerGate) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.running.Wait()
}
