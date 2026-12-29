package main

import (
	"errors"
	"sync"
	"time"
)

// hookStoresAtOnce is how many stores one gc hook asks at the same time. A query
// spends nearly all of its time waiting (a bd program took 0.9 s and used 0.1 s
// of processor on the box this was made for), so the width costs little and
// saves a whole query's time for each further round. Eight lets a city of eight
// rigs answer in one round after the agent's own store.
const hookStoresAtOnce = 8

// hookStoreSearch asks the stores of one gc hook call and keeps their answers,
// so that a claim which moves on to the next store does not ask them all again.
//
// bestStoreWithWork still walks the stores in its own order and makes the
// choice; only the waiting changes. The first store is the agent's own and is
// asked alone: its ticket in progress ends the search, and a resume must start
// nothing in the rig stores. When the walk goes on to a second store, every
// store that still owes an answer is asked, hookStoresAtOnce at a time.
//
// Two things make a store answer again. A claim lost its ticket to another worker
// (askAgain): an answer can hold a single row, so the store's next ticket may not
// be in it. Or the agent's own store failed while there are others: its own ticket
// in progress may lie there, so it gets one more try before the walk goes on to
// another store's ticket. A generated query that found nothing while one of its bd
// programs failed (unreadTiersError) gets the one more try even where the own
// store is the only one. After it that failure is kept like an answer, as it is
// for a rig store at once: a store can fail so every time.
//
// Any other failure is not an answer: it is handed out once, and the store is
// asked again when the caller asks again. When the agent's own store failed, that
// is a new search and every store is asked again: the claim's retry can come
// minutes after the first answers.
type hookStoreSearch struct {
	command string
	query   hookStoreRunner
	stores  []hookStore
	// answers holds one entry per store, nil while the store owes one.
	answers []*hookStoreAnswer
	// askedAgain marks the stores askAgain was used up for.
	askedAgain []bool
	// ownFailed is set while the own store's last answer was a failure.
	ownFailed bool
	// ownRetried is set once the own store has had its one more try.
	ownRetried bool
}

type hookStoreAnswer struct {
	out string
	err error
}

// newHookStoreSearch prepares a search of stores with command, the agent's own
// store first and each store once (distinctHookStores).
func newHookStoreSearch(command string, stores []hookStore, query hookStoreRunner) *hookStoreSearch {
	return &hookStoreSearch{
		command: command, query: query, stores: stores,
		answers: make([]*hookStoreAnswer, len(stores)), askedAgain: make([]bool, len(stores)),
	}
}

// ask is the hookStoreRunner of this search. It is for one goroutine.
func (s *hookStoreSearch) ask(command, dir string, env []string) (string, error) {
	i := s.index(command, dir, env)
	if i < 0 {
		return s.query(command, dir, env)
	}
	if s.answers[i] == nil {
		if i == 0 {
			s.askOwn()
		} else {
			s.askTogether(s.othersOwing())
		}
	}
	answer := s.answers[i]
	var unread *unreadTiersError
	if answer.err != nil && !errors.As(answer.err, &unread) {
		s.answers[i] = nil
	}
	return answer.out, answer.err
}

// askOwn asks the agent's own store, and once more when it fails and the worker
// would then take another store's ticket or drain.
func (s *hookStoreSearch) askOwn() {
	if s.ownFailed {
		clear(s.answers)
	}
	s.askTogether([]int{0})
	var unread *unreadTiersError
	if err := s.answers[0].err; err != nil && !s.ownRetried && (s.asksSeveral() || errors.As(err, &unread)) {
		s.ownRetried = true
		time.Sleep(hookClaimQueryRetryInterval)
		s.askTogether([]int{0})
	}
	s.ownFailed = s.answers[0].err != nil
}

// askAgain forgets what st answered, so that the next walk asks that one store
// again and chooses anew. It does so once per store and reports false after that.
// Nil-safe: a claim without a search asks its stores every time.
func (s *hookStoreSearch) askAgain(st hookStore) bool {
	if s == nil {
		return false
	}
	i := s.index(hookStoreCommand(st, s.command), st.dir, st.env)
	if i < 0 || s.askedAgain[i] {
		return false
	}
	s.askedAgain[i], s.answers[i] = true, nil
	return true
}

// asksSeveral reports whether an answer can be as old as the other stores'
// queries. Nil-safe, as askAgain is.
func (s *hookStoreSearch) asksSeveral() bool {
	return s != nil && len(s.stores) > 1
}

// index finds the store a query is for, or -1.
func (s *hookStoreSearch) index(command, dir string, env []string) int {
	asked := hookStore{dir: dir, env: env}
	for i, st := range s.stores {
		if hookStoreCommand(st, s.command) == command && sameHookStore(st, asked) {
			return i
		}
	}
	return -1
}

// othersOwing lists the stores after the agent's own that owe an answer.
func (s *hookStoreSearch) othersOwing() []int {
	var owing []int
	for i := 1; i < len(s.answers); i++ {
		if s.answers[i] == nil {
			owing = append(owing, i)
		}
	}
	return owing
}

// askTogether asks the named stores side by side and returns when all of them
// have answered.
func (s *hookStoreSearch) askTogether(which []int) {
	slots := make(chan struct{}, hookStoresAtOnce)
	var asking sync.WaitGroup
	for _, i := range which {
		slots <- struct{}{}
		asking.Go(func() {
			defer func() { <-slots }()
			st := s.stores[i]
			out, err := s.query(hookStoreCommand(st, s.command), st.dir, st.env)
			s.answers[i] = &hookStoreAnswer{out: out, err: err}
		})
	}
	asking.Wait()
}
