package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
	"github.com/gastownhall/gascity/internal/mailrelay/relay"
)

const holdLimit = 5 * time.Minute

// holdFilesNotSaved is the hold reason of a mail whose files could not be
// saved.
const holdFilesNotSaved = "files-not-saved"

// A restart during a refusal must not give the same mail another five minutes.
type filingHold struct {
	Number int64             `json:"number"`
	Since  time.Time         `json:"since"`
	Digest [sha256.Size]byte `json:"digest"`
	Reason string            `json:"reason"`
}

func (h *filingHold) matches(dl relay.Delivery) bool {
	return h != nil && h.Number == dl.Number && h.Digest == sha256.Sum256(dl.Envelope)
}

// limitsFiling reports whether dl is held for a refusal of its filing. A hold
// for files that could not be saved says nothing of the filing: once they are
// saved, the mail is filed, however long that took.
func (h *filingHold) limitsFiling(dl relay.Delivery) bool {
	return h.matches(dl) && h.Reason != holdFilesNotSaved
}

// startHold begins the hold of dl. A mail has one hold: a mail held for its
// files that the city then refuses keeps the time it was first held at.
func (in *inbound) startHold(dl relay.Delivery, now time.Time, reason string) error {
	since := now
	if in.hold.matches(dl) {
		if in.hold.limitsFiling(dl) || reason == holdFilesNotSaved {
			return nil
		}
		since = in.hold.Since
	}
	p := in.record(in.place)
	p.Hold = &filingHold{Number: dl.Number, Since: since, Digest: sha256.Sum256(dl.Envelope), Reason: reason}
	if err := writeJSON(filepath.Join(in.dir, placeFile), p); err != nil {
		return err
	}
	in.hold = p.Hold
	return nil
}

// Keep only the original sealed delivery and the context in which its
// signature and age were accepted. Revalidate the peer at every retry.
type heldMail struct {
	Owner    placeOwner     `json:"owner"`
	Accepted time.Time      `json:"accepted"`
	Delivery relay.Delivery `json:"delivery"`
}

func (r *receiver) asideDir() string { return filepath.Join(r.in.dir, "set-aside") }

func (r *receiver) setAside(dl relay.Delivery, label envelope.Label) (bool, error) {
	data, err := json.Marshal(heldMail{r.in.owner, r.in.hold.Since, dl})
	if err != nil {
		return false, err
	}
	r.asideMu.Lock()
	defer r.asideMu.Unlock()
	dir := r.asideDir()
	if err := os.MkdirAll(dir, privateDirMode); err != nil {
		return false, err
	}
	if err := syncDir(r.in.dir); err != nil {
		return false, err
	}
	// A crash between saving and advancing can deliver this same envelope
	// again. Never overwrite another envelope, even on reuse of a mail ID.
	name := fmt.Sprintf("%x.json", r.in.hold.Digest)
	if err := writeNewFile(dir, name, data, privateFileMode); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return false, err
		}
		var saved heldMail
		found, err := readJSON(filepath.Join(dir, name), &saved)
		if err != nil {
			return false, fmt.Errorf("verify existing set-aside mail %s: %w", name, err)
		}
		if !found || saved.Owner != r.in.owner || sha256.Sum256(saved.Delivery.Envelope) != r.in.hold.Digest {
			return false, fmt.Errorf("cannot verify existing set-aside mail %s", name)
		}
		if err := syncDir(dir); err != nil {
			return false, err
		}
		// A previous attempt may have linked the file but failed to sync
		// its directory, before the health count could be updated.
		if _, err := r.pendingMailLocked(); err != nil {
			return false, err
		}
	} else {
		r.status.update(func(s *Status) { s.SetAside++ })
	}
	r.log.printf("set-aside number=%d id=%q from=%s reason=%s retry=hourly", dl.Number, label.ID, label.From, r.in.hold.Reason)
	r.status.fault(Fault{At: r.d.Now(), Kind: "set-aside", Number: dl.Number, From: label.From, ID: label.ID})
	return r.advance(dl.Number)
}

func (r *receiver) pendingMail() ([]string, error) {
	r.asideMu.Lock()
	defer r.asideMu.Unlock()
	return r.pendingMailLocked()
}

func (r *receiver) pendingMailLocked() ([]string, error) {
	entries, err := os.ReadDir(r.asideDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			paths = append(paths, filepath.Join(r.asideDir(), entry.Name()))
		}
	}
	r.status.update(func(s *Status) { s.SetAside = len(paths) })
	return paths, nil
}

// Retry independently of the held relay read and its backoffs. Removing a
// file by hand also clears its health warning at the next scan.
func (r *receiver) retryAside(ctx context.Context, paths []string) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		for _, path := range paths {
			if ctx.Err() != nil {
				return
			}
			if err := r.retryOne(ctx, path); err != nil {
				r.log.printf("set-aside-retry-failed file=%s error=%q", filepath.Base(path), err.Error())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			var err error
			paths, err = r.pendingMail()
			if err != nil {
				r.log.printf("set-aside-scan-failed error=%q", err.Error())
			}
		}
	}
}

func (r *receiver) retryOne(ctx context.Context, path string) error {
	var held heldMail
	found, err := readJSON(path, &held)
	if err != nil || !found {
		return err
	}
	if held.Owner != r.in.owner {
		return errors.New("mail belongs to another city or relay")
	}
	env, err := envelope.ParseEnvelope(held.Delivery.Envelope)
	if err != nil {
		return err
	}
	peers, err := loadPeers(r.s.PeersDir)
	if err != nil {
		return err
	}
	label := env.Label
	signer, ok := peers[label.From]
	if !ok {
		return errors.New("sender no longer pinned")
	}
	m, err := envelope.Open(env, r.s.City, r.ring.private, label.From, signer, held.Accepted)
	if err != nil {
		return err
	}
	key := filingKey(label.From, label.ID)
	release, err := r.folders.take(ctx, key)
	if err != nil {
		return err
	}
	defer release()
	// A set-aside mail is never refused for good here: a folder this try
	// saves stays for the next try, which uses it again.
	u, err := r.unpack(held.Delivery, label, m, true)
	if err != nil {
		return err
	}
	m, res := r.fileUnpacked(ctx, held.Delivery, label, u)
	if res.kind != filingFiled {
		return fmt.Errorf("not filed: %s", res.detail)
	}
	if res.id == "" {
		res = r.nameFiling(ctx, key, label.From, m, res)
		if res.id == "" && ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if err := r.oweTell(key, held.Delivery.Number, label, m, res); err != nil {
		return err
	}
	if err := r.in.remember(key, r.d.Now()); err != nil {
		return err
	}
	r.tells.start(ctx, key)
	r.asideMu.Lock()
	defer r.asideMu.Unlock()
	if err := os.Remove(path); err != nil {
		return err
	}
	if err := syncDir(r.asideDir()); err != nil {
		return err
	}
	r.status.update(func(s *Status) { s.SetAside-- })
	r.log.printf("filed-late number=%d id=%q from=%s mail=%s", held.Delivery.Number, label.ID, label.From, res.id)
	return nil
}
