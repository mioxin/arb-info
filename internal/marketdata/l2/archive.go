package l2

import (
	"encoding/json"
	"fmt"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
)

// NativeBook exposes the typed event and checkpoint of a venue book.
type NativeBook[E, S any] interface {
	State() book.State
	Readiness(int64) (bool, string)
	Version() int64
	Epoch() string
	Apply(E) error
	Save() S
}

type reducer[E, S any] struct {
	NativeBook[E, S]
	core          *Book
	venue, format string
	decode        func([]byte) (E, error)
	metadata      func(E) (Control, uint64)
}

func NewReducer[E, S any](b NativeBook[E, S], core *Book, venue, format string, decode func([]byte) (E, error), metadata func(E) (Control, uint64)) archive.Reducer {
	return reducer[E, S]{b, core, venue, format, decode, metadata}
}

func (r reducer[E, S]) Decode(raw []byte) (archive.Record, error) {
	e, err := r.decode(raw)
	if err != nil {
		return archive.Record{}, err
	}
	c, seq := r.metadata(e)
	rec := archive.Record{Event: e, Epoch: c.Epoch, AtMS: c.ReceivedAtMS}
	if c.Kind == KindSnapshot || c.Kind == KindUpdate {
		rec.HasSeq, rec.FirstSeq, rec.LastSeq = true, seq, seq
	}
	return rec, nil
}

func (r reducer[E, S]) Apply(rec archive.Record) error {
	e, ok := rec.Event.(E)
	if !ok {
		return fmt.Errorf("%s: %T is not a %s event", r.venue, rec.Event, r.format)
	}
	return r.NativeBook.Apply(e)
}

func (r reducer[E, S]) Save() archive.Saved {
	quality := book.QualityInvalid
	if r.core.Eligible() {
		quality = book.QualityReady
	}
	return archive.Saved{Format: r.format, Value: r.NativeBook.Save(), Info: archive.CheckpointInfo{Epoch: r.Epoch(), BookVersion: r.Version(), Quality: quality}}
}

func ArchiveFormat[S, B any](name string, restore func(S) (B, error), adapt func(B) archive.Reducer) archive.Format {
	return archive.Format{Name: name, Restore: func(raw json.RawMessage) (archive.Reducer, error) {
		var s S
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		b, err := restore(s)
		if err != nil {
			return nil, err
		}
		return adapt(b), nil
	}}
}
