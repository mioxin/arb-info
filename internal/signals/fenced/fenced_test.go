package fenced

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mioxin/arb-info/internal/signals"
)

// fakeDB opens fakeTx transactions and remembers how the last one ended.
type fakeDB struct {
	beginErr, commitErr error
	tx                  *fakeTx
}

func (db *fakeDB) Begin(context.Context) (pgx.Tx, error) {
	if db.beginErr != nil {
		return nil, db.beginErr
	}
	db.tx = &fakeTx{commitErr: db.commitErr}
	return db.tx, nil
}

// fakeTx implements the transaction control pgx.BeginFunc uses; any other
// method panics through the nil embedded interface.
type fakeTx struct {
	pgx.Tx
	commitErr                     error
	committed, rolledBack, closed bool
}

// Commit closes the transaction, like pgx, whether or not it succeeds.
func (tx *fakeTx) Commit(context.Context) error {
	tx.closed = true
	if tx.commitErr != nil {
		return tx.commitErr
	}
	tx.committed = true
	return nil
}

func (tx *fakeTx) Rollback(context.Context) error {
	if tx.closed {
		return pgx.ErrTxClosed
	}
	tx.rolledBack = true
	return nil
}

// fakeStore records every Store and Callbacks call in order.
type fakeStore struct {
	offset    int64
	hasOffset bool
	stored    int64
	failOn    string
	failWith  error
	calls     []string
	msgs      []Message
}

func (s *fakeStore) record(call string) error {
	s.calls = append(s.calls, call)
	if s.failOn != "" && call == s.failOn {
		return s.failWith
	}
	return nil
}

func (s *fakeStore) LockOffset(context.Context) (int64, bool, error) {
	return s.offset, s.hasOffset, s.record("lock")
}

func (s *fakeStore) SaveOffset(_ context.Context, seq int64) error {
	return s.record(fmt.Sprintf("save %d", seq))
}

func (s *fakeStore) RecordGap(_ context.Context, from, to, lost int64) error {
	return s.record(fmt.Sprintf("gap %d-%d lost %d", from, to, lost))
}

func (s *fakeStore) StoredEpoch(_ context.Context, p string) (int64, error) {
	return s.stored, s.record("epoch " + p)
}

func (s *fakeStore) RaiseEpoch(_ context.Context, p string, epoch int64) error {
	return s.record(fmt.Sprintf("raise %s %d", p, epoch))
}

func (s *fakeStore) RecordFenced(_ context.Context, p string, seq int64) error {
	return s.record(fmt.Sprintf("fenced %s %d", p, seq))
}

func (s *fakeStore) Apply(_ context.Context, m Message) error {
	s.msgs = append(s.msgs, m)
	return s.record("apply")
}

func (s *fakeStore) CloseOlder(_ context.Context, m Message) error {
	s.msgs = append(s.msgs, m)
	return s.record("close")
}

func mutation(epoch string) signals.Event {
	return signals.Event{Type: signals.TypeUpsert, Epoch: epoch, EpisodeID: epoch + ".p.x", Revision: 1}
}

func marker(partition, epoch string) signals.Event {
	return signals.Event{Type: signals.TypeEpoch, Epoch: epoch,
		Marker: &signals.Marker{Type: signals.TypeEpoch, Partition: partition, Epoch: epoch, AtMS: 1000}}
}

func at(eventType string, seq uint64) signals.Delivery {
	return signals.Delivery{Subject: eventType + ".p", StreamSeq: seq}
}

// TestTx covers every row of the stage 8 fence rule
// (docs/decisions/partitions.md) together with the stream position rules.
func TestTx(t *testing.T) {
	tests := []struct {
		name      string
		store     fakeStore
		ev        signals.Event
		d         signals.Delivery
		want      []string
		refresh   bool
		epochSeen int64
		// wantLog is the one log message the row writes; none when empty.
		wantLog string
	}{
		{
			name:  "first message of the consumer",
			store: fakeStore{stored: 2},
			ev:    mutation("2"), d: at(signals.TypeUpsert, 1),
			want: []string{"lock", "save 1", "epoch p", "apply"}, epochSeen: 2,
		},
		{
			name:  "no stored epoch drops a mutation and asks for a refresh",
			store: fakeStore{offset: 4, hasOffset: true},
			ev:    mutation("1"), d: at(signals.TypeUpsert, 5),
			want: []string{"lock", "save 5", "epoch p", "fenced p 5"}, refresh: true,
			wantLog: "test dropped a mutation above the stored epoch; requesting engine refresh",
		},
		{
			name:  "no stored epoch drops a legacy mutation without a refresh",
			store: fakeStore{offset: 4, hasOffset: true},
			ev:    mutation("0a1b"), d: at(signals.TypeUpsert, 5),
			want: []string{"lock", "save 5", "epoch p", "fenced p 5"},
		},
		{
			name:  "no stored epoch: a marker raises",
			store: fakeStore{offset: 4, hasOffset: true},
			ev:    marker("p", "3"), d: at(signals.TypeEpoch, 5),
			want: []string{"lock", "save 5", "epoch p", "raise p 3", "close"}, epochSeen: 3,
		},
		{
			name:  "raise: a marker of a higher epoch",
			store: fakeStore{offset: 4, hasOffset: true, stored: 2},
			ev:    marker("p", "3"), d: at(signals.TypeEpoch, 5),
			want: []string{"lock", "save 5", "epoch p", "raise p 3", "close"}, epochSeen: 3,
		},
		{
			name:  "raise: a marker of the stored epoch is re-asserted",
			store: fakeStore{offset: 4, hasOffset: true, stored: 3},
			ev:    marker("p", "3"), d: at(signals.TypeEpoch, 5),
			want: []string{"lock", "save 5", "epoch p", "raise p 3", "close"}, epochSeen: 3,
		},
		{
			name:  "lower: a marker below the stored epoch is dropped",
			store: fakeStore{offset: 4, hasOffset: true, stored: 3},
			ev:    marker("p", "2"), d: at(signals.TypeEpoch, 5),
			want: []string{"lock", "save 5", "epoch p", "fenced p 5"},
		},
		{
			name:  "apply: a mutation of the stored epoch",
			store: fakeStore{offset: 4, hasOffset: true, stored: 3},
			ev:    mutation("3"), d: at(signals.TypeUpsert, 5),
			want: []string{"lock", "save 5", "epoch p", "apply"}, epochSeen: 3,
		},
		{
			name:  "lower: a mutation below the stored epoch is dropped",
			store: fakeStore{offset: 4, hasOffset: true, stored: 3},
			ev:    mutation("2"), d: at(signals.TypeWithdraw, 5),
			want: []string{"lock", "save 5", "epoch p", "fenced p 5"},
		},
		{
			name:  "higher: a mutation above the stored epoch is dropped with a refresh",
			store: fakeStore{offset: 4, hasOffset: true, stored: 3},
			ev:    mutation("4"), d: at(signals.TypeUpsert, 5),
			want: []string{"lock", "save 5", "epoch p", "fenced p 5"}, refresh: true,
			wantLog: "test dropped a mutation above the stored epoch; requesting engine refresh",
		},
		{
			name:  "duplicate: the committed sequence again is skipped",
			store: fakeStore{offset: 5, hasOffset: true, stored: 3},
			ev:    mutation("4"), d: at(signals.TypeUpsert, 5),
			want: []string{"lock"},
		},
		{
			name:  "gap: the skipped range is recorded and the message applied",
			store: fakeStore{offset: 4, hasOffset: true, stored: 3},
			ev:    mutation("3"), d: at(signals.TypeUpsert, 8),
			want: []string{"lock", "gap 5-7 lost 3", "save 8", "epoch p", "apply"}, refresh: true, epochSeen: 3,
			wantLog: "test stream gap; requesting engine refresh",
		},
		{
			name:  "recreated stream: a lower sequence resets the position and applies",
			store: fakeStore{offset: 40, hasOffset: true, stored: 3},
			ev:    mutation("3"), d: at(signals.TypeUpsert, 2),
			want: []string{"lock", "save 2", "epoch p", "apply"}, epochSeen: 3,
			wantLog: "test stream sequence went back; stream was recreated",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := tt.store
			db := &fakeDB{}
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			c, err := New("test", db, func(pgx.Tx) (Store, Callbacks) { return &store, &store }, logger)
			if err != nil {
				t.Fatal(err)
			}
			refresh, err := c.Tx(context.Background(), tt.ev, tt.d)
			if err != nil {
				t.Fatalf("Tx: %v", err)
			}
			if got := logs.String(); (tt.wantLog == "") != (got == "") || !strings.Contains(got, tt.wantLog) {
				t.Errorf("log %q, want the message %q", got, tt.wantLog)
			}
			if refresh != tt.refresh {
				t.Errorf("refresh = %v, want %v", refresh, tt.refresh)
			}
			if !slices.Equal(store.calls, tt.want) {
				t.Errorf("calls = %q, want %q", store.calls, tt.want)
			}
			if !db.tx.committed || db.tx.rolledBack {
				t.Errorf("committed = %v, rolled back = %v", db.tx.committed, db.tx.rolledBack)
			}
			for _, m := range store.msgs {
				if m.Partition != "p" || m.Epoch != tt.epochSeen || m.Delivery != tt.d || m.Event.Epoch != tt.ev.Epoch {
					t.Errorf("callback message %+v", m)
				}
			}
		})
	}
}

func TestTxErrors(t *testing.T) {
	transient := errors.New("connection reset")
	unique := &pgconn.PgError{Code: "23505"}
	tests := []struct {
		name      string
		store     fakeStore
		beginErr  error
		commitErr error
		ev        signals.Event
		d         signals.Delivery
		permanent bool
		wantErr   error
		began     bool
	}{
		{
			name: "not a lifecycle subject", ev: mutation("3"),
			d: signals.Delivery{Subject: "other", StreamSeq: 1}, permanent: true,
		},
		{
			name: "marker of another partition", ev: marker("q", "3"),
			d: at(signals.TypeEpoch, 1), permanent: true,
		},
		{
			name: "begin fails", beginErr: transient, ev: mutation("3"),
			d: at(signals.TypeUpsert, 1), wantErr: transient,
		},
		{
			name:  "transient store error rolls back and drops the refresh",
			store: fakeStore{offset: 1, hasOffset: true, stored: 3, failOn: "apply", failWith: transient},
			ev:    mutation("3"), d: at(signals.TypeUpsert, 5), wantErr: transient, began: true,
		},
		{
			name:  "integrity violation is permanent",
			store: fakeStore{offset: 1, hasOffset: true, stored: 3, failOn: "close", failWith: unique},
			ev:    marker("p", "3"), d: at(signals.TypeEpoch, 2), permanent: true, wantErr: unique, began: true,
		},
		{
			name:  "fenced count error",
			store: fakeStore{stored: 3, failOn: "fenced p 2", failWith: transient},
			ev:    mutation("4"), d: at(signals.TypeUpsert, 2), wantErr: transient, began: true,
		},
		{
			name:      "failed commit drops the refresh of a gap",
			store:     fakeStore{offset: 1, hasOffset: true, stored: 3},
			commitErr: transient,
			ev:        mutation("3"), d: at(signals.TypeUpsert, 5), wantErr: transient, began: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := tt.store
			db := &fakeDB{beginErr: tt.beginErr, commitErr: tt.commitErr}
			c, err := New("test", db, func(pgx.Tx) (Store, Callbacks) { return &store, &store }, nil)
			if err != nil {
				t.Fatal(err)
			}
			refresh, err := c.Tx(context.Background(), tt.ev, tt.d)
			if err == nil || refresh {
				t.Fatalf("Tx = %v, %v; want an error and no refresh", refresh, err)
			}
			if got := errors.Is(err, signals.ErrPermanent); got != tt.permanent {
				t.Errorf("permanent = %v (%v), want %v", got, err, tt.permanent)
			}
			if tt.wantErr != nil && !tt.permanent && !errors.Is(err, tt.wantErr) {
				t.Errorf("error %v, want %v", err, tt.wantErr)
			}
			if (db.tx != nil) != tt.began {
				t.Fatalf("transaction opened = %v, want %v", db.tx != nil, tt.began)
			}
			// A failed commit already ended the transaction; every other
			// error rolls it back.
			if db.tx != nil && (db.tx.committed || db.tx.rolledBack == (tt.commitErr != nil)) {
				t.Errorf("committed = %v, rolled back = %v", db.tx.committed, db.tx.rolledBack)
			}
		})
	}
}

func TestClassify(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		permanent bool
	}{
		{"data exception", &pgconn.PgError{Code: "22003"}, true},
		{"integrity violation", fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "23505"}), true},
		{"serialization failure", &pgconn.PgError{Code: "40001"}, false},
		{"short code", &pgconn.PgError{Code: "2"}, false},
		{"empty code", &pgconn.PgError{}, false},
		{"not a database error", errors.New("boom"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := errors.Is(classify(tt.err), signals.ErrPermanent); got != tt.permanent {
				t.Errorf("permanent = %v, want %v", got, tt.permanent)
			}
		})
	}
}

func TestNewValidates(t *testing.T) {
	factory := func(pgx.Tx) (Store, Callbacks) { return nil, nil }
	for name, build := range map[string]func() (*Consumer, error){
		"no name":    func() (*Consumer, error) { return New("", &fakeDB{}, factory, nil) },
		"no db":      func() (*Consumer, error) { return New("x", nil, factory, nil) },
		"no factory": func() (*Consumer, error) { return New("x", &fakeDB{}, nil, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := build(); err == nil {
				t.Fatal("New accepted an incomplete consumer")
			}
		})
	}
}
