package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// tellsDir is the folder of owed tells in the agent's state folder.
const tellsDir = "tells"

// maxTells bounds the gc commands the agent runs at once. Each reads the
// whole city configuration at its start, so a burst of mail must not start
// one for every mail on a host that is already busy.
const maxTells = 2

// tellWaits are the pauses after a tell's first and second failed try. A host
// too busy for gc now is most likely too busy a minute later. The second
// pause is as long as the window in which a wake list grants a peer city three
// wakes: gc counts a wake before it delivers it, so tries closer together
// could spend all three on one mail.
var tellWaits = [...]time.Duration{5 * time.Minute, 15 * time.Minute}

// tellTries is how many tries a tell gets in all.
const tellTries = len(tellWaits) + 1

// toldRead is the outcome of a tell that needs no further try, since the city
// says the mail is read.
const toldRead = "read"

// owedTell is one filed mail whose recipient is still to be told, as the
// state folder keeps it. It holds no subject, sender name or body.
type owedTell struct {
	Number    int64     `json:"number"`
	ID        string    `json:"id"`        // the relay's id of the mail
	Peer      string    `json:"peer"`      // the city whose pinned key signed it
	Mail      string    `json:"mail"`      // the city's message id
	Recipient string    `json:"recipient"` // as the city resolved it
	Tries     int       `json:"tries"`     // tries begun, but not one a stop cut off
	Due       time.Time `json:"due"`       // when the next try may begin, also after a crash
}

// teller tells the recipients of filed mail beside the agent's loop, so a
// slow or failing gc holds up no mail. Every tell is saved before its mail is
// remembered as filed, and ends in one log line: told, declined, tell-dropped
// or tell-gave-up.
type teller struct {
	dir    string
	limit  time.Duration
	gc     Runner
	now    func() time.Time
	city   *cityMail
	status *board
	log    eventLog
	slots  chan struct{}
	wg     sync.WaitGroup

	mu      sync.Mutex
	waiting map[string]owedTell      // by filing key: saved, not begun by this run
	begun   map[string]bool          // by filing key: every tell this run has begun
	turns   map[string]chan struct{} // by recipient: full while a try for it runs
}

func newTeller(s Settings, d Deps, city *cityMail, status *board, log eventLog) *teller {
	return &teller{
		dir: filepath.Join(s.StateDir, tellsDir), limit: s.TellLimit, gc: d.GC, now: d.Now,
		city: city, status: status, log: log, slots: make(chan struct{}, maxTells),
		waiting: make(map[string]owedTell), begun: make(map[string]bool), turns: make(map[string]chan struct{}),
	}
}

// load reads the tells an earlier run left. One that cannot be read ends
// here, in the line that says its recipient is not told. A damaged file is
// kept for the operator under a name no run reads; after a failed read the
// next run tries the file again.
func (q *teller) load() error {
	entries, err := os.ReadDir(q.dir)
	if err != nil {
		return fmt.Errorf("reading owed tells: %w", err)
	}
	for _, entry := range entries {
		key, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue // a write that never finished, or a damaged file
		}
		var t owedTell
		if _, err := readJSON(filepath.Join(q.dir, entry.Name()), &t); err != nil {
			q.log.printf("tell-gave-up file=%s error=%q", entry.Name(), err.Error())
			q.status.fault(Fault{At: q.now(), Kind: "tell", Detail: "a saved tell cannot be read; the recipient was not told"})
			var failedRead *os.PathError
			if !errors.As(err, &failedRead) {
				if err := os.Rename(q.path(key), q.path(key)+".unreadable"); err != nil {
					q.log.printf("state-failed error=%q", err.Error())
				}
			}
			continue
		}
		q.waiting[key] = t
	}
	return nil
}

// resume begins every tell load found.
func (q *teller) resume(ctx context.Context) {
	q.mu.Lock()
	keys := make([]string, 0, len(q.waiting))
	for key := range q.waiting {
		keys = append(keys, key)
	}
	q.mu.Unlock()
	if len(keys) == 0 {
		return
	}
	q.log.printf("tells-waiting count=%d", len(keys))
	for _, key := range keys {
		q.start(ctx, key)
	}
}

// owe saves the tell of a mail the city has filed. A mail handed over again
// under the same key gets no second tell.
func (q *teller) owe(key string, t owedTell) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, saved := q.waiting[key]; saved || q.begun[key] {
		return nil
	}
	if err := q.save(key, t); err != nil {
		return err
	}
	q.waiting[key] = t
	return nil
}

// start begins an owed tell in the background. It does nothing for a key
// that owes none.
func (q *teller) start(ctx context.Context, key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.waiting[key]
	if !ok {
		return
	}
	delete(q.waiting, key)
	q.begun[key] = true
	q.wg.Add(1)
	go func() {
		defer q.wg.Done()
		q.run(ctx, key, t)
	}()
}

// wait returns once no tell runs. The contexts the tells were started with
// must have ended, and nothing may start another.
func (q *teller) wait() { q.wg.Wait() }

// run makes a tell's tries until it is settled or ctx ends. A pause holds no
// slot, so a failing tell delays no other.
func (q *teller) run(ctx context.Context, key string, t owedTell) {
	for t.Tries < tellTries {
		// The pause is bounded anew here: the due time comes from an earlier
		// run when the clock may have stood elsewhere.
		pause := min(t.Due.Sub(q.now()), tellWaits[max(t.Tries, 1)-1])
		if sleepContext(ctx, pause) != nil {
			return
		}
		release, ok := q.acquire(ctx, t.Recipient)
		if !ok {
			return
		}
		settled := q.try(ctx, key, &t)
		release()
		if settled || ctx.Err() != nil {
			return
		}
	}
	// An earlier run died during the last try.
	q.giveUp(key, t, "gc could not tell the recipient")
}

// acquire waits until no try for the recipient runs and one of the gc slots
// is free, and reports false once ctx has ended. gc keeps two reminders from
// being typed into one session at once only within one process, so the agent
// must not run two for one recipient.
func (q *teller) acquire(ctx context.Context, recipient string) (release func(), ok bool) {
	q.mu.Lock()
	turn := q.turns[recipient]
	if turn == nil {
		turn = make(chan struct{}, 1)
		q.turns[recipient] = turn
	}
	q.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, false
	case turn <- struct{}{}:
	}
	select {
	case <-ctx.Done():
		<-turn
		return nil, false
	case q.slots <- struct{}{}:
	}
	release = func() { <-q.slots; <-turn }
	// A free slot can win over a stop that came first.
	if ctx.Err() != nil {
		release()
		return nil, false
	}
	return release, true
}

// try makes one try and reports whether the tell is settled.
func (q *teller) try(ctx context.Context, key string, t *owedTell) bool {
	var missing bool
	if t.Mail != "" {
		var read bool
		if read, missing = q.city.lookUp(ctx, t.Mail); read {
			// A gc that was killed may have woken the recipient all the same.
			q.told(key, *t, toldRead, "")
			return true
		}
	}
	before := *t
	// The try is counted, and the next one put off, before gc runs, so an
	// agent that dies during tries does not wake the recipient at every start.
	t.Tries++
	if t.Tries < tellTries {
		t.Due = q.now().Add(tellWaits[t.Tries-1])
	}
	q.keep(key, *t)
	limited, cancel := context.WithTimeout(ctx, q.limit)
	outcome, reason, err := tell(limited, q.gc, notice{recipient: t.Recipient, peer: t.Peer, mailID: t.Mail})
	cancel()
	switch {
	case err == nil:
		q.told(key, *t, outcome, reason)
		return true
	case ctx.Err() != nil:
		// The agent's own stop cut this try off; the next run makes it.
		*t = before
		q.keep(key, *t)
		return false
	case missing && t.Tries > 1:
		// Archived or deleted since it was filed. A city that lost its store
		// finds no mail either, so gc was asked all the same.
		q.log.printf("tell-dropped number=%d id=%q from=%s mail=%s reason=removed", t.Number, t.ID, t.Peer, t.Mail)
		q.settle(key, *t)
		return true
	}
	unnamed := errors.Is(err, errNoMailID)
	last := unnamed || t.Tries >= tellTries
	next := "none"
	if !last {
		pause := tellWaits[t.Tries-1]
		t.Due = q.now().Add(pause)
		q.keep(key, *t)
		next = pause.String()
	}
	q.log.printf("tell-failed number=%d id=%q from=%s mail=%s try=%d next=%s %s", t.Number, t.ID, t.Peer, t.Mail, t.Tries, next, err.Error())
	if last {
		detail := "gc could not tell the recipient"
		if unnamed {
			detail = errNoMailID.Error() + "; the recipient was not told"
		}
		q.giveUp(key, *t, detail)
	}
	return last
}

// told logs the answer that settles a tell.
func (q *teller) told(key string, t owedTell, outcome, reason string) {
	switch outcome {
	case toldDeclined:
		q.log.printf("declined number=%d mail=%s reason=%q", t.Number, t.Mail, reason)
	case toldAsked:
		line := fmt.Sprintf("told number=%d mail=%s via=wake-policy", t.Number, t.Mail)
		if reason != "" {
			line += fmt.Sprintf(" reason=%q", reason)
		}
		q.log.printf("%s", line)
	default:
		q.log.printf("told number=%d mail=%s via=%s", t.Number, t.Mail, outcome)
	}
	q.settle(key, t)
}

// giveUp ends a tell that failed for good. The line comes before the file
// goes, so a crash between them repeats the line and never loses it.
func (q *teller) giveUp(key string, t owedTell, detail string) {
	q.log.printf("tell-gave-up number=%d id=%q from=%s mail=%s tries=%d", t.Number, t.ID, t.Peer, t.Mail, t.Tries)
	q.status.fault(Fault{At: q.now(), Kind: "tell", Number: t.Number, From: t.Peer, ID: t.ID, Detail: detail})
	q.settle(key, t)
}

// settle drops a tell from the state folder.
func (q *teller) settle(key string, t owedTell) {
	if err := os.Remove(q.path(key)); err != nil {
		q.log.printf("state-failed number=%d error=%q", t.Number, err.Error())
	}
}

// keep saves a running tell's progress. A failure is logged and costs the
// next run at most a repeated try; this run goes on.
func (q *teller) keep(key string, t owedTell) {
	if err := q.save(key, t); err != nil {
		q.log.printf("state-failed number=%d error=%q", t.Number, err.Error())
	}
}

func (q *teller) save(key string, t owedTell) error { return writeJSON(q.path(key), t) }

func (q *teller) path(key string) string { return filepath.Join(q.dir, key+".json") }
