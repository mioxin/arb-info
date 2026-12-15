package archive

import (
	"encoding/json"
	"fmt"

	"github.com/mioxin/arb-info/internal/book"
)

// Reducer is one venue's order-book reducer as the market loop and replay
// see it. Decode parses a recorded line without touching state, so the
// loop can sample and rotate on the book before the record; Apply then
// feeds the decoded record. Both paths share these two calls, so live and
// replay make the same decision for every archived line.
type Reducer interface {
	Decode(line []byte) (Record, error)
	Apply(rec Record) error
	State() book.State
	Readiness(nowMS int64) (bool, string)
	// Version changes whenever State would; it is cheaper than State.
	Version() int64
	// Epoch is the current connection generation.
	Epoch() string
	// Save returns a deep copy of the complete reducer state.
	Save() Saved
}

// Record is one decoded line. Event is the venue's own decoded value and
// is only meaningful to the Reducer that produced it.
type Record struct {
	AtMS  int64
	Epoch string
	// HasSeq reports a native sequence span for the manifest ranges.
	HasSeq   bool
	FirstSeq uint64
	LastSeq  uint64
	Event    any
}

// Saved is a reducer checkpoint envelope: its format, the venue's own saved
// state (book.Saved, bybit.Saved, ...) and the summary for the manifest.
// Value is marshalled into the segment header later, by the uploader
// goroutine, so it must be a deep copy that nothing mutates afterwards.
type Saved struct {
	Format string
	Value  any
	Info   CheckpointInfo
}

// Format restores a reducer of one archive format from its checkpoint.
type Format struct {
	Name    string
	Restore func(checkpoint json.RawMessage) (Reducer, error)
}

// Formats is the registry replay resolves segment formats against.
type Formats map[string]Format

// NewFormats builds a registry; a repeated name is a programming error.
func NewFormats(fs ...Format) Formats {
	reg := Formats{}
	for _, f := range fs {
		if _, dup := reg[f.Name]; dup || f.Name == "" || f.Restore == nil {
			panic(fmt.Sprintf("archive: format %q repeated or incomplete", f.Name))
		}
		reg[f.Name] = f
	}
	return reg
}

func (fs Formats) restore(name string, checkpoint json.RawMessage) (Reducer, error) {
	f, ok := fs[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", errFormat, name)
	}
	r, err := f.Restore(checkpoint)
	if err != nil {
		return nil, fmt.Errorf("%w: checkpoint: %v", errCorrupt, err)
	}
	return r, nil
}

// BinanceDepth is the binance-depth-v1 format over internal/book.
var BinanceDepth = Format{
	Name: FormatBinanceDepth,
	Restore: func(raw json.RawMessage) (Reducer, error) {
		var s book.Saved
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		b, err := book.Restore(s)
		if err != nil {
			return nil, err
		}
		return NewBinanceReducer(b), nil
	},
}

// NewBinanceReducer adapts a Binance-style book to the Reducer seam.
func NewBinanceReducer(b *book.Book) Reducer { return binanceReducer{b} }

type binanceReducer struct{ b *book.Book }

func (r binanceReducer) Decode(line []byte) (Record, error) {
	var e book.Event
	if err := json.Unmarshal(line, &e); err != nil {
		return Record{}, err
	}
	rec := Record{AtMS: e.ReceivedAtMS, Epoch: e.Epoch, Event: e}
	switch e.Kind {
	case book.KindDelta:
		rec.HasSeq, rec.FirstSeq, rec.LastSeq = true, e.U, e.UEnd
	case book.KindSnapshot:
		rec.HasSeq, rec.FirstSeq, rec.LastSeq = true, e.LastUpdateID, e.LastUpdateID
	}
	return rec, nil
}

func (r binanceReducer) Apply(rec Record) error {
	e, ok := rec.Event.(book.Event)
	if !ok {
		return fmt.Errorf("archive: %T is not a binance-depth-v1 event", rec.Event)
	}
	return r.b.Apply(e)
}

func (r binanceReducer) State() book.State                    { return r.b.State() }
func (r binanceReducer) Readiness(nowMS int64) (bool, string) { return r.b.Readiness(nowMS) }
func (r binanceReducer) Version() int64                       { return r.b.Version() }
func (r binanceReducer) Epoch() string                        { return r.b.Epoch() }

func (r binanceReducer) Save() Saved {
	s := r.b.Save()
	quality := book.QualityInvalid
	if s.InvalidCause == "" && s.Ready {
		quality = book.QualityReady
	}
	return Saved{
		Format: FormatBinanceDepth,
		Value:  s,
		Info:   CheckpointInfo{Epoch: s.Config.Epoch, BookVersion: s.BookVersion, Quality: quality},
	}
}
