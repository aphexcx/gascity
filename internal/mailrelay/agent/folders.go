package agent

import (
	"context"
	"crypto/sha256"
	"os"
	"sync"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
	"github.com/gastownhall/gascity/internal/mailrelay/relay"
)

// savedFolder is a files folder this run wrote for a mail that has not ended
// yet: it is neither filed nor passed over.
type savedFolder struct {
	path string
	mail [sha256.Size]byte // digest of the envelope it was written for
	// mayBeNamed is set once a filing that names the folder ended without the
	// city's answer: the city may hold a mail that names it.
	mayBeNamed bool
}

// mailFolders settles who owns the files folder of a mail, which is named for
// the sender city and the mail id. The delivery loop and the set-aside retry
// can hold two different mails of one sender under one id, so a try of a mail
// holds that pair's turn from before it saves the files until the mail is
// filed, passed over or left for a later try. All methods take a mail's filing
// key, and all but take need its turn.
type mailFolders struct {
	mu    sync.Mutex
	turns map[string]chan struct{} // by filing key: closed when the try ends
	saved map[string]savedFolder   // by filing key
}

func newMailFolders() *mailFolders {
	return &mailFolders{turns: make(map[string]chan struct{}), saved: make(map[string]savedFolder)}
}

// take waits until no other try holds the key's turn and takes it. It fails
// only when ctx ends first.
func (f *mailFolders) take(ctx context.Context, key string) (release func(), err error) {
	for {
		f.mu.Lock()
		running, busy := f.turns[key]
		if !busy {
			ended := make(chan struct{})
			f.turns[key] = ended
			f.mu.Unlock()
			return func() {
				f.mu.Lock()
				delete(f.turns, key)
				f.mu.Unlock()
				close(ended)
			}, nil
		}
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-running:
		}
	}
}

// wrote records a folder a try has just written.
func (f *mailFolders) wrote(key string, folder savedFolder) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saved[key] = folder
}

// ofAnother reports whether the key's folder was written for a mail other
// than the given one, and that mail has not ended.
func (f *mailFolders) ofAnother(key string, mail [sha256.Size]byte) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	folder, ok := f.saved[key]
	return ok && folder.mail != mail
}

// named records what came of a filing whose body names the key's folder. Once
// filed, the folder belongs to the mail the city holds, whichever mail wrote
// it, and no try removes it.
func (f *mailFolders) named(key string, kind filingKind) {
	f.mu.Lock()
	defer f.mu.Unlock()
	folder, ok := f.saved[key]
	switch {
	case !ok:
	case kind == filingFiled:
		delete(f.saved, key)
	case kind == filingRetry:
		folder.mayBeNamed = true
		f.saved[key] = folder
	}
}

// end forgets the folder written for a mail that has ended and returns it. It
// finds none when the folder is another mail's or an earlier run's.
func (f *mailFolders) end(key string, mail [sha256.Size]byte) (savedFolder, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	folder, ok := f.saved[key]
	if !ok || folder.mail != mail {
		return savedFolder{}, false
	}
	delete(f.saved, key)
	return folder, true
}

// discardFiles removes the files folder of a mail that ended without a filed
// mail that names it, so no saved file is left that no mail names. It removes
// only a folder this run wrote for this very mail, and only when the city
// answered every filing that named it: after a lost answer the city may hold
// the mail, and its files stay.
func (r *receiver) discardFiles(dl relay.Delivery, label envelope.Label) {
	folder, ok := r.folders.end(filingKey(label.From, label.ID), sha256.Sum256(dl.Envelope))
	if !ok {
		return
	}
	if folder.mayBeNamed {
		r.log.printf("files-kept number=%d id=%q from=%s reason=may-be-filed", dl.Number, label.ID, label.From)
		return
	}
	if err := os.RemoveAll(folder.path); err != nil {
		r.log.printf("files-remove-failed number=%d id=%q from=%s error=%q", dl.Number, label.ID, label.From, localError("removing a refused mail's files", err).Error())
		return
	}
	r.log.printf("files-removed number=%d id=%q from=%s", dl.Number, label.ID, label.From)
}
