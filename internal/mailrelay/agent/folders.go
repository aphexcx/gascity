package agent

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
	"github.com/gastownhall/gascity/internal/mailrelay/relay"
)

// savedFolder is a files folder this run wrote for a mail that has not ended
// yet: it is neither filed nor passed over.
type savedFolder struct {
	path  string
	mail  [sha256.Size]byte // digest of the envelope it was written for
	names []string          // of the files, as saved
	files []attachment      // without their bytes
	// mayBeNamed is set once a filing that names the folder failed in a way
	// that can be tried again: the city may hold a mail that names it. Not even
	// a refused connection rules that out, since the HTTP client sends a request
	// with a filing key once more by itself when its first connection breaks.
	mayBeNamed bool
}

// mailFolders settles who owns the files folder of a mail, which is named for
// the sender city and the mail id. The delivery loop and the set-aside retry
// can hold two different mails of one sender under one id, so a try of a mail
// holds that pair's turn from before it saves the files until the mail is
// filed, passed over or left for a later try. All methods take a mail's filing
// key, and all but take and wroteFor need its turn.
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

// wroteFor reports whether the key's folder was written for the given mail.
func (f *mailFolders) wroteFor(key string, mail [sha256.Size]byte) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	folder, ok := f.saved[key]
	return ok && folder.mail == mail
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
// only a folder this run wrote for this very mail, and nothing of one that
// somebody has changed since. After a filing that failed in passing the city
// may hold the mail, and its files stay.
func (r *receiver) discardFiles(dl relay.Delivery, label envelope.Label) {
	folder, ok := r.folders.end(filingKey(label.From, label.ID), sha256.Sum256(dl.Envelope))
	if !ok {
		return
	}
	if folder.mayBeNamed {
		r.log.printf("files-kept number=%d id=%q from=%s reason=may-be-filed", dl.Number, label.ID, label.From)
		return
	}
	if !folder.unchanged() {
		r.log.printf("files-kept number=%d id=%q from=%s reason=changed", dl.Number, label.ID, label.From)
		return
	}
	if err := folder.remove(); err != nil {
		r.log.printf("files-remove-failed number=%d id=%q from=%s error=%q", dl.Number, label.ID, label.From, localError("removing a refused mail's files", err).Error())
		return
	}
	r.log.printf("files-removed number=%d id=%q from=%s", dl.Number, label.ID, label.From)
}

// unchanged reports whether the folder still holds exactly the files saved in
// it, with no link in place of it or of the two folders above it.
func (f savedFolder) unchanged() bool {
	city := filepath.Dir(f.path)
	for _, dir := range []string{filepath.Dir(city), city, f.path} {
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return false
		}
	}
	same, err := sameFiles(f.path, f.names, f.files)
	return err == nil && same
}

// remove removes the saved files by name and then their folders, each only if
// it is empty: whatever else somebody puts there meanwhile stays.
func (f savedFolder) remove() error {
	for i, name := range f.names {
		sub := filepath.Join(f.path, strconv.Itoa(i+1))
		if err := os.Remove(filepath.Join(sub, name)); err != nil {
			return err
		}
		if err := os.Remove(sub); err != nil {
			return err
		}
	}
	return os.Remove(f.path)
}
