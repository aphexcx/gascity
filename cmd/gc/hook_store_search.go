package main

import "sync"

// hookStoresAtOnce is how many stores one gc hook asks at the same time. A query
// spends nearly all of its time waiting (a bd program took 0.9 s and used 0.1 s
// of processor on the box this was made for), so the width costs little and
// saves a whole query's time for each further round. Eight lets a city of eight
// rigs answer in one round after the agent's own store.
const hookStoresAtOnce = 8

// hookStoreSearch asks the stores of one gc hook call and keeps their answers,
// so that a store is asked once however often the claim comes back to it.
//
// bestStoreWithWork still walks the stores in its own order and makes the
// choice; only the waiting changes. The first store is the agent's own and is
// asked alone: its ticket in progress ends the search, and a resume must start
// nothing in the rig stores. When the walk goes on to a second store, every
// store that still owes an answer is asked, hookStoresAtOnce at a time.
//
// A ticket somebody took since its store answered is refused by the claim's own
// write, and the claim goes on to the next store with the answers it has. A
// failure is not an answer: it is handed out once, and the store is asked again
// when the caller asks again. When the agent's own store failed, that is a new
// search and every store is asked again: the claim's retry can come minutes
// after the first answers.
type hookStoreSearch struct {
	command string
	query   hookStoreRunner
	stores  []hookStore
	// answers holds one entry per store, nil while the store owes one.
	answers []*hookStoreAnswer
}

type hookStoreAnswer struct {
	out string
	err error
}

// newHookStoreSearch prepares a search of stores with command, the agent's own
// store first and each store once (distinctHookStores).
func newHookStoreSearch(command string, stores []hookStore, query hookStoreRunner) *hookStoreSearch {
	return &hookStoreSearch{command: command, query: query, stores: stores, answers: make([]*hookStoreAnswer, len(stores))}
}

// ask is the hookStoreRunner of this search. It is for one goroutine.
func (s *hookStoreSearch) ask(command, dir string, env []string) (string, error) {
	i := s.index(command, dir, env)
	if i < 0 {
		return s.query(command, dir, env)
	}
	if s.answers[i] == nil {
		if i == 0 {
			clear(s.answers)
			s.askTogether([]int{0})
		} else {
			s.askTogether(s.othersOwing())
		}
	}
	answer := s.answers[i]
	if answer.err != nil {
		s.answers[i] = nil
	}
	return answer.out, answer.err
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
