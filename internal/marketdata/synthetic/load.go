package synthetic

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// This file holds the optional behaviour of load feeds: a mid that stays
// inside a band with a book of constant depth, and schedules read from the
// wall clock, so separate processes follow them together.

// Opportunity moves this market's mid by ShiftTicks while its asset's turn
// lasts. In every turn exactly Open of the Assets are shifted, and all
// assets get equally many turns. The markets of one asset share everything
// but ShiftTicks; the differences between their shifts are the price gaps.
type Opportunity struct {
	Assets      int   `json:"assets"`
	Index       int   `json:"index"` // this market's asset, from 0
	Open        int   `json:"open"`
	RotateEvery Dur   `json:"rotate_every"`
	ShiftTicks  int64 `json:"shift_ticks"`
}

// Burst raises the rate for Duration at every multiple of Every since the
// Unix epoch. With an Opportunity it also sets the number of open assets,
// which must not fall below the usual one.
type Burst struct {
	Rate     int `json:"rate_per_second"`
	Open     int `json:"open"`
	Duration Dur `json:"duration"`
	Every    Dur `json:"every"`
}

func (b *Burst) active(now time.Time) bool {
	return b != nil && now.UnixMilli()%b.Every.Milliseconds() < b.Duration.Milliseconds()
}

func (c Config) validateLoad() error {
	if c.BandTicks < 0 || c.QuantityScale < 0 {
		return errors.New("synthetic: band_ticks and quantity_scale must not be negative")
	}
	if c.BandTicks > 0 && c.MidCents <= (c.BandTicks+int64(c.Levels))*c.TickCents {
		return errors.New("synthetic: the band and the depth below it must stay above a price of zero")
	}
	if c.Phase != nil && !(*c.Phase >= 0 && *c.Phase < 1) {
		return errors.New("synthetic: phase must be from 0 up to 1")
	}
	o, b := c.Opportunity, c.Burst
	if o != nil {
		switch {
		case c.BandTicks == 0:
			return errors.New("synthetic: opportunity needs band_ticks")
		case o.Index < 0 || o.Index >= o.Assets || o.Open < 0 || o.Open > o.Assets:
			return fmt.Errorf("synthetic: opportunity index %d and open %d must fit %d assets", o.Index, o.Open, o.Assets)
		case o.RotateEvery.Duration < time.Second || o.ShiftTicks < 0:
			return errors.New("synthetic: opportunity needs rotate_every of at least 1s and no negative shift_ticks")
		}
	}
	if b != nil {
		switch {
		case b.Rate <= 0 || b.Duration.Duration < time.Second || b.Every.Duration <= b.Duration.Duration:
			return errors.New("synthetic: burst needs a rate and a duration of at least 1s that is shorter than every")
		case o == nil && b.Open != 0:
			return errors.New("synthetic: burst open needs an opportunity")
		case o != nil && (b.Open < o.Open || b.Open > o.Assets):
			return fmt.Errorf("synthetic: burst open is %d, want %d (the opportunity's open) to %d assets", b.Open, o.Open, o.Assets)
		}
	}
	return nil
}

// rate is the number of steps per second due at now.
func (f *Feed) rate(now time.Time) int {
	if f.cfg.Burst.active(now) {
		return f.cfg.Burst.Rate
	}
	return f.cfg.Rate
}

// untilStep is the time from now to the next step at rate.
func (f *Feed) untilStep(now time.Time, rate int) time.Duration {
	period := time.Second / time.Duration(rate)
	if f.cfg.Phase == nil {
		return period
	}
	offset := time.Duration(*f.cfg.Phase * float64(period))
	wait := period - time.Duration(now.UnixNano()-int64(offset))%period
	// A timer that fired a little early must not step twice.
	if wait < period/100 {
		wait += period
	}
	return wait
}

// shifted reports whether it is this market's asset's turn at now.
func (f *Feed) shifted(now time.Time) bool {
	o := f.cfg.Opportunity
	if o == nil {
		return false
	}
	open := o.Open
	if f.cfg.Burst.active(now) {
		open = f.cfg.Burst.Open
	}
	turn := now.UnixMilli() / o.RotateEvery.Milliseconds()
	return (int64(o.Index)+turn*int64(o.Open))%int64(o.Assets) < int64(open)
}

// bandMid is where the mid belongs at now.
func (f *Feed) bandMid(now time.Time) int64 {
	ticks := f.walked
	if f.shifted(now) {
		ticks += f.cfg.Opportunity.ShiftTicks
	}
	return f.cfg.MidCents + ticks*f.cfg.TickCents
}

// mutateBand is mutate for a market with a band: it either moves the whole
// book with the mid or requotes one level, so both sides always hold
// exactly Levels levels.
func (f *Feed) mutateBand() (b, a [][2]string, deleted bool) {
	if f.r.IntN(10) == 0 {
		// The pull back to the start grows with the distance and is
		// certain at the edge of the band.
		if f.r.Int64N(2*f.cfg.BandTicks) < f.cfg.BandTicks+f.walked {
			f.walked--
		} else {
			f.walked++
		}
	}
	if mid := f.bandMid(f.now()); mid != f.mid {
		f.mid = mid
		return f.recentre(f.bids, -1), f.recentre(f.asks, 1), true
	}
	b, a = [][2]string{}, [][2]string{}
	offset := int64(1+f.r.IntN(f.cfg.Levels)) * f.cfg.TickCents
	q := f.qty()
	if f.r.IntN(2) == 0 {
		f.asks[f.mid+offset] = q
		a = append(a, [2]string{price(f.mid + offset), qty(q)})
	} else {
		f.bids[f.mid-offset] = q
		b = append(b, [2]string{price(f.mid - offset), qty(q)})
	}
	return b, a, false
}

// recentre deletes the side's levels outside the depth around the mid,
// quotes the missing ones and returns the wire pairs of the change. sign is
// -1 for bids and 1 for asks.
func (f *Feed) recentre(side map[int64]int64, sign int64) [][2]string {
	changed := [][2]string{}
	for p := range side {
		if d := (p - f.mid) * sign; d <= 0 || d > int64(f.cfg.Levels)*f.cfg.TickCents {
			delete(side, p)
			changed = append(changed, [2]string{price(p), "0"})
		}
	}
	for i := int64(1); i <= int64(f.cfg.Levels); i++ {
		p := f.mid + sign*i*f.cfg.TickCents
		if _, ok := side[p]; !ok {
			side[p] = f.qty()
			changed = append(changed, [2]string{price(p), qty(side[p])})
		}
	}
	slices.SortFunc(changed, func(x, y [2]string) int { return compare(x[0], y[0]) })
	return changed
}
