// Package synthetic generates a deterministic Binance-style diff-depth
// feed (binance-depth-v1 envelopes) for one market while no venue feed is
// admitted. It keeps its own true book, independent of internal/book, and
// can write it as control data for the replay acceptance.
package synthetic

import (
	"bufio"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"time"
)

// Config shapes the generated stream. Prices are integer cents around
// MidCents; quantities are integer thousandths.
type Config struct {
	Venue     string `json:"venue"`
	Seed      uint64 `json:"seed"`
	Rate      int    `json:"rate_per_second"`
	MidCents  int64  `json:"mid_cents"`
	TickCents int64  `json:"tick_cents"`
	Levels    int    `json:"levels"`
	Reconnect Dur    `json:"reconnect_every"`
	SyncFor   Dur    `json:"sync_for"`
	Gap       Dur    `json:"gap_every"`
	Duplicate int    `json:"duplicate_every"`
}

// Dur is a time.Duration written as a Go duration string in JSON.
type Dur struct{ time.Duration }

func (d *Dur) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	d.Duration = v
	return err
}

// Control is one line of control data, written between records: the
// expected readiness after the record stamped AtMS and, on sampled
// records, the complete true book.
type Control struct {
	Venue   string      `json:"venue"`
	AtMS    int64       `json:"at_ms"`
	Expect  string      `json:"expect"`
	Deleted bool        `json:"deleted,omitempty"`
	Bids    [][2]string `json:"bids,omitempty"`
	Asks    [][2]string `json:"asks,omitempty"`
}

// Feed is one market's generator.
type Feed struct {
	cfg     Config
	r       *rand.Rand
	now     func() time.Time
	control *bufio.Writer

	base        string // the first epoch; reconnects derive from it
	epoch       string
	epochN      int
	seq         uint64
	lastAt      int64
	mid         int64
	bids        map[int64]int64
	asks        map[int64]int64
	prev        []byte    // last delta, resent as a duplicate
	pending     []Control // one per generated line not yet sent
	lastDeleted bool
	records     int
	bridged     bool // a delta followed the last snapshot
	disrupt     string
	syncTill    time.Time
	nextConn    time.Time
	nextGap     time.Time
}

// New builds a generator. control may be nil; now defaults to time.Now.
func New(cfg Config, control io.Writer, now func() time.Time) *Feed {
	if cfg.Rate <= 0 {
		cfg.Rate = 20
	}
	if cfg.MidCents <= 0 {
		cfg.MidCents = 10_000
	}
	if cfg.TickCents <= 0 {
		cfg.TickCents = 1
	}
	cfg.MidCents -= cfg.MidCents % cfg.TickCents
	if cfg.Levels <= 0 {
		cfg.Levels = 20
	}
	if cfg.Duplicate <= 0 {
		cfg.Duplicate = 50
	}
	if now == nil {
		now = time.Now
	}
	var id [4]byte
	_, _ = crand.Read(id[:])
	base := cfg.Venue + "-" + hex.EncodeToString(id[:])
	f := &Feed{
		cfg: cfg, r: rand.New(rand.NewPCG(cfg.Seed, 1)), now: now,
		base: base, epoch: base,
		seq: 1000, mid: cfg.MidCents,
		bids: map[int64]int64{}, asks: map[int64]int64{},
	}
	if control != nil {
		f.control = bufio.NewWriter(control)
	}
	for i := 1; i <= cfg.Levels; i++ {
		f.bids[f.mid-int64(i)*cfg.TickCents] = f.qty()
		f.asks[f.mid+int64(i)*cfg.TickCents] = f.qty()
	}
	return f
}

// Run emits records at the configured rate until ctx ends.
func (f *Feed) Run(ctx context.Context, out chan<- []byte) error {
	start := f.now()
	f.schedule(start)
	if err := f.send(ctx, out, f.snapshot()); err != nil {
		return err
	}
	t := time.NewTicker(time.Second / time.Duration(f.cfg.Rate))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return f.flush()
		case <-t.C:
		}
		for _, line := range f.Step() {
			if err := f.send(ctx, out, line); err != nil {
				return err
			}
		}
	}
}

func (f *Feed) schedule(now time.Time) {
	f.nextConn = after(now, f.cfg.Reconnect.Duration)
	f.nextGap = after(now, f.cfg.Gap.Duration)
}

// after is now+d, or the zero time (never) when d is not positive.
func after(now time.Time, d time.Duration) time.Time {
	if d <= 0 {
		return time.Time{}
	}
	return now.Add(d)
}

func (f *Feed) send(ctx context.Context, out chan<- []byte, line []byte) error {
	select {
	case out <- line:
	case <-ctx.Done():
		return f.flush()
	}
	return f.writeControl()
}

func (f *Feed) flush() error {
	if f.control != nil {
		return f.control.Flush()
	}
	return nil
}

// Step advances the stream by one tick and returns its records in order.
// The first call must follow an initial Snapshot.
func (f *Feed) Step() [][]byte {
	now := f.now()
	switch {
	case f.disrupt == "reconnect" && !now.Before(f.syncTill):
		f.disrupt = ""
		f.nextConn = after(now, f.cfg.Reconnect.Duration)
		return [][]byte{f.snapshot()}
	case f.disrupt == "gap" && !now.Before(f.syncTill):
		f.disrupt = ""
		f.nextGap = after(now, f.cfg.Gap.Duration)
		return [][]byte{f.snapshot()}
	case f.disrupt == "" && !f.nextConn.IsZero() && !now.Before(f.nextConn):
		f.disrupt = "reconnect"
		f.syncTill = now.Add(f.cfg.SyncFor.Duration)
		f.bridged = false
		old := f.epoch
		f.epochN++
		// Derived from the fixed base, so the id stays short however long
		// the feed runs.
		f.epoch = fmt.Sprintf("%s-r%d", f.base, f.epochN)
		return [][]byte{
			f.line(map[string]any{"kind": "interrupt", "epoch": old, "reason": "disconnect"}),
			f.line(map[string]any{"kind": "epoch", "reason": f.epoch}),
		}
	case f.disrupt == "" && !f.nextGap.IsZero() && !now.Before(f.nextGap):
		// One delta is lost on the wire: the true book changes, the
		// reducer sees a hole and invalidates until the next snapshot.
		f.disrupt = "gap"
		f.syncTill = now.Add(time.Second)
		f.bridged = false
		f.mutate()
		f.seq++
		return [][]byte{f.delta()}
	}
	if f.records%f.cfg.Duplicate == 0 && f.prev != nil && f.disrupt == "" {
		dup := f.restamp(f.prev)
		return [][]byte{dup}
	}
	return [][]byte{f.delta()}
}

// Snapshot returns the opening snapshot record.
func (f *Feed) Snapshot() []byte { return f.snapshot() }

func (f *Feed) snapshot() []byte {
	f.bridged = false
	return f.line(map[string]any{
		"kind": "snapshot", "epoch": f.epoch, "lastUpdateId": f.seq,
		"bids": pairs(f.bids, true), "asks": pairs(f.asks, false),
	})
}

func (f *Feed) delta() []byte {
	b, a, deleted := f.mutate()
	f.seq++
	line := f.line(map[string]any{"kind": "delta", "epoch": f.epoch, "U": f.seq, "u": f.seq, "b": b, "a": a})
	f.prev = line
	if f.disrupt == "" {
		f.bridged = true
	}
	f.lastDeleted = deleted
	return line
}

// mutate changes one or two levels of the true book and returns the wire
// pairs of the change.
func (f *Feed) mutate() (b, a [][2]string, deleted bool) {
	b, a = [][2]string{}, [][2]string{}
	// Occasionally walk the mid, deleting levels that would cross.
	if f.r.IntN(10) == 0 {
		f.mid += int64(f.r.IntN(3)-1) * f.cfg.TickCents
		for p := range f.bids {
			if p >= f.mid && len(f.bids) > 1 {
				delete(f.bids, p)
				b = append(b, [2]string{price(p), "0"})
				deleted = true
			}
		}
		for p := range f.asks {
			if p <= f.mid && len(f.asks) > 1 {
				delete(f.asks, p)
				a = append(a, [2]string{price(p), "0"})
				deleted = true
			}
		}
	}
	side, sign := f.bids, int64(-1)
	if f.r.IntN(2) == 0 {
		side, sign = f.asks, 1
	}
	p := f.mid + sign*int64(1+f.r.IntN(f.cfg.Levels))*f.cfg.TickCents
	var pair [2]string
	if _, ok := side[p]; ok && f.r.IntN(3) == 0 && len(side) > 1 {
		delete(side, p)
		pair = [2]string{price(p), "0"}
		deleted = true
	} else {
		q := f.qty()
		side[p] = q
		pair = [2]string{price(p), qty(q)}
	}
	if sign < 0 {
		b = append(b, pair)
	} else {
		a = append(a, pair)
	}
	slices.SortFunc(b, func(x, y [2]string) int { return compare(x[0], y[0]) })
	slices.SortFunc(a, func(x, y [2]string) int { return compare(x[0], y[0]) })
	return b, a, deleted
}

func (f *Feed) qty() int64 { return int64(1 + f.r.IntN(5000)) }

// stamp returns the next strictly increasing receive time.
func (f *Feed) stamp() int64 {
	at := max(f.now().UnixMilli(), f.lastAt+1)
	f.lastAt = at
	return at
}

func (f *Feed) line(m map[string]any) []byte {
	at := f.stamp()
	m["receivedAtMs"] = at
	if m["kind"] == "snapshot" || m["kind"] == "delta" {
		m["E"] = at - 1
	}
	raw, _ := json.Marshal(m)
	f.records++
	f.pending = append(f.pending, Control{Venue: f.cfg.Venue, AtMS: at})
	return raw
}

// restamp resends a previous delta with a fresh receive time.
func (f *Feed) restamp(prev []byte) []byte {
	var m map[string]any
	_ = json.Unmarshal(prev, &m)
	return f.line(m)
}

func (f *Feed) writeControl() error {
	if len(f.pending) == 0 {
		return nil
	}
	c := f.pending[0]
	f.pending = f.pending[1:]
	if f.control == nil {
		return nil
	}
	c.Expect = "invalid"
	if f.disrupt == "" && f.bridged {
		c.Expect = "ready"
		c.Deleted = f.lastDeleted
		if f.records%10 == 0 || c.Deleted {
			c.Bids, c.Asks = pairs(f.bids, true), pairs(f.asks, false)
		}
	}
	f.lastDeleted = false
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = f.control.Write(append(raw, '\n'))
	return err
}

func pairs(side map[int64]int64, descending bool) [][2]string {
	keys := make([]int64, 0, len(side))
	for p := range side {
		keys = append(keys, p)
	}
	slices.Sort(keys)
	if descending {
		slices.Reverse(keys)
	}
	out := make([][2]string, 0, len(keys))
	for _, p := range keys {
		out = append(out, [2]string{price(p), qty(side[p])})
	}
	return out
}

func price(cents int64) string { return fmt.Sprintf("%d.%02d", cents/100, cents%100) }
func qty(milli int64) string   { return fmt.Sprintf("%d.%03d", milli/1000, milli%1000) }

// compare orders the generator's fixed-format prices numerically.
func compare(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Epoch is the generator's current connection generation.
func (f *Feed) Epoch() string { return f.epoch }
