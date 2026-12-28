package agent

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

const (
	// A layout record lives an hour and is put again every 15 minutes, so
	// three renewals in a row may fail before a peer finds none.
	layoutsLife  = time.Hour
	layoutsEvery = 15 * time.Minute
	// layoutsRetry is the pause after the relay gave no answer or failed.
	layoutsRetry = time.Minute

	layoutsSuffix = ".layouts"
)

// layoutsRead names the mail layouts this agent reads.
var layoutsRead = []string{envelope.LayoutMail}

// errNoAnswer marks a request the relay gave no usable answer to.
var errNoAnswer = errors.New("no answer from the relay")

// keepLayouts keeps this city's layout record on the relay until stop is
// called or ctx ends: it puts one now, every layoutsEvery, and when
// layoutsAgain asks. It starts after the key statement is published, since a
// put of the statement ends the record, and it runs beside the loop, so a put
// that fails or hangs holds up no read. The loop starts after it.
func (r *receiver) keepLayouts(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	r.layoutsDue = make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		said := ""
		for ctx.Err() == nil {
			line, next, taken := r.putLayouts(ctx)
			if line != said && ctx.Err() == nil {
				r.log.printf("%s", line)
				said = line
			}
			if !r.lookAtPeers(ctx, taken) {
				next = layoutsRetry
			}
			select {
			case <-ctx.Done():
			case <-r.layoutsDue:
			case <-time.After(next):
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// layoutsAgain asks for a put of the layout record now, after one of the key
// statement ended it. One that is asked for during a put follows that put.
func (r *receiver) layoutsAgain() {
	select {
	case r.layoutsDue <- struct{}{}:
	default:
	}
}

// putLayouts signs a layout record as of now and puts it on the relay. It
// returns the outcome's log line, the same for each repeat of the outcome,
// the pause before the next put, and whether the relay took the record.
func (r *receiver) putLayouts(ctx context.Context) (line string, next time.Duration, taken bool) {
	now := r.d.Now()
	rec, err := envelope.SignLayoutRecord(r.s.City, now.Unix(), now.Add(layoutsLife).Unix(), envelope.MaxLayoutMailSize, layoutsRead, r.relay.signer)
	if err != nil {
		return fmt.Sprintf("layouts-unpublished error=%q", err.Error()), layoutsEvery, false
	}
	wire, err := rec.MarshalBinary()
	if err != nil {
		return fmt.Sprintf("layouts-unpublished error=%q", err.Error()), layoutsEvery, false
	}
	code, err := r.relay.putLayouts(ctx, wire)
	switch {
	case err != nil:
		return "layouts-unpublished reason=" + transportReason(ctx, err), layoutsRetry, false
	case code == http.StatusNoContent:
		return fmt.Sprintf("layouts-published names=%s max-envelope=%d", strings.Join(rec.Layouts, ","), rec.MaxEnvelope), layoutsEvery, true
	case code == http.StatusNotFound:
		// A relay from before layout records. It may be upgraded at any time.
		return "layouts-unpublished reason=no-route", layoutsEvery, false
	case code >= http.StatusInternalServerError:
		return fmt.Sprintf("layouts-unpublished status=%d", code), layoutsRetry, false
	}
	return fmt.Sprintf("layouts-unpublished status=%d", code), layoutsEvery, false
}

// lookAtPeers refreshes what the health answer shows of the pinned peers'
// layout records and reports false when it should be tried again soon. With
// no health socket nobody sees it, so it asks nothing. A relay that did not
// take this city's record, or stops answering, leaves no peer shown.
func (r *receiver) lookAtPeers(ctx context.Context, taken bool) bool {
	if r.s.Socket == "" {
		return true
	}
	var seen []PeerLayouts
	defer func() { r.status.update(func(s *Status) { s.PeerLayouts = seen }) }()
	if !taken {
		return true
	}
	pins, err := loadPeers(r.s.PeersDir)
	if err != nil {
		r.log.printf("peers-failed error=%q", err.Error())
		return false
	}
	for _, peer := range slices.Sorted(maps.Keys(pins)) {
		rec, err := peerLayouts(ctx, r.relay, r.s.StateDir, peer, pins[peer], r.d.Now)
		switch {
		case errors.Is(err, errNoAnswer):
			seen = nil
			return false
		case err != nil:
			seen = append(seen, PeerLayouts{Peer: peer, Reason: err.Error()})
		default:
			seen = append(seen, PeerLayouts{Peer: peer, Live: true, Expires: time.Unix(rec.Expires, 0).UTC(), MaxEnvelope: rec.MaxEnvelope, Layouts: rec.Layouts})
		}
	}
	return true
}

// mayUse reports whether mail to a pinned peer may use a layout for an
// envelope of up to size bytes: nil is yes. Any error is no, whatever its
// cause, and the mail then keeps to the layout every agent reads. It asks the
// relay each time, so a peer that is rolled back counts from the next mail on.
func (x *sender) mayUse(ctx context.Context, peer string, pinned ed25519.PublicKey, layout string, size int) error {
	rec, err := peerLayouts(ctx, x.relay, x.s.StateDir, peer, pinned, x.now)
	if err != nil {
		return err
	}
	if !rec.Reads(layout, size) {
		return fmt.Errorf("%s's agent does not read layout %s at %d bytes: it reads %s up to %d", peer, layout, size, strings.Join(rec.Layouts, ","), rec.MaxEnvelope)
	}
	return nil
}

// peerLayouts fetches a peer's layout record and accepts it only when the
// peer's pinned signing key signed it, it is live, and it is no older than the
// newest record seen for that peer, which it then keeps.
func peerLayouts(ctx context.Context, rc *relayClient, stateDir, peer string, pinned ed25519.PublicKey, now func() time.Time) (envelope.LayoutRecord, error) {
	code, wire, err := rc.peerLayouts(ctx, peer)
	switch {
	case err != nil:
		return envelope.LayoutRecord{}, fmt.Errorf("fetching %s's layout record: %w: reason=%s", peer, errNoAnswer, transportReason(ctx, err))
	case code == http.StatusNotFound:
		return envelope.LayoutRecord{}, fmt.Errorf("the relay holds no layout record for %s", peer)
	case code != http.StatusOK:
		return envelope.LayoutRecord{}, fmt.Errorf("relay answered HTTP %d to the layout request for %s", code, peer)
	}
	rec, err := envelope.ParseLayoutRecord(wire)
	if err != nil {
		return envelope.LayoutRecord{}, fmt.Errorf("relay sent a malformed layout record for %s: %w", peer, err)
	}
	if err := rec.Verify(peer, pinned); err != nil {
		return envelope.LayoutRecord{}, fmt.Errorf("refused the relay's layout record for %s: it does not verify under the pinned signing key: %w", peer, err)
	}
	if at := now(); !rec.Live(at) {
		return envelope.LayoutRecord{}, fmt.Errorf("refused the relay's layout record for %s: it has run out or was issued ahead of this city's clock (issued %d, expires %d, now %d)", peer, rec.Issued, rec.Expires, at.Unix())
	}
	unlock, err := lockDir(filepath.Join(stateDir, peersDir), true)
	if err != nil {
		return envelope.LayoutRecord{}, err
	}
	defer unlock()
	prevWire, seen, err := peerLayoutRecord(stateDir, peer)
	if err != nil {
		return envelope.LayoutRecord{}, err
	}
	if seen {
		prev, err := envelope.ParseLayoutRecord(prevWire)
		// A kept record that no longer verifies predates a new pin; the
		// pinned key decides, so it sets no floor.
		if err == nil && prev.Verify(peer, pinned) == nil {
			if err := prev.CheckSuccessor(rec); err != nil {
				return envelope.LayoutRecord{}, fmt.Errorf("refused the relay's layout record for %s: it is older than, or conflicts with, the newest seen (issued %d, newest %d)", peer, rec.Issued, prev.Issued)
			}
			if rec.Issued == prev.Issued {
				return rec, nil
			}
		}
	}
	if err := savePeerLayoutRecord(stateDir, peer, wire); err != nil {
		return envelope.LayoutRecord{}, err
	}
	return rec, nil
}
