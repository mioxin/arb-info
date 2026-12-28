// Package marketdata runs market-data's feeds: one market loop per feed
// reduces raw records into a book, publishes book states for the engine
// (re-announcing the current one periodically), archives every record and
// samples the book once a second.
package marketdata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketmetrics"
)

// Feed delivers one market's raw records in order. A feed sends the exact
// recorded envelope lines; the loop decodes them, so the archived bytes are
// exactly the reducer's input.
type Feed interface {
	Run(ctx context.Context, out chan<- []byte) error
}

// sampleLag is how long the loop waits in silence before taking a second's
// sample, for records still in flight.
const sampleLag = 250 * time.Millisecond

// Loop is one market's single-goroutine pipeline.
type Loop struct {
	Market  archive.Market
	Subject string
	Feed    Feed
	// Reducer is the venue's book reducer; its format decides how the
	// records are decoded and checkpointed.
	Reducer archive.Reducer
	Writer  *archive.Writer
	// Publish sends a book state; it must not block (NATS Core buffers).
	Publish func(subject string, data []byte) error
	// Offer hands a sample to the aggregator without blocking; may be nil.
	Offer  func(marketmetrics.Sample)
	Logger *slog.Logger
	NowMS  func() int64
	// Reannounce republishes the last book state unchanged once it is
	// this old, so a consumer that missed it or starts late converges
	// (docs/contracts/v1/README.md). Zero disables it.
	Reannounce time.Duration

	rejected      atomic.Int64
	published     atomic.Int64
	reannounced   atomic.Int64
	lastRecordMS  atomic.Int64 // receive time of the last accepted record
	nextSample    int64
	lastState     []byte
	lastPublishMS int64
}

// Rejected counts records the reducer refused; Published new book states;
// Reannounced republished unchanged ones.
func (l *Loop) Rejected() int64    { return l.rejected.Load() }
func (l *Loop) Published() int64   { return l.published.Load() }
func (l *Loop) Reannounced() int64 { return l.reannounced.Load() }

// Run drives the loop until ctx ends; the feed stops with it. The open
// segment is closed on the way out, and the writer's uploader drains it.
func (l *Loop) Run(ctx context.Context) error {
	if l.NowMS == nil {
		l.NowMS = func() int64 { return time.Now().UnixMilli() }
	}
	if l.Logger == nil {
		l.Logger = slog.Default()
	}
	// The first segment opens before the feed starts, so its first record
	// cannot predate the segment.
	l.Writer.Start(l.Reducer.Save())
	l.nextSample = (l.NowMS()/1000 + 1) * 1000
	in := make(chan []byte, 1024)
	feedErr := make(chan error, 1)
	go func() { feedErr <- l.Feed.Run(ctx, in) }()
	tick := time.NewTicker(sampleLag)
	defer tick.Stop()
	defer l.Writer.Finish()
	for {
		select {
		case line := <-in:
			l.handle(line)
		case <-tick.C:
			l.sampleThrough(l.NowMS() - sampleLag.Milliseconds())
			l.Writer.Tick(l.Reducer.Save)
			l.reannounce()
		case err := <-feedErr:
			if ctx.Err() != nil {
				return nil
			}
			if err == nil {
				err = errors.New("feed stopped")
			}
			return fmt.Errorf("%s feed: %w", l.Market, err)
		case <-ctx.Done():
			// The feed flushes its control data on the way out; wait for
			// it so nothing closes its files underneath.
			<-feedErr
			return nil
		}
	}
}

func (l *Loop) handle(line []byte) {
	if len(line) > archive.MaxLineBytes {
		// Neither applied nor archived, so replay agrees with the book.
		l.rejected.Add(1)
		l.Logger.Warn("record over the line cap dropped", "market", l.Market.String(), "bytes", len(line))
		return
	}
	rec, decodeErr := l.Reducer.Decode(line)
	at := rec.AtMS
	if decodeErr != nil {
		// A line without a usable receive time is archived in place and
		// moves no clock: replay skips it by the same rule.
		at = l.Writer.LastAt()
	} else {
		// Samples for every second this record lies past come first:
		// second t covers records stamped at or before t.
		l.sampleThrough(at - 1)
		if l.Writer.Due(at, len(line)) {
			l.Writer.Rotate(at, l.Reducer.Save())
		}
	}
	before := l.Reducer.Version()
	err := decodeErr
	if err == nil {
		err = l.Reducer.Apply(rec)
	}
	if err != nil {
		l.rejected.Add(1)
		l.Logger.Warn("record rejected", "market", l.Market.String(), "error", err)
	} else {
		l.lastRecordMS.Store(at)
	}
	epoch := rec.Epoch
	if epoch == "" {
		epoch = l.Reducer.Epoch()
	}
	l.Writer.Append(line, at, epoch, rec.FirstSeq, rec.LastSeq, decodeErr == nil && rec.HasSeq)
	if l.Reducer.Version() != before {
		l.publish()
	}
}

func (l *Loop) publish() {
	data, err := json.Marshal(l.Reducer.State())
	if err != nil {
		// Never re-announce a state older than the book.
		l.lastState = nil
		l.Logger.Warn("book state not encoded", "market", l.Market.String(), "error", err)
		return
	}
	l.lastState = data
	if l.send(data) {
		l.published.Add(1)
	}
}

// reannounce republishes the last state byte for byte, original timestamps
// and book_version included: consumers that already applied it skip it.
// It runs on the sample tick, so the period is rounded up to sampleLag.
func (l *Loop) reannounce() {
	if l.Reannounce <= 0 || l.lastState == nil || l.NowMS()-l.lastPublishMS < l.Reannounce.Milliseconds() {
		return
	}
	if l.send(l.lastState) {
		l.reannounced.Add(1)
	}
}

func (l *Loop) send(data []byte) bool {
	l.lastPublishMS = l.NowMS()
	if err := l.Publish(l.Subject, data); err != nil {
		l.Logger.Warn("book state not published", "market", l.Market.String(), "error", err)
		return false
	}
	return true
}

// sampleThrough emits the sample of every whole second up to limitMS.
func (l *Loop) sampleThrough(limitMS int64) {
	for l.nextSample <= limitMS {
		t := l.nextSample
		l.nextSample += 1000
		if l.Offer == nil {
			continue
		}
		ready, _ := l.Reducer.Readiness(t)
		var st book.State
		if ready {
			st = l.Reducer.State()
		}
		l.Offer(marketmetrics.NewSample(l.Market.Exchange, l.Market.Instrument, t, ready, st))
	}
}
