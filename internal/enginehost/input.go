package enginehost

import (
	"sync"

	"github.com/mioxin/arb-info/internal/book"
)

// market is one order book on the bus. Every field identifies it, so a
// state with a wrong quote asset cannot replace a valid one.
type market struct {
	venue, instrument, base, quote string
}

// slot holds the states of one market that wait for the engines.
type slot struct {
	latest *book.State
	// invalid is the first invalid state that waits, once a newer state has
	// taken its place as latest. It goes to the engines before latest.
	invalid *book.State
}

// put makes st the latest state and reports whether that merged another
// one away. The first invalid state is never merged: it is the one that
// ends an episode, so ready, invalid, ready cannot look like "still ready".
func (s *slot) put(st book.State) (merged bool) {
	replaced := s.latest
	s.latest = &st
	if replaced == nil {
		return false
	}
	if s.invalid == nil && replaced.Quality != book.QualityReady {
		s.invalid = replaced
		return false
	}
	return true
}

// input is the queue in front of the engines. At most two states wait per
// market, so its size is bounded by the markets of the subscribed
// partitions, and an overload merges states instead of delaying them all.
type input struct {
	// ready holds a token while a state waits. Whoever receives it calls
	// take once.
	ready chan struct{}

	mu      sync.Mutex
	slots   map[market]*slot
	waiting []*slot // the slots that hold a state, in the order of service
	merged  uint64
}

func newInput() *input {
	return &input{ready: make(chan struct{}, 1), slots: map[market]*slot{}}
}

// put adds a state without blocking. A repetition of the state that waits
// already carries nothing new.
func (in *input) put(st book.State) {
	in.mu.Lock()
	defer in.mu.Unlock()
	key := market{st.Venue, st.Instrument, st.BaseAssetID, st.QuoteAssetID}
	s := in.slots[key]
	if s == nil {
		s = &slot{}
		in.slots[key] = s
	}
	switch {
	case s.latest == nil:
		in.waiting = append(in.waiting, s)
		in.signal()
	case s.latest.Epoch == st.Epoch && s.latest.BookVersion == st.BookVersion:
		return
	}
	if s.put(st) {
		in.merged++
	}
}

// take removes the next state: one of each waiting market in turn, and
// within a market the invalid state first.
func (in *input) take() (st book.State, ok bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if len(in.waiting) == 0 {
		return book.State{}, false
	}
	s := in.waiting[0]
	in.waiting = in.waiting[1:]
	if s.invalid != nil {
		st, s.invalid = *s.invalid, nil
		in.waiting = append(in.waiting, s)
	} else {
		st, s.latest = *s.latest, nil
	}
	if len(in.waiting) > 0 {
		in.signal()
	}
	return st, true
}

func (in *input) signal() {
	select {
	case in.ready <- struct{}{}:
	default:
	}
}

// mergedStates counts the states that a newer one of their market replaced.
func (in *input) mergedStates() uint64 {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.merged
}
