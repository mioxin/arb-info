// Package marketdata runs market-data's feeds: one market loop per feed
// reduces raw records into a book, publishes book states for the engine,
// archives every record and samples the book once a second.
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
	Book    *book.Book
	Writer  *archive.Writer
	// Publish sends a book state; it must not block (NATS Core buffers).
	Publish func(subject string, data []byte) error
	// Offer hands a sample to the aggregator without blocking; may be nil.
	Offer  func(marketmetrics.Sample)
	Logger *slog.Logger
	NowMS  func() int64

	rejected   atomic.Int64
	published  atomic.Int64
	nextSample int64
}

// Rejected counts records the reducer refused; Published book states.
func (l *Loop) Rejected() int64  { return l.rejected.Load() }
func (l *Loop) Published() int64 { return l.published.Load() }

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
	l.Writer.Start(l.Book.Save())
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
			l.Writer.Tick(l.Book.Save)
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
	var e book.Event
	decodeErr := json.Unmarshal(line, &e)
	at := e.ReceivedAtMS
	if decodeErr != nil {
		// A line without a usable receive time is archived in place and
		// moves no clock: replay skips it by the same rule.
		at = l.Writer.LastAt()
	} else {
		// Samples for every second this record lies past come first:
		// second t covers records stamped at or before t.
		l.sampleThrough(at - 1)
		if l.Writer.Due(at, len(line)) {
			l.Writer.Rotate(at, l.Book.Save())
		}
	}
	before := l.Book.Version()
	err := decodeErr
	if err == nil {
		err = l.Book.Apply(e)
	}
	if err != nil {
		l.rejected.Add(1)
		l.Logger.Warn("record rejected", "market", l.Market.String(), "error", err)
	}
	epoch := e.Epoch
	if epoch == "" {
		epoch = l.Book.Epoch()
	}
	switch {
	case decodeErr != nil:
		l.Writer.Append(line, at, epoch, 0, 0, false)
	case e.Kind == book.KindDelta:
		l.Writer.Append(line, at, epoch, e.U, e.UEnd, true)
	case e.Kind == book.KindSnapshot:
		l.Writer.Append(line, at, epoch, e.LastUpdateID, e.LastUpdateID, true)
	default:
		l.Writer.Append(line, at, epoch, 0, 0, false)
	}
	if l.Book.Version() != before {
		l.publish()
	}
}

func (l *Loop) publish() {
	data, err := json.Marshal(l.Book.State())
	if err == nil {
		err = l.Publish(l.Subject, data)
	}
	if err != nil {
		l.Logger.Warn("book state not published", "market", l.Market.String(), "error", err)
		return
	}
	l.published.Add(1)
}

// sampleThrough emits the sample of every whole second up to limitMS.
func (l *Loop) sampleThrough(limitMS int64) {
	for l.nextSample <= limitMS {
		t := l.nextSample
		l.nextSample += 1000
		if l.Offer == nil {
			continue
		}
		ready, _ := l.Book.Readiness(t)
		var st book.State
		if ready {
			st = l.Book.State()
		}
		l.Offer(marketmetrics.NewSample(l.Market.Exchange, l.Market.Instrument, t, ready, st))
	}
}
