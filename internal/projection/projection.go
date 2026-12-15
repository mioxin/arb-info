// Package projection maintains the current-signal view that API replicas
// serve. A Store commits each lifecycle mutation atomically together with
// a revision fence, the per-view cursor and an ordered change-log entry; the
// log entry is the notification, so nothing is announced before its state
// is committed. A Mirror loads a consistent snapshot of a Store and follows
// its log, resynchronizing from a fresh snapshot whenever continuity breaks.
package projection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/pricing"
	"github.com/mioxin/arb-info/internal/signals"
)

// Item is one active signal with the view it belongs to.
type Item struct {
	View        string
	ExpiresAtMS int64
	Signal      json.RawMessage
}

// State is a consistent snapshot of a store.
type State struct {
	Epoch   string
	Gseq    int64
	Cursors map[string]int64
	Active  map[string]Item
}

// Entry is one committed change in log order. Gseq numbers entries
// globally within the epoch; Cursor numbers them within the view.
type Entry struct {
	Gseq    int64
	Epoch   string
	View    string
	Cursor  int64
	Episode string
	Item    *Item // set for an upsert, nil for a withdrawal
	Change  json.RawMessage
}

// Mutation is one lifecycle event prepared for a store.
type Mutation struct {
	// StreamSeq is the JetStream stream sequence; zero disables the
	// redelivery and continuity check (in-process stores).
	StreamSeq uint64
	// Partition and Epoch feed the epoch fence (signals.FenceEpoch): a
	// mutation is applied only under exactly its partition's stored epoch.
	// An empty Partition disables the fence; only the in-process Memory
	// store fed by FromEngine accepts that, the Redis store refuses it.
	Partition   string
	Epoch       int64
	EpisodeID   string
	Revision    int64
	Withdraw    bool
	View        string
	ExpiresAtMS int64
	Signal      json.RawMessage // upsert only
	Change      json.RawMessage // the full published mutation
}

// EpochMarker is an ownership-epoch marker prepared for a store.
type EpochMarker struct {
	// StreamSeq is the JetStream stream sequence, as for a Mutation.
	StreamSeq uint64
	Partition string
	Epoch     int64
	// AtMS is the marker's time: older episodes are withdrawn at it, and
	// those that expired before it stay untouched.
	AtMS int64
}

// Outcome is the effect of one Apply or Raise.
type Outcome int

// Apply and Raise outcomes.
const (
	// Applied committed a change and its log entry.
	Applied Outcome = iota + 1
	// Duplicate means the stream sequence was already applied.
	Duplicate
	// Fenced means the episode already holds this or a newer revision.
	Fenced
	// Inactive means a withdrawal arrived for an episode that is not active;
	// only the fence moved.
	Inactive
	// EpochFenced means the epoch fence dropped the message: a mutation
	// outside its partition's stored epoch, or a marker below it. Only the
	// stream position moved.
	EpochFenced
	// Raised means a marker stored its partition's epoch and withdrew the
	// older, unexpired active episodes of the partition.
	Raised
)

// Result reports an Apply or a Raise.
type Result struct {
	Outcome Outcome
	// StreamGap reports that the stream sequence skipped messages since the
	// last applied one: the replay window was lost.
	StreamGap bool
	// Closed counts the episodes a Raise withdrew.
	Closed int
	// Retries counts the Raise attempts the store repeated because the
	// active set changed between reading and applying (Redis only).
	Retries int
}

// ErrNoEpoch reports a store without an epoch: it was never initialized
// or lost its data. The writer creates a new epoch and requests a refresh.
var ErrNoEpoch = errors.New("projection: store has no epoch")

// Source is what a Mirror reads.
type Source interface {
	Snapshot(ctx context.Context) (State, error)
	// Head returns the current epoch and global sequence cheaply.
	Head(ctx context.Context) (epoch string, gseq int64, err error)
	// Tail returns entries after gseq, waiting up to block for the first.
	Tail(ctx context.Context, afterGseq int64, block time.Duration) ([]Entry, error)
}

// ViewKey is the projection view of a preset and a budget size. The size
// is canonicalized so "100" and "100.0" name the same view.
func ViewKey(preset, size string) (string, error) {
	canon, err := pricing.CanonicalPositive(size)
	if err != nil {
		return "", fmt.Errorf("projection: view size: %w", err)
	}
	if preset == "" {
		return "", errors.New("projection: view preset is empty")
	}
	return preset + "|" + canon, nil
}

// Prepare converts a decoded lifecycle mutation into a store mutation. The
// caller sets the Partition the epoch fence applies to.
func Prepare(ev signals.Event, streamSeq uint64) (Mutation, error) {
	if ev.Upsert == nil && ev.Withdrawal == nil {
		return Mutation{}, fmt.Errorf("projection: %s is not a mutation", ev.Type)
	}
	m := Mutation{
		StreamSeq: streamSeq, Epoch: signals.ParseEpoch(ev.Epoch),
		EpisodeID: ev.EpisodeID, Revision: ev.Revision, Change: ev.Raw,
	}
	if ev.Withdrawal != nil {
		m.Withdraw = true
		m.ExpiresAtMS = ev.Withdrawal.ExpiresAtMS
		return m, nil
	}
	s := ev.Upsert.Signal
	view, err := ViewKey(s.PresetVersion, s.RequestedQuote)
	if err != nil {
		return Mutation{}, err
	}
	var raw struct {
		Signal json.RawMessage `json:"signal"`
	}
	if err := json.Unmarshal(ev.Raw, &raw); err != nil || len(raw.Signal) == 0 {
		return Mutation{}, fmt.Errorf("projection: upsert without signal payload: %v", err)
	}
	m.View, m.ExpiresAtMS, m.Signal = view, s.ExpiresAtMS, raw.Signal
	return m, nil
}

// FromEngine prepares an in-process engine mutation exactly as a consumer
// would see it after a JetStream round trip.
func FromEngine(m engine.Mutation) (Mutation, error) {
	data, _, _, _, err := signals.Encode(m)
	if err != nil {
		return Mutation{}, err
	}
	ev, err := signals.Decode(data)
	if err != nil {
		return Mutation{}, err
	}
	return Prepare(ev, 0)
}

// closes reports whether a marker's raise withdraws an active episode: the
// episode belongs to the marker's partition (the second dot-field of its
// ID, <epoch>.<partition>.<preset>.<size>-...) and was opened under an
// older epoch, earlier releases' hex epochs counting as 0. Whether it
// expired before the marker is checked by the caller.
func (mk EpochMarker) closes(episodeID string) bool {
	_, rest, ok := strings.Cut(episodeID, ".")
	partition, _, _ := strings.Cut(rest, ".")
	return ok && partition == mk.Partition && signals.EpisodeEpoch(episodeID) < mk.Epoch
}

// closeChange is the withdrawal a raise logs for one episode, built by the
// same function history uses for its event row.
func (mk EpochMarker) closeChange(episodeID string, revision, expiresAtMS int64) json.RawMessage {
	return signals.CloseWithdrawal(episodeID, revision, mk.AtMS, expiresAtMS, signals.FormatEpoch(mk.Epoch))
}
