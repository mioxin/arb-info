package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/loadprofile"
)

func TestLongestAbove(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	// One letter a second: x is above the limit, o is not.
	points := func(pattern string) (out []agePoint) {
		for i, c := range pattern {
			age := time.Second // the limit itself is allowed
			if c == 'x' {
				age += time.Millisecond
			}
			out = append(out, agePoint{start.Add(time.Duration(i) * time.Second), age})
		}
		return out
	}
	for name, tc := range map[string]struct {
		pattern string
		excused []interval
		want    time.Duration
	}{
		"never":             {"oooo", nil, 0},
		"once":              {"oxoo", nil, time.Second},
		"longest of two":    {"xxoxxxo", nil, 3 * time.Second},
		"within a burst":    {"oxxxxo", []interval{{start, start.Add(5 * time.Second)}}, 0},
		"beyond the excuse": {"xxxxxx", []interval{{start, start.Add(4 * time.Second)}}, 2 * time.Second},
	} {
		if got := longestAbove(points(tc.pattern), time.Second, tc.excused); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func TestRecovering(t *testing.T) {
	p := loadProfile(t)
	burst := time.Unix(0, 0).Add(1000 * p.Burst.Every)
	got := recovering(p, burst.Add(90*time.Second), burst.Add(p.Burst.Every+time.Second))
	if len(got) != 2 || !got[0].from.Equal(burst) || !got[0].to.Equal(burst.Add(2*time.Minute)) {
		t.Errorf("intervals %v, want the burst under way and the next one, each with 60 s to recover", got)
	}
}

func TestStreamWindow(t *testing.T) {
	info := func(last, msgs, bytes uint64) *jetstream.StreamInfo {
		return &jetstream.StreamInfo{
			Config: jetstream.StreamConfig{MaxAge: time.Hour, MaxBytes: 1 << 30},
			State:  jetstream.StreamState{LastSeq: last, Msgs: msgs, Bytes: bytes},
		}
	}
	// 1 KiB each: a full stream holds 1,048,576 messages.
	for name, tc := range map[string]struct {
		arrived uint64 // in 10 minutes
		want    time.Duration
	}{
		"quiet":          {0, time.Hour},
		"age limit":      {60_000, time.Hour},
		"size limit, 2x": {1 << 21, 5 * time.Minute},
	} {
		if got := streamWindow(info(1000, 0, 0), info(1000+tc.arrived, 1000, 1000<<10), 10*time.Minute); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func TestReadEngines(t *testing.T) {
	s := &stand{evidence: t.TempDir(), profile: loadprofile.Profile{Engines: 2}}
	for name, text := range map[string]string{
		"engine-1": `time=T level=INFO msg="engine runtime" publisher="enqueued=9 acked=9 duplicate=0 dropped=1 failed=0" merged_books=2 late_books=1
time=T level=INFO msg="engine runtime" publisher="enqueued=20 acked=15 duplicate=1 dropped=3 failed=2" merged_books=7 late_books=4
`,
		"engine-2": "time=T level=INFO msg=\"engine runtime ready\"\n",
	} {
		if err := os.WriteFile(filepath.Join(s.evidence, name+".log"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var c counters
	logged, err := s.readEngines(&c)
	if err != nil || len(logged) != 2 || logged[0] != 2 || logged[1] != 0 {
		t.Fatalf("logged %v (%v), want two lines of the first engine", logged, err)
	}
	if c.PublisherLost != 5 || c.Merged != 7 || c.Late != 4 {
		t.Errorf("counters %+v, want the last line of each engine", c)
	}
}

func TestProcessUsage(t *testing.T) {
	before, _, err := processUsage(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for own := ownCPU(); ownCPU()-own < 100*time.Millisecond; {
	}
	after, memory, err := processUsage(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if used := after - before; used < 50*time.Millisecond || used > 5*time.Second || memory < 1<<20 {
		t.Errorf("after 100 ms of work: %v CPU, %d bytes", used, memory)
	}
}
