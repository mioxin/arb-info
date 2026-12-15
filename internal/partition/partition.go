// Package partition is the static calculation-partition ownership store
// (docs/decisions/partitions.md). Each partition token, and the reserved
// consumer role, is a row in PostgreSQL owned by a configured engine
// instance and served by at most one process session at a time, under an
// epoch that only increases. All epoch arithmetic and time comparisons run
// in SQL on the PostgreSQL clock.
package partition

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/partition/partitiondb"
)

// Consumers is the reserved row of the single history/projection consumer
// host. No asset may map to this partition token.
const Consumers = "__consumers__"

// HandoverFreshness is how recently the target instance must have polled
// for a handover to proceed without force.
const HandoverFreshness = 5 * time.Second

var (
	// ErrWrongOwner: the partition does not exist or is not owned by the
	// instance the operator named.
	ErrWrongOwner = errors.New("partition: not owned by the given instance")
	// ErrTargetSilent: the handover target has no recent heartbeat, so the
	// partition would stay unserved.
	ErrTargetSilent = errors.New("partition: target instance has no recent heartbeat (use -force to hand over anyway)")
	// ErrBadHandover: an empty target, or a handover to the current owner
	// (use bump to raise an epoch).
	ErrBadHandover = errors.New("partition: handover needs a different, non-empty target")
	// ErrUnknownPartition: no row for the partition.
	ErrUnknownPartition = errors.New("partition: unknown partition")
)

// NewSession returns a random 128-bit process session id.
func NewSession() (string, error) {
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		return "", fmt.Errorf("partition: session id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// Assignment is one stored row.
type Assignment struct {
	Partition string
	Owner     string
	Session   string // "" while no process serves the row
	Epoch     int64
	UpdatedAt time.Time
}

// Held is one row configured for an instance, as a poll reads it.
type Held struct {
	Partition string
	Session   string
	Epoch     int64
}

// Claim is a successful claim or adoption.
type Claim struct {
	Epoch int64
	// PreviousSession is the oldest foreign session not yet proven stopped:
	// the one a claim replaced, or one a handover or bump displaced, kept
	// across takers that left before proving it ("" when none, or when it
	// is this session). A consumer-role takeover waits until that session
	// reported it stopped, then calls ClearDisplaced.
	PreviousSession string
	// At is the database time of the claim, comparable with SessionState.
	At time.Time
}

// SessionState is the last heartbeat of a session.
type SessionState struct {
	LastPoll time.Time
	// Pulling reports whether its consumers pulled when it was written.
	Pulling bool
	Age     time.Duration
}

// Diff is a difference between the partitions file and the stored rows.
// File is "" for a row the file no longer names; owners differ otherwise.
type Diff struct {
	Partition string `json:"partition"`
	File      string `json:"file_owner"`
	Stored    string `json:"stored_owner"`
}

// Store reads and changes ownership rows.
type Store struct {
	pool *pgxpool.Pool
	q    *partitiondb.Queries
}

// NewStore wraps a pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, q: partitiondb.New(pool)}
}

// Seed creates the rows the file names and does not have yet, then reports
// every difference between the file and the stored owners. A changed owner
// is moved only by a handover.
func (s *Store) Seed(ctx context.Context, owners map[string]string) ([]Diff, error) {
	for p, owner := range owners {
		if _, err := s.q.SeedAssignment(ctx, partitiondb.SeedAssignmentParams{Partition: p, Owner: owner}); err != nil {
			return nil, fmt.Errorf("partition: seed %s: %w", p, err)
		}
	}
	rows, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	var diffs []Diff
	for _, r := range rows {
		if want := owners[r.Partition]; want != r.Owner {
			diffs = append(diffs, Diff{Partition: r.Partition, File: want, Stored: r.Owner})
		}
	}
	return diffs, nil
}

// List returns every row, ordered by partition.
func (s *Store) List(ctx context.Context) ([]Assignment, error) {
	rows, err := s.q.ListAssignments(ctx)
	if err != nil {
		return nil, fmt.Errorf("partition: list: %w", err)
	}
	out := make([]Assignment, len(rows))
	for i, r := range rows {
		out[i] = Assignment{Partition: r.Partition, Owner: r.Owner, Session: r.Session.String, Epoch: r.Epoch, UpdatedAt: r.UpdatedAt.Time}
	}
	return out, nil
}

// Claim takes a row owned by instance for session at process start, also
// from an older process of the same name. ok is false when the row is not
// owned by instance. The engine records its Heartbeat before its first
// claim, so its own session is never mistaken for a silent one, and a
// session's state always exists while it serves a row.
func (s *Store) Claim(ctx context.Context, partition, instance, session string) (c Claim, ok bool, err error) {
	r, err := s.q.ClaimAssignment(ctx, partitiondb.ClaimAssignmentParams{Partition: partition, Owner: instance, Session: session})
	if errors.Is(err, pgx.ErrNoRows) {
		return Claim{}, false, nil
	}
	if err != nil {
		return Claim{}, false, fmt.Errorf("partition: claim %s: %w", partition, err)
	}
	return Claim{Epoch: r.Epoch, PreviousSession: r.PreviousSession, At: r.ClaimedAt.Time}, true, nil
}

// Adopt takes a row owned by instance that no session serves. ok is false
// when the row is held by a session, or not owned by instance.
func (s *Store) Adopt(ctx context.Context, partition, instance, session string) (c Claim, ok bool, err error) {
	r, err := s.q.AdoptAssignment(ctx, partitiondb.AdoptAssignmentParams{Partition: partition, Owner: instance, Session: session})
	if errors.Is(err, pgx.ErrNoRows) {
		return Claim{}, false, nil
	}
	if err != nil {
		return Claim{}, false, fmt.Errorf("partition: adopt %s: %w", partition, err)
	}
	return Claim{Epoch: r.Epoch, PreviousSession: r.PreviousSession, At: r.ClaimedAt.Time}, true, nil
}

// Owned returns the rows configured for instance.
func (s *Store) Owned(ctx context.Context, instance string) ([]Held, error) {
	rows, err := s.q.InstanceAssignments(ctx, instance)
	if err != nil {
		return nil, fmt.Errorf("partition: rows of %s: %w", instance, err)
	}
	out := make([]Held, len(rows))
	for i, r := range rows {
		out[i] = Held{Partition: r.Partition, Session: r.Session.String, Epoch: r.Epoch}
	}
	return out, nil
}

// Confirm reports whether session still serves partition for instance at
// epoch: the synchronous check before every epoch marker.
func (s *Store) Confirm(ctx context.Context, partition, instance, session string, epoch int64) (bool, error) {
	ok, err := s.q.ConfirmOwnership(ctx, partitiondb.ConfirmOwnershipParams{Partition: partition, Owner: instance, Session: session, Epoch: epoch})
	if err != nil {
		return false, fmt.Errorf("partition: confirm %s: %w", partition, err)
	}
	return ok, nil
}

// Heartbeat records a successful poll of session and whether its consumers
// pull after the poll applied its serve rule.
func (s *Store) Heartbeat(ctx context.Context, session, instance string, pulling bool) error {
	if err := s.q.Heartbeat(ctx, partitiondb.HeartbeatParams{Session: session, Instance: instance, Pulling: pulling}); err != nil {
		return fmt.Errorf("partition: heartbeat: %w", err)
	}
	return nil
}

// Release frees every row session serves; rows a newer process took over
// are left alone. It returns how many rows were freed.
func (s *Store) Release(ctx context.Context, session string) (int64, error) {
	n, err := s.q.ReleaseSession(ctx, session)
	if err != nil {
		return 0, fmt.Errorf("partition: release: %w", err)
	}
	return n, nil
}

// ClearDisplaced forgets the displaced session of a row session holds, once
// session proved it stopped. A failure only makes a later taker wait for a
// session that already stopped.
func (s *Store) ClearDisplaced(ctx context.Context, partition, session string) error {
	if err := s.q.ClearDisplaced(ctx, partitiondb.ClearDisplacedParams{Partition: partition, Session: session}); err != nil {
		return fmt.Errorf("partition: clear displaced session of %s: %w", partition, err)
	}
	return nil
}

// SessionState returns the last heartbeat of session. ok is false when
// there is none: a session heartbeats before it claims anything, so a
// session that held a row has a heartbeat until it was pruned after a day
// of silence.
func (s *Store) SessionState(ctx context.Context, session string) (st SessionState, ok bool, err error) {
	r, err := s.q.SessionState(ctx, session)
	if errors.Is(err, pgx.ErrNoRows) {
		return SessionState{}, false, nil
	}
	if err != nil {
		return SessionState{}, false, fmt.Errorf("partition: session state: %w", err)
	}
	return SessionState{LastPoll: r.LastPollAt.Time, Pulling: r.Pulling, Age: time.Duration(r.AgeMs) * time.Millisecond}, true, nil
}

// Handover moves partition from one instance to another in one
// transaction with its audit row, under a new epoch and with no serving
// session. Without force it refuses a target that has not polled within
// HandoverFreshness.
func (s *Store) Handover(ctx context.Context, partition, from, to string, force bool) (int64, error) {
	if to == "" || to == from {
		return 0, ErrBadHandover
	}
	if !force {
		ms, err := s.q.InstanceHeartbeatAgeMS(ctx, to)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return 0, fmt.Errorf("%w: %s never polled", ErrTargetSilent, to)
		case err != nil:
			return 0, fmt.Errorf("partition: target heartbeat: %w", err)
		case time.Duration(ms)*time.Millisecond > HandoverFreshness:
			return 0, fmt.Errorf("%w: %s last polled %d ms ago", ErrTargetSilent, to, ms)
		}
	}
	var epoch int64
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		var err error
		epoch, err = q.HandOver(ctx, partitiondb.HandOverParams{Partition: partition, FromOwner: from, ToOwner: to})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrWrongOwner
		}
		if err != nil {
			return err
		}
		return q.RecordHandover(ctx, partitiondb.RecordHandoverParams{
			Partition: partition, Action: "handover", FromOwner: from, ToOwner: to, Epoch: epoch, Forced: force,
		})
	})
	if err != nil && !errors.Is(err, ErrWrongOwner) {
		err = fmt.Errorf("partition: handover %s: %w", partition, err)
	}
	return epoch, err
}

// Bump raises a partition's epoch and frees its session, so the owner
// re-adopts it above a stuck fence.
func (s *Store) Bump(ctx context.Context, partition string) (int64, error) {
	var epoch int64
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		r, err := q.Bump(ctx, partition)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownPartition
		}
		if err != nil {
			return err
		}
		epoch = r.Epoch
		return q.RecordHandover(ctx, partitiondb.RecordHandoverParams{
			Partition: partition, Action: "bump", FromOwner: r.Owner, ToOwner: r.Owner, Epoch: epoch,
		})
	})
	if err != nil && !errors.Is(err, ErrUnknownPartition) {
		err = fmt.Errorf("partition: bump %s: %w", partition, err)
	}
	return epoch, err
}

// PruneSessions deletes heartbeats silent for more than a day.
func (s *Store) PruneSessions(ctx context.Context) (int64, error) {
	n, err := s.q.PruneSessions(ctx)
	if err != nil {
		return 0, fmt.Errorf("partition: prune sessions: %w", err)
	}
	return n, nil
}
