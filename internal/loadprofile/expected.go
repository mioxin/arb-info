package loadprofile

import "time"

// Expected is what a run at one steady rate should deliver without any
// disturbance but the configured faults. The rules samples_min and
// input_rate_min compare with it; docs/operations/targets.md derives it.
type Expected struct {
	// InputPerS is the nominal number of updates per second of all markets.
	InputPerS float64
	// SignalsPerView is the number of signals of one view at any time.
	SignalsPerView int
	// UpsertsPerS is the number of upserts per second in one view, so on
	// one stream.
	UpsertsPerS float64
	// RendersPerS is the number of revisions per second that one page can
	// show: a frame shows only the newest revision of a signal.
	RendersPerS float64
	// CoverageLoss is the share of time a market has no usable book.
	CoverageLoss float64
}

// framesPerS is the refresh rate of the measuring browser.
const framesPerS = 60

// Expect returns the expected numbers of a run at rate updates per second
// of every market.
func (p Profile) Expect(rate int) Expected {
	in := p.Input
	venues, open := len(in.Venues), p.openAssets(in.Opportunity.Share)
	loss := in.Faults.SyncFor.Seconds()/in.Faults.ReconnectEvery.Seconds() +
		in.Faults.GapRecoveryMax.Seconds()/in.Faults.GapEvery.Seconds()
	// Both books of a signal must be usable.
	usable := (1 - loss) * (1 - loss)
	// Every update of an open asset's market prices its pairs with the other
	// venues, and each pair is profitable in one direction.
	signals := open * venues * (venues - 1) / 2
	perSignal := float64(2 * rate) // either leg updates it
	return Expected{
		InputPerS:      float64(in.Assets * venues * rate),
		SignalsPerView: signals,
		UpsertsPerS:    float64(signals) * perSignal * usable,
		RendersPerS:    float64(signals) * min(perSignal, framesPerS) * usable,
		CoverageLoss:   loss,
	}
}

// BurstInput is the nominal number of updates a burst run with rate updates
// per second between the bursts offers from one moment to another.
func (p Profile) BurstInput(rate int, from, to time.Time) float64 {
	burst := 0
	for _, r := range p.Burst.UpdatesPerS {
		burst += r
	}
	in := p.BurstTime(from, to)
	calm := to.Sub(from) - in
	return float64(p.Input.Assets) * (float64(burst)*in.Seconds() + float64(rate*len(p.Input.Venues))*calm.Seconds())
}

// BurstTime is the time within bursts from one moment to another.
func (p Profile) BurstTime(from, to time.Time) time.Duration {
	var total time.Duration
	for _, start := range p.BurstsBetween(from.Add(-p.Burst.Duration), to) {
		end := start.Add(p.Burst.Duration)
		if start.Before(from) {
			start = from
		}
		if end.After(to) {
			end = to
		}
		total += end.Sub(start)
	}
	return total
}

// BurstsBetween lists the bursts that start after from and before to. They
// start at the multiples of burst.every since the Unix epoch.
func (p Profile) BurstsBetween(from, to time.Time) []time.Time {
	var out []time.Time
	every := p.Burst.Every.Milliseconds()
	for ms := (from.UnixMilli()/every + 1) * every; ms < to.UnixMilli(); ms += every {
		out = append(out, time.UnixMilli(ms))
	}
	return out
}
