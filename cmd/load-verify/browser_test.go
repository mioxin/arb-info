package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/topology"
)

func TestRenders(t *testing.T) {
	open := time.UnixMilli(1_800_000_000_000)
	at := func(ms int) time.Time { return open.Add(time.Duration(ms) * time.Millisecond) }
	b := newBus(topology.View{})
	b.starts = map[revision]start{
		{"a", 1}: {source: at(-500), seen: at(-400), expires: at(5000), timed: true}, // in the first snapshot
		{"a", 2}: {source: at(1000), seen: at(1100), expires: at(5000), timed: true},
		{"a", 3}: {source: at(1000), seen: at(1500), expires: at(5000)}, // a refresh
		{"b", 1}: {source: at(2000), seen: at(2100), expires: at(4000), timed: true},
		{"c", 1}: {source: at(2000), seen: at(2100), expires: at(4000), timed: true},
	}
	r := newRenders(b, 400, 800)
	r.opened(open)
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
		r.event(probeEvent{Event: e.event, Episode: e.episode, Revision: e.revision, AtMS: at(e.ms).UnixMilli()}, at(e.ms))
	}
	if r.Shown != 6 || r.Timed != 3 || r.Snapshots != 1 || r.Refreshes != 1 || r.Unknown != 1 || r.Expired != 1 {
		t.Errorf("%+v, want 3 of 6 timed and one of each exception", r)
	}
	if got := r.Latency.within(400); got != 1.0/3 {
		t.Errorf("within 400 ms: %v, want a third", got)
	}
	r.end(at(5400)) // row a expired 400 ms ago, which the page may still show
	r.event(probeEvent{Event: "gone", Episode: "a", AtMS: at(60_000).UnixMilli()}, at(60_000))
	r.event(probeEvent{Event: "shown", Episode: "b", Revision: 1, AtMS: at(60_000).UnixMilli()}, at(60_000))
	r.finish()
	if r.Expired != 1 || r.Shown != 6 {
		t.Errorf("%+v: an event outside the window was counted", r)
	}
}

func TestFrozenPage(t *testing.T) {
	open := time.UnixMilli(1_800_000_000_000)
	at := func(seconds int) time.Time { return open.Add(time.Duration(seconds) * time.Second) }
	b := newBus(topology.View{})
	b.starts[revision{"a", 1}] = start{source: at(1), seen: at(1), expires: at(3), timed: true}

	// The row expires within the window and leaves long after it, or never.
	for name, leaves := range map[string]bool{"leaves after the window": true, "never leaves": false} {
		r := newRenders(b, 400, 800)
		r.opened(open)
		r.begin(open)
		r.event(probeEvent{Event: "live", AtMS: open.UnixMilli()}, open)
		r.event(probeEvent{Event: "shown", Episode: "a", Revision: 1, AtMS: at(1).UnixMilli()}, at(1))
		r.end(at(10))
		if leaves {
			r.event(probeEvent{Event: "gone", Episode: "a", AtMS: at(300).UnixMilli()}, at(300))
		}
		r.finish()
		if r.Expired != 1 {
			t.Errorf("a row that %s: %d expired, want 1", name, r.Expired)
		}
	}
}

func TestSecondLookup(t *testing.T) {
	open := time.UnixMilli(1_800_000_000_000)
	at := func(ms int) time.Time { return open.Add(time.Duration(ms) * time.Millisecond) }
	// A step is a message of the bus or, with event, a line of the probe. Its
	// frame is 100 ms older.
	type step struct {
		ms       int
		event    string
		revision int64
	}
	type counts struct{ Timed, Snapshots, Unknown, FoundLate, Expired int64 }
	for name, tc := range map[string]struct {
		steps  []step
		want   counts
		newest int64 // that the bus knew at the first lookup
	}{
		"found late": {
			[]step{{5000, "shown", 1}, {5010, "", 1}, {5700, "gone", 0}, {6000, "gone", 0}}, counts{Timed: 1, FoundLate: 1}, 0,
		},
		"found at the end": {
			[]step{{5000, "shown", 1}, {5010, "", 1}, {5700, "gone", 0}}, counts{Timed: 1, FoundLate: 1}, 0,
		},
		"found late, after its row left too late": {
			[]step{{5000, "shown", 1}, {5010, "", 1}, {5950, "gone", 0}, {6000, "gone", 0}},
			counts{Timed: 1, FoundLate: 1, Expired: 1}, 0,
		},
		"found late, and its row never leaves": {
			[]step{{5000, "shown", 1}, {5010, "", 1}}, counts{Timed: 1, FoundLate: 1, Expired: 1}, 0,
		},
		"found too late": {
			[]step{{5000, "shown", 1}, {6000, "gone", 0}, {6010, "", 1}}, counts{Unknown: 1}, 0,
		},
		"never published": {
			[]step{{5000, "shown", 1}, {6000, "gone", 0}}, counts{Unknown: 1}, 0,
		},
		"never published, unlike the one before": {
			[]step{{4000, "", 1}, {5000, "shown", 2}, {6000, "gone", 0}}, counts{Unknown: 1}, 1,
		},
		"forgotten": {
			[]step{{100, "", 1}, {40_000, "", 2}, {40_100, "shown", 1}, {41_100, "gone", 0}}, counts{Unknown: 1}, 2,
		},
		"found after a login": {
			[]step{{5000, "shown", 1}, {5010, "", 1}, {5100, "opened", 0}, {7000, "live", 0}}, counts{Timed: 1, FoundLate: 1}, 0,
		},
		"never published, before a login": {
			[]step{{5000, "shown", 1}, {5100, "opened", 0}, {7000, "live", 0}}, counts{Unknown: 1}, 0,
		},
		"found late on a page that just opened": {
			[]step{{5000, "opened", 0}, {7000, "live", 0}, {7000, "shown", 1}, {7010, "", 1}, {7700, "gone", 0}},
			counts{Timed: 1, FoundLate: 1}, 0,
		},
		"never found on a page that just opened": {
			[]step{{5000, "opened", 0}, {7000, "live", 0}, {7000, "shown", 1}, {8000, "gone", 0}}, counts{Snapshots: 1}, 0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBus(topology.View{PresetVersion: "p", RequestedQuote: "100"})
			r := newRenders(b, 400, 800)
			r.opened(open)
			r.begin(open)
			r.event(probeEvent{Event: "live", AtMS: open.UnixMilli()}, open)
			for _, s := range tc.steps {
				switch s.event {
				case "":
					u := testSignal("a", s.revision, at(s.ms-300))
					u.ExpiresAtMS = at(s.ms + 300).UnixMilli()
					raw, err := json.Marshal(mutation{Type: "signal.upsert.v1", Signal: &u})
					if err != nil {
						t.Fatal(err)
					}
					b.onMutation(raw, at(s.ms))
				case "opened":
					r.opened(at(s.ms))
				default:
					r.event(probeEvent{Event: s.event, Episode: "a", Revision: s.revision, AtMS: at(s.ms - 100).UnixMilli()}, at(s.ms))
				}
			}
			r.end(at(60_000))
			r.finish()
			if got := (counts{r.Timed, r.Snapshots, r.Unknown, r.FoundLate, r.Expired}); got != tc.want {
				t.Errorf("%+v, want %+v", got, tc.want)
			}
			if want := 190 * time.Millisecond; tc.want.Timed == 1 && r.Latency.max != want { // from its source to its frame
				t.Errorf("latency %v, want %v", r.Latency.max, want)
			}
			if len(r.Lookups) != 1 || r.Lookups[0].Found != (tc.want.FoundLate == 1) || r.Lookups[0].Newest != tc.newest {
				t.Errorf("recorded %+v, want one lookup with the newest revision %d", r.Lookups, tc.newest)
			}
		})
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
		renders: newRenders(newBus(topology.View{}), 400, 800),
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
