package lifecycle

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/mioxin/arb-info/internal/partition"
)

// ownershipStore is the part of partition.Store the supervisor uses.
type ownershipStore interface {
	Heartbeat(ctx context.Context, session, instance string, pulling bool) error
	Owned(ctx context.Context, instance string) ([]partition.Held, error)
	Claim(ctx context.Context, partition, instance, session string) (partition.Claim, bool, error)
	Adopt(ctx context.Context, partition, instance, session string) (partition.Claim, bool, error)
	Confirm(ctx context.Context, partition, instance, session string, epoch int64) (bool, error)
	SessionState(ctx context.Context, session string) (partition.SessionState, bool, error)
	ClearDisplaced(ctx context.Context, partition, session string) error
	Release(ctx context.Context, session string) (int64, error)
	PruneSessions(ctx context.Context) (int64, error)
}

// servant runs what the supervisor grants. Every call comes from the
// supervisor goroutine.
type servant interface {
	// StartPartition publishes the partition's epoch marker and starts its
	// engines. The supervisor confirmed ownership right before the call.
	StartPartition(ctx context.Context, partition string, epoch int64) error
	// StopPartition stops the partition's engines at once.
	StopPartition(ctx context.Context, partition string)
	// RefreshPartition re-asserts the marker and republishes the active
	// signals of a started partition, after a confirmation.
	RefreshPartition(ctx context.Context, partition string, epoch int64) error
	// StartConsumers starts pulling under a lease that ends the pull by
	// itself unless renewed; false when the consumers could not be set up.
	StartConsumers(ctx context.Context, lease time.Duration) bool
	// RenewConsumers extends the lease; false when it already expired and
	// the pull ended.
	RenewConsumers(lease time.Duration) bool
	// ConsumersPulling reports whether the pull runs.
	ConsumersPulling() bool
	// StopConsumers stops the pull and returns once it ended; the
	// in-flight attempt is bounded by AttemptTimeout.
	StopConsumers()
}

// SupervisorConfig wires the supervisor.
type SupervisorConfig struct {
	Instance string
	Session  string
	Store    ownershipStore
	Servant  servant
	// Poll is the ownership poll interval (1 s).
	Poll time.Duration
	// Grace is OWNERSHIP_GRACE: after it without a successful poll the
	// process stops everything it serves (60 s).
	Grace time.Duration
	// AttemptTimeout is the consumers' per-attempt timeout (AckWait/3).
	AttemptTimeout time.Duration
	// QueryTimeout bounds every ownership query, the confirmation before a
	// marker included (1 s).
	QueryTimeout time.Duration
	Now          func() time.Time
	Logger       *slog.Logger
}

// served is one row this process holds.
type served struct {
	epoch   int64
	started bool
	// previous is the foreign session that may still serve a taken
	// consumer row, and claimedAt the database time of the claim.
	previous  string
	claimedAt time.Time
}

// Supervisor applies the ownership protocol of docs/decisions/partitions.md
// to the partitions and the consumer role of one instance.
type Supervisor struct {
	cfg     SupervisorConfig
	refresh chan struct{}

	// Owned by the supervisor goroutine.
	rows      map[string]*served
	beaten    bool // a heartbeat succeeded: claims may begin
	claimed   bool // one poll claimed every row
	lastOK    time.Time
	lastPrune time.Time

	mu     sync.Mutex
	status Status
}

// Status is the supervisor's state for readiness and GET /v1/partitions.
type Status struct {
	Instance      string       `json:"instance"`
	SessionPrefix string       `json:"session_prefix"`
	Ready         bool         `json:"ready"`
	Fenced        bool         `json:"fenced"`
	LastPollMS    int64        `json:"last_successful_poll_ms"`
	Rows          []HeldStatus `json:"rows"`
}

// HeldStatus is one held row. Started is false while a partition's marker
// is not published yet, or while the consumer role waits for the previous
// holder to stop.
type HeldStatus struct {
	Partition string `json:"partition"`
	Epoch     int64  `json:"epoch"`
	Started   bool   `json:"started"`
}

// NewSupervisor builds a supervisor; Run drives it.
func NewSupervisor(cfg SupervisorConfig) *Supervisor {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Supervisor{
		cfg: cfg, refresh: make(chan struct{}, 1), rows: map[string]*served{},
		status: Status{Instance: cfg.Instance, SessionPrefix: prefix(cfg.Session)},
	}
}

func prefix(session string) string {
	if len(session) > 8 {
		return session[:8]
	}
	return session
}

// RequestRefresh asks for a marker re-assertion and a republish of every
// started partition. Requests coalesce while one is pending.
func (s *Supervisor) RequestRefresh() {
	select {
	case s.refresh <- struct{}{}:
	default:
	}
}

// Ready reports whether every held row is served and the last poll is
// within the grace period.
func (s *Supervisor) Ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status.Ready
}

// Status returns a copy of the current state.
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status
	st.Rows = append([]HeldStatus(nil), s.status.Rows...)
	return st
}

// Run polls until ctx ends, then stops everything it serves and writes a
// final heartbeat that reports the pull ended, so a next consumer holder
// does not wait. Releasing the rows is left to Shutdown, after the
// publisher drained.
func (s *Supervisor) Run(ctx context.Context) {
	t := time.NewTicker(s.cfg.Poll)
	defer t.Stop()
	s.poll(ctx)
	for {
		select {
		case <-ctx.Done():
			bg := context.WithoutCancel(ctx)
			s.stopAll(bg, "shutdown")
			if err := s.heartbeat(bg); err != nil {
				s.cfg.Logger.Warn("final heartbeat failed", "error", err)
			}
			return
		case <-t.C:
			s.poll(ctx)
		case <-s.refresh:
			s.refreshAll(ctx)
		}
	}
}

// Shutdown frees every row of this session, a no-op for rows a newer
// process took over. Call it after Run returned and the publisher drained;
// a failure leaves the rows to the next process of the same name (claim)
// or to a handover.
func (s *Supervisor) Shutdown(ctx context.Context) error {
	_, err := s.cfg.Store.Release(ctx, s.cfg.Session)
	return err
}

// poll runs one ownership round: read the rows, apply the serve rule,
// start what is held and not yet started, then heartbeat. The heartbeat
// comes last, so it states the pull as this poll left it; a poll whose
// read failed writes none. The first heartbeat precedes any claim, so a
// session that serves a row always has one.
func (s *Supervisor) poll(ctx context.Context) {
	now := s.cfg.Now()
	ok := s.beaten || s.heartbeat(ctx) == nil
	var rows []partition.Held
	if ok {
		s.beaten = true
		if err := s.query(ctx, func(q context.Context) error {
			var err error
			rows, err = s.cfg.Store.Owned(q, s.cfg.Instance)
			return err
		}); err != nil {
			ok = false
			s.logFailure(ctx, err)
		}
	}
	if ok {
		if s.applyServeRule(ctx, rows) {
			s.claimed = true
		}
		s.startPending(ctx)
		if err := s.heartbeat(ctx); err != nil {
			ok = false
			s.logFailure(ctx, err)
		}
	}
	if !ok {
		s.checkGrace(ctx, now)
		s.publishStatus()
		return
	}
	s.lastOK = now
	s.renewConsumers(ctx, now)
	s.prune(ctx, now)
	s.publishStatus()
}

func (s *Supervisor) logFailure(ctx context.Context, err error) {
	if ctx.Err() == nil {
		s.cfg.Logger.Warn("ownership poll failed", "error", err)
	}
}

// query runs one store call under QueryTimeout, so a hanging PostgreSQL
// cannot hold the supervisor loop.
func (s *Supervisor) query(ctx context.Context, f func(context.Context) error) error {
	qctx, cancel := context.WithTimeout(ctx, s.cfg.QueryTimeout)
	defer cancel()
	return f(qctx)
}

func (s *Supervisor) heartbeat(ctx context.Context) error {
	return s.query(ctx, func(q context.Context) error {
		return s.cfg.Store.Heartbeat(q, s.cfg.Session, s.cfg.Instance, s.cfg.Servant.ConsumersPulling())
	})
}

// renewConsumers extends the consumer lease to Grace after this poll's
// start. A lease that already expired ended the pull: the row is dropped
// and claimed again at the next poll.
func (s *Supervisor) renewConsumers(ctx context.Context, start time.Time) {
	sv, ok := s.rows[partition.Consumers]
	if !ok || !sv.started {
		return
	}
	if !s.cfg.Servant.RenewConsumers(s.lease(start)) {
		s.stop(ctx, partition.Consumers, "consumer lease expired")
	}
}

func (s *Supervisor) lease(start time.Time) time.Duration {
	return s.cfg.Grace - s.cfg.Now().Sub(start)
}

func (s *Supervisor) prune(ctx context.Context, now time.Time) {
	if now.Sub(s.lastPrune) < time.Hour {
		return
	}
	if err := s.query(ctx, func(q context.Context) error {
		_, err := s.cfg.Store.PruneSessions(q)
		return err
	}); err != nil {
		s.cfg.Logger.Warn("session prune failed", "error", err)
		return
	}
	s.lastPrune = now
}

// checkGrace self-fences after Grace without a successful poll: an engine
// cut off from PostgreSQL cannot tell whether its rows were handed over.
// The consumers stop on their own lease even when this loop is late.
func (s *Supervisor) checkGrace(ctx context.Context, now time.Time) {
	if len(s.rows) == 0 || s.lastOK.IsZero() || now.Sub(s.lastOK) < s.cfg.Grace {
		return
	}
	s.stopAll(ctx, "ownership grace expired")
}

// applyServeRule keeps a row only while it still names this session at
// the served epoch, and takes the rows this instance may take: every row
// until one poll claimed them all (also from an older process of the same
// name), then only free rows (adopt) and its own rows it does not serve
// (claim again under a new epoch, after a self-fence). It reports whether
// every claim it tried got an answer.
func (s *Supervisor) applyServeRule(ctx context.Context, rows []partition.Held) (claimed bool) {
	claimed = true
	current := make(map[string]partition.Held, len(rows))
	for _, r := range rows {
		current[r.Partition] = r
	}
	for p, sv := range s.rows {
		r, ok := current[p]
		if !ok || r.Session != s.cfg.Session || r.Epoch != sv.epoch {
			s.stop(ctx, p, "ownership changed")
		}
	}
	for _, r := range rows {
		if _, held := s.rows[r.Partition]; held {
			continue
		}
		var take func(context.Context, string, string, string) (partition.Claim, bool, error)
		switch {
		case !s.claimed || r.Session == s.cfg.Session:
			take = s.cfg.Store.Claim
		case r.Session == "":
			take = s.cfg.Store.Adopt
		default:
			continue
		}
		var c partition.Claim
		var ok bool
		err := s.query(ctx, func(q context.Context) error {
			var err error
			c, ok, err = take(q, r.Partition, s.cfg.Instance, s.cfg.Session)
			return err
		})
		if err != nil {
			claimed = false
			s.cfg.Logger.Warn("ownership take failed", "partition", r.Partition, "error", err)
			continue
		}
		if ok {
			s.rows[r.Partition] = &served{epoch: c.Epoch, previous: c.PreviousSession, claimedAt: c.At}
		}
	}
	return claimed
}

// startPending starts every held row that is not running yet, in a fixed
// order. A failure leaves the row held and unstarted; the next poll
// retries at the same epoch.
func (s *Supervisor) startPending(ctx context.Context) {
	for _, p := range s.sortedRows() {
		sv := s.rows[p]
		if sv.started {
			continue
		}
		if p == partition.Consumers {
			sv.started = s.startConsumers(ctx, sv)
			continue
		}
		if !s.confirm(ctx, p, sv) {
			continue
		}
		if err := s.cfg.Servant.StartPartition(ctx, p, sv.epoch); err != nil {
			s.cfg.Logger.Warn("partition start failed; retrying at the next poll", "partition", p, "epoch", sv.epoch, "error", err)
			continue
		}
		sv.started = true
		s.cfg.Logger.Info("partition acquired", "partition", p, "epoch", sv.epoch)
	}
}

// startConsumers starts the pull once a displaced holder has stopped, or
// at once when none was displaced.
func (s *Supervisor) startConsumers(ctx context.Context, sv *served) bool {
	if replaced := sv.previous; replaced != "" {
		if !s.previousStopped(ctx, sv) {
			return false
		}
		// Proven stopped: forget it before pulling, so a later taker waits
		// for this session instead. A failure retries at the next poll.
		if err := s.query(ctx, func(q context.Context) error {
			return s.cfg.Store.ClearDisplaced(q, partition.Consumers, s.cfg.Session)
		}); err != nil {
			s.cfg.Logger.Warn("displaced consumer session not cleared; retrying at the next poll", "error", err)
			return false
		}
		sv.previous = ""
		s.cfg.Logger.Info("displaced consumer session stopped", "session", prefix(replaced))
	}
	if !s.cfg.Servant.StartConsumers(ctx, s.cfg.Grace) {
		return false
	}
	s.cfg.Logger.Info("consumer role acquired", "epoch", sv.epoch)
	return true
}

// previousStopped reports whether the consumer holder the claim displaced
// can no longer pull. Both rules compare database times only:
//   - it wrote a heartbeat after the claim saying it does not pull. Its
//     heartbeat follows its serve rule, and every later poll reads the
//     claimed row, so it never starts again;
//   - it has been silent for Grace + AttemptTimeout + Poll: its consumer
//     lease (Grace from the start of its last successful poll, which
//     precedes that heartbeat) ended the pull, and the last attempt ended
//     within AttemptTimeout. Poll covers timer scheduling.
//
// No heartbeat at all means it was pruned after a day of silence.
func (s *Supervisor) previousStopped(ctx context.Context, sv *served) bool {
	var st partition.SessionState
	var ok bool
	if err := s.query(ctx, func(q context.Context) error {
		var err error
		st, ok, err = s.cfg.Store.SessionState(q, sv.previous)
		return err
	}); err != nil {
		s.cfg.Logger.Warn("previous consumer state unreadable", "error", err)
		return false
	}
	switch {
	case !ok:
		return true
	case st.LastPoll.After(sv.claimedAt) && !st.Pulling:
		return true
	}
	return st.Age >= s.cfg.Grace+s.cfg.AttemptTimeout+s.cfg.Poll
}

// confirm checks ownership right before a marker. A failed query withholds
// the marker (the poll's heartbeat drives the grace clock); an empty
// result is a mismatch and stops the partition.
func (s *Supervisor) confirm(ctx context.Context, p string, sv *served) bool {
	var ok bool
	err := s.query(ctx, func(q context.Context) error {
		var err error
		ok, err = s.cfg.Store.Confirm(q, p, s.cfg.Instance, s.cfg.Session, sv.epoch)
		return err
	})
	switch {
	case err != nil:
		s.cfg.Logger.Warn("ownership confirmation failed; marker withheld", "partition", p, "error", err)
		return false
	case !ok:
		s.stop(ctx, p, "ownership confirmation found a mismatch")
		return false
	}
	return true
}

// refreshAll re-asserts the marker of every started partition and
// republishes its signals. A partition whose confirmation fails is
// skipped, so a process cut off from PostgreSQL never re-asserts.
func (s *Supervisor) refreshAll(ctx context.Context) {
	for _, p := range s.sortedRows() {
		sv, ok := s.rows[p]
		if !ok || !sv.started || p == partition.Consumers || !s.confirm(ctx, p, sv) {
			continue
		}
		if err := s.cfg.Servant.RefreshPartition(ctx, p, sv.epoch); err != nil {
			s.cfg.Logger.Warn("partition refresh failed", "partition", p, "error", err)
		}
	}
}

// stop drops a row and stops what runs for it, even when ctx is already
// cancelled: the row is gone afterwards, so nothing would retry.
func (s *Supervisor) stop(ctx context.Context, p, why string) {
	sv, ok := s.rows[p]
	if !ok {
		return
	}
	delete(s.rows, p)
	if !sv.started {
		return
	}
	if p == partition.Consumers {
		s.cfg.Servant.StopConsumers()
	} else {
		s.cfg.Servant.StopPartition(context.WithoutCancel(ctx), p)
	}
	s.cfg.Logger.Warn("row released", "partition", p, "epoch", sv.epoch, "reason", why)
}

func (s *Supervisor) stopAll(ctx context.Context, why string) {
	for _, p := range s.sortedRows() {
		s.stop(ctx, p, why)
	}
	s.publishStatus()
}

func (s *Supervisor) sortedRows() []string {
	out := make([]string, 0, len(s.rows))
	for p := range s.rows {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func (s *Supervisor) publishStatus() {
	now := s.cfg.Now()
	fenced := !s.lastOK.IsZero() && now.Sub(s.lastOK) >= s.cfg.Grace
	ready := s.claimed && !fenced
	rows := make([]HeldStatus, 0, len(s.rows))
	for _, p := range s.sortedRows() {
		sv := s.rows[p]
		rows = append(rows, HeldStatus{Partition: p, Epoch: sv.epoch, Started: sv.started})
		ready = ready && sv.started
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.Ready, s.status.Fenced, s.status.Rows = ready, fenced, rows
	if !s.lastOK.IsZero() {
		s.status.LastPollMS = s.lastOK.UnixMilli()
	}
}
