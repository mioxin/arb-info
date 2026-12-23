package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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
	r.begin(open)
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
		r.event(probeEvent{Event: e.event, Episode: e.episode, Revision: e.revision, AtMS: at(e.ms).UnixMilli()})
	}
	if r.Shown != 6 || r.Timed != 3 || r.Snapshots != 1 || r.Refreshes != 1 || r.Unknown != 1 || r.Expired != 1 {
		t.Errorf("%+v, want 3 of 6 timed and one of each exception", r)
	}
	if got := r.Latency.within(400); got != 1.0/3 {
		t.Errorf("within 400 ms: %v, want a third", got)
	}
	r.end(at(5400)) // row a expired 400 ms ago, which the page may still show
	r.event(probeEvent{Event: "gone", Episode: "a", AtMS: at(60_000).UnixMilli()})
	r.event(probeEvent{Event: "shown", Episode: "b", Revision: 1, AtMS: at(60_000).UnixMilli()})
	r.finish()
	if r.Expired != 1 || r.Shown != 6 {
		t.Errorf("%+v: an event outside the window was counted", r)
	}
}

func TestFrozenPage(t *testing.T) {
	open := time.UnixMilli(1_800_000_000_000)
	at := func(seconds int) time.Time { return open.Add(time.Duration(seconds) * time.Second) }
	page := func() *renders {
		r := newRenders(func(episode string, _ int64) (start, bool) {
			return start{source: at(1), seen: at(1), expires: at(3), timed: true}, episode == "known"
		}, 400, 800)
		r.opened()
		r.begin(open)
		r.event(probeEvent{Event: "live", AtMS: open.UnixMilli()})
		return r
	}
	shown := func(episode string, seconds int) probeEvent {
		return probeEvent{Event: "shown", Episode: episode, Revision: 1, AtMS: at(seconds).UnixMilli()}
	}

	// The row expires within the window and leaves long after it, or never.
	for name, later := range map[string][]probeEvent{
		"leaves after the window": {{Event: "gone", Episode: "known", AtMS: at(300).UnixMilli()}},
		"never leaves":            nil,
	} {
		r := page()
		r.event(shown("known", 1))
		r.end(at(10))
		for _, e := range later {
			r.event(e)
		}
		r.finish()
		if r.Expired != 1 {
			t.Errorf("a row that %s: %d expired, want 1", name, r.Expired)
		}
	}

	// A page that has just opened may show what the bus has forgotten.
	r := page()
	r.event(shown("first", 0))
	r.event(shown("forgotten", 40))
	if r.Snapshots != 1 || r.Unknown != 1 {
		t.Errorf("%d from the snapshot and %d unknown, want one of each", r.Snapshots, r.Unknown)
	}
}

// fakeNode replaces the probe by a shell script, which has a directory of
// its own in $DIR.
func fakeNode(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "node"), []byte("#!/bin/sh\nDIR='"+dir+"'\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// The first page works, the next two end at once.
func TestBrowserOutageAfterPlannedLogin(t *testing.T) {
	fakeNode(t, `echo x >> "$DIR/runs"
case $(wc -l < "$DIR/runs") in 2|3) exit 1 ;; esac
echo "{\"event\":\"live\",\"at_ms\":$(date +%s%3N)}"
cat > /dev/null
`)
	p := loadProfile(t)
	p.Clients.WebSocket = 0
	b := &browser{
		client: newClient(newFakeAPI(t).URL, p, nil, nil, 700*time.Millisecond), account: &account{name: "page"},
		renders: newRenders(func(string, int64) (start, bool) { return start{}, false }, 400, 800),
	}
	ctx, stop := context.WithTimeout(t.Context(), 4*time.Second)
	defer stop()
	b.run(ctx)
	var got []string
	for _, h := range b.holes {
		got = append(got, h.reason)
	}
	want := []string{holeStart, holeRelogin, holeLost}
	if len(got) < 3 || !slices.Equal(got[:3], want) {
		t.Fatalf("holes %v, want %v first", got, want)
	}
	if planned, lost := b.holes[1], b.holes[2]; planned.to.Sub(planned.from) > time.Second || lost.to.Sub(lost.from) < 2*time.Second {
		t.Errorf("planned %v, lost %v: want the two failed pages in the second", planned.to.Sub(planned.from), lost.to.Sub(lost.from))
	}
}
