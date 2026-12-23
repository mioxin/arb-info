package synthetic

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestEveryAssetTakesItsTurn checks that each turn opens exactly the
// configured number of assets, all of them during a burst, and that no
// asset gets more turns than another.
func TestEveryAssetTakesItsTurn(t *testing.T) {
	const assets, open = 10, 3
	var feeds []*Feed
	for i := range assets {
		f, err := New(Config{
			BandTicks:   5,
			Opportunity: &Opportunity{Assets: assets, Index: i, Open: open, RotateEvery: Dur{5 * time.Minute}, ShiftTicks: 50},
			Burst:       &Burst{Rate: 50, Open: assets, Duration: Dur{time.Minute}, Every: Dur{30 * time.Minute}},
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		feeds = append(feeds, f)
	}
	count := func(now time.Time) (n int) {
		for _, f := range feeds {
			if f.shifted(now) {
				n++
			}
		}
		return n
	}
	turns := make([]int, assets)
	start := time.Unix(1_800_000_000, 0) // a multiple of both periods
	for turn := range assets {
		now := start.Add(time.Duration(turn)*5*time.Minute + 2*time.Minute)
		if got := count(now); got != open {
			t.Fatalf("turn %d opens %d assets, want %d", turn, got, open)
		}
		for i, f := range feeds {
			if f.shifted(now) {
				turns[i]++
			}
		}
	}
	for i, n := range turns {
		if n != open {
			t.Errorf("asset %d had %d turns of %d, want %d", i, n, assets, open)
		}
	}
	for offset, want := range map[time.Duration]int{-time.Millisecond: open, 0: assets, time.Minute - time.Millisecond: assets, time.Minute: open} {
		if got := count(start.Add(offset)); got != want {
			t.Errorf("%v after the burst starts %d assets are open, want %d", offset, got, want)
		}
	}
}

// TestDuplicatesCanBeSwitchedOff compares the default with a negative
// period. A duplicate repeats a record apart from its receive time.
func TestDuplicatesCanBeSwitchedOff(t *testing.T) {
	for period, want := range map[int]int{0: 9, -1: 0} {
		clock := time.UnixMilli(1_000_000)
		f, err := New(Config{Venue: "v", Duplicate: period}, nil, func() time.Time { return clock })
		if err != nil {
			t.Fatal(err)
		}
		f.schedule(clock)
		f.Snapshot()
		duplicates, last := 0, []byte(nil)
		for range 499 {
			clock = clock.Add(50 * time.Millisecond)
			line := f.Step()[0]
			var record map[string]any
			if err := json.Unmarshal(line, &record); err != nil {
				t.Fatal(err)
			}
			delete(record, "receivedAtMs")
			body, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(body, last) {
				duplicates++
			}
			last = body
		}
		if duplicates != want {
			t.Errorf("duplicate_every %d gave %d duplicates, want %d", period, duplicates, want)
		}
	}
}

func TestImpossibleLoadFieldsAreRefused(t *testing.T) {
	turn := func(change func(*Opportunity)) *Opportunity {
		o := &Opportunity{Assets: 10, Open: 3, RotateEvery: Dur{time.Minute}, ShiftTicks: 50}
		change(o)
		return o
	}
	burst := Burst{Rate: 10, Duration: Dur{time.Second}, Every: Dur{time.Minute}}
	tooMany, tooWide, tooLong, noRate := burst, burst, burst, burst
	tooMany.Open, tooWide.Open, tooLong.Duration, noRate.Rate = 1, 2, burst.Every, 0
	for name, tc := range map[string]struct {
		cfg  Config
		want string
	}{
		"negative band":         {Config{BandTicks: -1}, "must not be negative"},
		"prices below zero":     {Config{MidCents: 60, Levels: 50, BandTicks: 10}, "above a price of zero"},
		"opportunity, no band":  {Config{Opportunity: turn(func(*Opportunity) {})}, "needs band_ticks"},
		"index outside":         {Config{BandTicks: 5, Opportunity: turn(func(o *Opportunity) { o.Index = 10 })}, "must fit 10 assets"},
		"too many open":         {Config{BandTicks: 5, Opportunity: turn(func(o *Opportunity) { o.Open = 11 })}, "must fit 10 assets"},
		"no rotation":           {Config{BandTicks: 5, Opportunity: turn(func(o *Opportunity) { o.RotateEvery = Dur{} })}, "rotate_every"},
		"burst without a rate":  {Config{Burst: &noRate}, "burst needs a rate"},
		"burst without an end":  {Config{Burst: &tooLong}, "shorter than every"},
		"burst open, no assets": {Config{Burst: &tooMany}, "needs an opportunity"},
		"burst without open":    {Config{BandTicks: 5, Opportunity: turn(func(*Opportunity) {}), Burst: &burst}, "burst open is 0, want 3"},
		"burst opens too many":  {Config{BandTicks: 5, Opportunity: turn(func(o *Opportunity) { o.Assets, o.Open = 1, 0 }), Burst: &tooWide}, "burst open is 2, want 0"},
	} {
		if _, err := New(tc.cfg, nil, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error with %q", name, err, tc.want)
		}
	}
}
