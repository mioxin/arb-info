package main

import (
	"testing"
	"time"
)

func TestRenders(t *testing.T) {
	open := time.UnixMilli(1_800_000_000_000)
	at := func(ms int) time.Time { return open.Add(time.Duration(ms) * time.Millisecond) }
	starts := map[revision]start{
		{"a", 1}: {source: at(-500), seen: at(-400), expires: at(5000), timed: true}, // in the first snapshot
		{"a", 2}: {source: at(1000), seen: at(1100), expires: at(5000), timed: true},
		{"a", 3}: {source: at(1000), seen: at(1500), expires: at(5000)}, // a refresh
		{"b", 1}: {source: at(2000), seen: at(2100), expires: at(4000), timed: true},
		{"c", 1}: {source: at(2000), seen: at(2100), expires: at(4000), timed: true},
	}
	r := newRenders(func(episode string, number int64) (start, bool) {
		s, ok := starts[revision{episode, number}]
		return s, ok
	}, 400, 800)
	r.opened()
	for _, e := range []struct {
		event, episode string
		revision       int64
		ms             int
	}{
		{"live", "", 0, 0},
		{"shown", "a", 1, 10},
		{"shown", "a", 2, 1300}, // 300 ms after its source
		{"shown", "a", 3, 1600},
		{"shown", "x", 1, 1700},
		{"shown", "b", 1, 2900}, // 900 ms
		{"shown", "c", 1, 2900},
		{"gone", "b", 0, 4400}, // within a tick of the page's clock
		{"gone", "c", 0, 4600}, // too late
	} {
		r.event(probeEvent{Event: e.event, Episode: e.episode, Revision: e.revision, AtMS: at(e.ms).UnixMilli()}, true)
	}
	if r.Shown != 6 || r.Timed != 3 || r.Snapshots != 1 || r.Refreshes != 1 || r.Unknown != 1 || r.Expired != 1 {
		t.Errorf("%+v, want 3 of 6 timed and one of each exception", r)
	}
	if got := r.Latency.within(400); got != 1.0/3 {
		t.Errorf("within 400 ms: %v, want a third", got)
	}
	r.event(probeEvent{Event: "gone", Episode: "a", AtMS: at(60_000).UnixMilli()}, false)
	if r.Expired != 1 {
		t.Error("an event outside the window was counted")
	}
}
