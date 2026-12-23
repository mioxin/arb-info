package loadprofile

import (
	"math"
	"testing"
	"time"
)

func TestExpect(t *testing.T) {
	p, err := Load(root, profileFile)
	if err != nil {
		t.Fatal(err)
	}
	// 5 s in 30 min and 2 s in 45 min without a book.
	loss := 5.0/1800 + 2.0/2700
	usable := (1 - loss) * (1 - loss)
	functional := p.ForFunctional()
	for _, tc := range []struct {
		p                                Profile
		rate                             int
		input, signals, upserts, renders float64
	}{
		// 3 open assets, 6 venue pairs
		{p: p, rate: 2, input: 80, signals: 18, upserts: 72, renders: 72},
		{p: p, rate: 10, input: 400, signals: 18, upserts: 360, renders: 360},
		{p: p, rate: 50, input: 2000, signals: 18, upserts: 1800, renders: 18 * 60}, // one frame, one revision
		{p: functional, rate: 2, input: 40, signals: 12, upserts: 48, renders: 48},  // 2 open assets
	} {
		got := tc.p.Expect(tc.rate)
		for name, pair := range map[string][2]float64{
			"input":    {got.InputPerS, tc.input},
			"upserts":  {got.UpsertsPerS, tc.upserts * usable},
			"renders":  {got.RendersPerS, tc.renders * usable},
			"signals":  {float64(got.SignalsPerView), tc.signals},
			"coverage": {got.CoverageLoss, loss},
		} {
			if math.Abs(pair[0]-pair[1]) > 1e-9 {
				t.Errorf("%d updates/s: %s is %v, want %v", tc.rate, name, pair[0], pair[1])
			}
		}
	}
}

func TestBurstInput(t *testing.T) {
	p, err := Load(root, profileFile)
	if err != nil {
		t.Fatal(err)
	}
	burst := time.Unix(0, 0).Add(1000 * p.Burst.Every)
	const calm, busy = 80, 900 // updates per second of 40 markets
	for name, tc := range map[string]struct {
		from, to time.Duration // after the start of a burst
		bursts   int
		want     float64
	}{
		"calm":            {2 * time.Minute, 12 * time.Minute, 0, 600 * calm},
		"one whole burst": {-time.Minute, 2 * time.Minute, 1, 120*calm + 60*busy},
		"second half":     {30 * time.Second, 90 * time.Second, 0, 30*calm + 30*busy},
		"first half":      {-30 * time.Second, 30 * time.Second, 1, 30*calm + 30*busy},
		"two hours":       {2 * time.Minute, 122 * time.Minute, 4, 116*60*calm + 240*busy},
	} {
		from, to := burst.Add(tc.from), burst.Add(tc.to)
		if got := p.BurstInput(2, from, to); math.Abs(got-tc.want) > 1e-6 {
			t.Errorf("%s: %v updates, want %v", name, got, tc.want)
		}
		if got := len(p.BurstsBetween(from, to)); got != tc.bursts {
			t.Errorf("%s: %d bursts start, want %d", name, got, tc.bursts)
		}
	}
}
