package enginehost

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/book"
)

// step is one state of a venue's BTC book: "R" is ready, "I" invalid.
func step(venue, epoch string, version int64, quality string) book.State {
	st := book.State{
		Venue: venue, Instrument: "BTC/USDT", BaseAssetID: "synthetic:BTC", QuoteAssetID: "synthetic:USDT",
		Epoch: epoch, BookVersion: version, Quality: book.QualityReady,
	}
	if quality == "I" {
		st.Quality = book.QualityInvalid
	}
	return st
}

func label(st book.State) string {
	quality := "R"
	if st.Quality != book.QualityReady {
		quality = "I"
	}
	return fmt.Sprintf("%s%d%s", st.Epoch, st.BookVersion, quality)
}

// drain takes everything that waits.
func drain(in *input) (out []book.State) {
	for {
		st, ok := in.take()
		if !ok {
			return out
		}
		out = append(out, st)
	}
}

func TestInputMergesWithinOneMarket(t *testing.T) {
	// Every case starts after a2R was applied. Its words are
	// <epoch><version><quality>, in the order of arrival.
	for _, tc := range []struct {
		name, puts, want string
		merged           uint64
	}{
		{"one state", "a3R", "a3R", 0},
		{"the latest ready state wins", "a3R a4R a5R", "a5R", 2},
		{"invalid between two ready states", "a3R a4I a5R", "a4I a5R", 1},
		{"invalid first", "a3I a4R a5R a6R", "a3I a6R", 2},
		{"invalid last", "a3R a4R a5I", "a5I", 2},
		{"the first invalid state gives the reason", "a3I a4R a5I a6R", "a3I a6R", 2},
		{"two invalid states", "a3I a4I", "a3I a4I", 0},
		{"a new epoch merges like any ready state", "a3R b1R b2R", "b2R", 2},
		{"invalid state of a new epoch", "a3R b1I b2I b3R b4R", "b1I b4R", 3},
		{"new epoch, same version", "a3R b3R", "b3R", 1},
		{"invalid state of a new epoch, same version", "a3R b3I b4R", "b3I b4R", 1},
		{"repeated state", "a3R a3R", "a3R", 0},
		{"repeated invalid state", "a3I a3I a4R", "a3I a4R", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newInput()
			in.put(step("binance", "a", 2, "R"))
			drain(in)
			for _, word := range strings.Fields(tc.puts) {
				in.put(step("binance", word[:1], int64(word[1]-'0'), word[2:]))
			}
			var got []string
			for _, st := range drain(in) {
				got = append(got, label(st))
			}
			if s := strings.Join(got, " "); s != tc.want || in.mergedStates() != tc.merged {
				t.Errorf("%s gives %q, %d merged; want %q, %d", tc.puts, s, in.mergedStates(), tc.want, tc.merged)
			}
		})
	}
}

func TestInputKeepsWhatFollowsAServedInvalidState(t *testing.T) {
	in := newInput()
	in.put(step("binance", "a", 1, "I"))
	in.put(step("binance", "a", 2, "R"))
	if st, _ := in.take(); label(st) != "a1I" {
		t.Fatalf("first %s, want a1I", label(st))
	}
	// a1I is with the engines: the next invalid state counts again.
	in.put(step("binance", "a", 3, "I"))
	in.put(step("binance", "a", 4, "R"))
	if got := drain(in); len(got) != 2 || label(got[0]) != "a3I" || label(got[1]) != "a4R" {
		t.Fatalf("then %v, want a3I a4R", got)
	}
}

func TestInputServesMarketsInTurn(t *testing.T) {
	in := newInput()
	in.put(step("busy", "a", 1, "I"))
	in.put(step("busy", "a", 2, "R"))
	in.put(step("quiet", "a", 1, "R"))
	other := step("busy", "a", 1, "R")
	other.QuoteAssetID = "synthetic:EUR" // another market: it replaces nothing
	in.put(other)
	var got []string
	for version := int64(3); ; version++ {
		st, ok := in.take()
		if !ok || version > 6 {
			break
		}
		got = append(got, st.Venue+" "+label(st))
		in.put(step("busy", "a", version, "R")) // the busy market never pauses
	}
	if want := []string{"busy a1I", "quiet a1R", "busy a1R", "busy a5R"}; !slices.Equal(got, want) {
		t.Errorf("served %q, want %q", got, want)
	}
}

// TestInputProperties puts and takes at random and checks every state that
// comes out against all that went in.
func TestInputProperties(t *testing.T) {
	const markets = 4
	type model struct {
		put       []book.State
		out       int // how many of put the engines are past
		overtaken int // states of other markets served while this one waits
	}
	for seed := range uint64(2000) {
		rnd := rand.New(rand.NewPCG(seed, 87))
		in := newInput()
		models := map[string]*model{}
		var puts, takes uint64
		check := func() bool {
			select {
			case <-in.ready:
			default:
				if len(in.waiting) > 0 {
					t.Fatalf("seed %d: %d markets wait without a token", seed, len(in.waiting))
				}
				return false
			}
			st, ok := in.take()
			if !ok {
				t.Fatalf("seed %d: a token without a state", seed)
			}
			takes++
			m := models[st.Venue]
			at := m.out + slices.IndexFunc(m.put[m.out:], func(p book.State) bool { return label(p) == label(st) })
			if at < m.out {
				t.Fatalf("seed %d: %s %s came again or out of order", seed, st.Venue, label(st))
			}
			if m.out > 0 && m.put[m.out-1].Quality == book.QualityReady && st.Quality == book.QualityReady {
				before, skipped := m.put[m.out-1], m.put[m.out:at]
				if slices.ContainsFunc(skipped, func(p book.State) bool { return p.Quality != book.QualityReady }) {
					t.Fatalf("seed %d: %s: from %s to %s over an invalid state", seed, st.Venue, label(before), label(st))
				}
			}
			m.out, m.overtaken = at+1, 0
			for venue, o := range models {
				if venue == st.Venue || o.out == len(o.put) {
					continue
				}
				if o.overtaken++; o.overtaken >= markets {
					t.Fatalf("seed %d: %s waits while others are served %d times", seed, venue, o.overtaken)
				}
			}
			return true
		}
		for range 200 {
			if rnd.IntN(3) == 0 {
				check()
				continue
			}
			venue := fmt.Sprint("v", rnd.IntN(markets))
			m := models[venue]
			if m == nil {
				m = &model{}
				models[venue] = m
			}
			epoch, version, quality := "a", int64(len(m.put)), "R"
			if len(m.put) > 0 {
				epoch = m.put[len(m.put)-1].Epoch
			}
			if rnd.IntN(8) == 0 {
				epoch = string(epoch[0] + 1)
			}
			if rnd.IntN(4) == 0 {
				quality = "I"
			}
			m.put = append(m.put, step(venue, epoch, version, quality))
			in.put(m.put[len(m.put)-1])
			puts++
			if len(in.waiting) > len(in.slots) {
				t.Fatalf("seed %d: %d entries wait for %d markets", seed, len(in.waiting), len(in.slots))
			}
		}
		for check() {
		}
		for venue, m := range models {
			if m.out != len(m.put) {
				t.Fatalf("seed %d: the latest state of %s never came", seed, venue)
			}
		}
		if puts != takes+in.mergedStates() {
			t.Fatalf("seed %d: %d put, %d taken, %d merged", seed, puts, takes, in.mergedStates())
		}
	}
}

// TestInputUnderConcurrentFeeds runs the token protocol of the host with one
// feed per market: nothing may be left behind without a token.
func TestInputUnderConcurrentFeeds(t *testing.T) {
	const venues, states = 8, 2000
	in := newInput()
	var feeds sync.WaitGroup
	for v := range venues {
		feeds.Go(func() {
			for i := range int64(states) {
				quality := "R"
				if i%50 == 49 && i != states-1 {
					quality = "I"
				}
				in.put(step(fmt.Sprint("v", v), "a", i+1, quality))
			}
		})
	}
	last, taken := map[string]book.State{}, uint64(0)
	for finished := 0; finished < venues; {
		select {
		case <-in.ready:
		case <-time.After(10 * time.Second):
			t.Fatal("a state waits without a token")
		}
		st, ok := in.take()
		if !ok {
			t.Fatal("a token without a state")
		}
		taken++
		before := last[st.Venue]
		if st.BookVersion <= before.BookVersion {
			t.Fatalf("%s: version %d after %d", st.Venue, st.BookVersion, before.BookVersion)
		}
		// 50, 100, ... are invalid.
		if before.Quality == book.QualityReady && st.Quality == book.QualityReady && before.BookVersion/50 != st.BookVersion/50 && st.BookVersion != states {
			t.Fatalf("%s: from %s to %s over an invalid state", st.Venue, label(before), label(st))
		}
		last[st.Venue] = st
		if st.BookVersion == states {
			finished++
		}
	}
	feeds.Wait()
	if len(in.waiting) != 0 || len(in.ready) != 0 {
		t.Errorf("%d markets and %d tokens left", len(in.waiting), len(in.ready))
	}
	if taken+in.mergedStates() != venues*states {
		t.Errorf("%d taken and %d merged of %d", taken, in.mergedStates(), venues*states)
	}
}
