package notify

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/notify/notifydb"
	"github.com/mioxin/arb-info/internal/notify/rules"
	"github.com/mioxin/arb-info/internal/signals"
	"github.com/mioxin/arb-info/internal/signals/fenced"
)

// ConsumerName is the notifier's durable JetStream consumer and its row in
// arb.notify_consumer_offset.
const ConsumerName = "notifier"

// errStale aborts a transaction that found the leader's term unproven; the
// in-place retry waits for the lease first.
var errStale = errors.New("notify: leader term is stale")

// effects are what one committed message changed.
type effects struct {
	guarded, expired, suppressed, inserted, refreshed int64
}

// consumer is the notifier's lifecycle handler for one leadership term:
// one fenced transaction per message (internal/signals/fenced) covers the
// stream position, the partition fence, the rules' threshold state and the
// outbox inserts.
type consumer struct {
	fenced  *fenced.Consumer
	lease   *Lease
	cache   *ruleCache
	stats   *Stats
	wake    func()
	refresh func()
	now     func() time.Time
	logger  *slog.Logger

	// tx is the store of the running attempt. The consumer handles one
	// message at a time, and the store factory runs on the handler's
	// goroutine, so no lock is needed.
	tx *txStore
}

func newConsumer(db fenced.Beginner, lease *Lease, cache *ruleCache, stats *Stats, wake, refresh func(), logger *slog.Logger) (*consumer, error) {
	c := &consumer{lease: lease, cache: cache, stats: stats, wake: wake, refresh: refresh, now: time.Now, logger: logger}
	var err error
	c.fenced, err = fenced.New("notifier", db, func(tx pgx.Tx) (fenced.Store, fenced.Callbacks) {
		c.tx = &txStore{c: c, q: notifydb.New(tx)}
		return c.tx, c.tx
	}, logger)
	return c, err
}

// Handle is the signals.Handler of the notifier durable. It waits while
// the leader's term is unproven, and wakes the outbox only after a commit
// that inserted or refreshed a delivery: callbacks run before the commit
// and may be rolled back and retried.
func (c *consumer) Handle(ctx context.Context, ev signals.Event, d signals.Delivery) error {
	if err := c.lease.Wait(ctx); err != nil {
		return err
	}
	c.tx = nil
	refresh, err := c.fenced.Tx(ctx, ev, d)
	if refresh {
		c.stats.RefreshRequests.Add(1)
		c.refresh()
	}
	if err != nil {
		return err
	}
	c.stats.Committed.Add(1)
	if c.tx == nil {
		return nil
	}
	e := c.tx.effects
	c.stats.ReplayGuarded.Add(e.guarded)
	c.stats.ExpiredSkipped.Add(e.expired)
	c.stats.SuppressedCrossings.Add(e.suppressed)
	c.stats.Inserted.Add(e.inserted)
	if e.inserted > 0 || e.refreshed > 0 {
		c.wake()
	}
	return nil
}

// txStore is the notifier's fence bookkeeping and effects inside one
// transaction. Replaying events is safe: the rule state's revision guard
// stops re-arming, deliveries are unique per threshold transition, and a
// refresh never takes an older revision.
type txStore struct {
	c       *consumer
	q       *notifydb.Queries
	effects effects
}

var (
	_ fenced.Store     = (*txStore)(nil)
	_ fenced.Callbacks = (*txStore)(nil)
)

// LockOffset also re-checks the leader's term once the offset row is
// locked, which narrows the window in which a process that froze after
// Handle's check could still write.
func (s *txStore) LockOffset(ctx context.Context) (int64, bool, error) {
	seq, err := s.q.ConsumerOffset(ctx, ConsumerName)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		seq, err = 0, nil
	case err != nil:
		return 0, false, err
	}
	if !s.c.lease.Valid() {
		return 0, false, errStale
	}
	return seq, seq > 0, nil
}

func (s *txStore) SaveOffset(ctx context.Context, seq int64) error {
	return s.q.SaveConsumerOffset(ctx, notifydb.SaveConsumerOffsetParams{Consumer: ConsumerName, StreamSeq: seq})
}

func (s *txStore) RecordGap(ctx context.Context, from, to, lost int64) error {
	return s.q.InsertStreamGap(ctx, notifydb.InsertStreamGapParams{FromSeq: from, ToSeq: to, LostCount: lost})
}

// StoredEpoch reads a missing row as epoch 0.
func (s *txStore) StoredEpoch(ctx context.Context, partition string) (int64, error) {
	epoch, err := s.q.PartitionEpoch(ctx, partition)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return epoch, err
}

func (s *txStore) RaiseEpoch(ctx context.Context, partition string, epoch int64) error {
	return s.q.RaisePartitionEpoch(ctx, notifydb.RaisePartitionEpochParams{Partition: partition, Epoch: epoch})
}

func (s *txStore) RecordFenced(ctx context.Context, partition string, seq int64) error {
	return s.q.RecordFenced(ctx, notifydb.RecordFencedParams{Partition: partition, LastFencedSeq: pgtype.Int8{Int64: seq, Valid: true}})
}

// Apply evaluates an upsert against the matching rules, or closes a
// withdrawn episode for every rule.
func (s *txStore) Apply(ctx context.Context, m fenced.Message) error {
	if u := m.Event.Upsert; u != nil {
		return s.upsert(ctx, m, u.Signal)
	}
	n, err := s.q.CloseEpisodeStates(ctx, notifydb.CloseEpisodeStatesParams{
		Revision: m.Event.Revision, Partition: m.Partition, EpisodeID: m.Event.EpisodeID,
	})
	if err != nil || n == 0 {
		return err
	}
	_, err = s.q.SupersedeEpisodes(ctx, []string{m.Event.EpisodeID})
	return err
}

// CloseOlder closes the partition's episodes of older epochs after a
// marker raised the stored epoch; their unsent alerts are superseded.
func (s *txStore) CloseOlder(ctx context.Context, m fenced.Message) error {
	episodes, err := s.q.CloseOlderEpisodeStates(ctx, notifydb.CloseOlderEpisodeStatesParams{Partition: m.Partition, Epoch: m.Epoch})
	if err != nil || len(episodes) == 0 {
		return err
	}
	_, err = s.q.SupersedeEpisodes(ctx, episodes)
	return err
}

// upsert applies the rule transitions of one upsert. Events without the
// validity a send requires are skipped, so the durable's first start
// (DeliverAll over the stream's retention) cannot flood alerts, and a late
// event cannot arm a rule with an alert that expires unsent, which would
// silence it for the rest of the episode.
func (s *txStore) upsert(ctx context.Context, m fenced.Message, sig engine.Signal) error {
	if sig.ExpiresAtMS <= s.c.now().UnixMilli()+rules.MinRemaining(sig.MaxAgeMS) {
		s.effects.expired++
		return nil
	}
	in := rules.Signal{
		PresetVersion: sig.PresetVersion, RequestedQuote: sig.RequestedQuote, AssetID: sig.Buy.BaseAssetID,
		BuyVenue: sig.Buy.Venue, SellVenue: sig.Sell.Venue,
		NetProfitQuote: sig.NetProfitQuote, ReturnPct: sig.ReturnOnPurchaseCostPct,
	}
	matched := s.c.cache.match(in)
	if len(matched) == 0 {
		return nil
	}
	ids := make([]pgtype.UUID, len(matched))
	for i, r := range matched {
		ids[i] = pgtype.UUID{Bytes: r.ID, Valid: true}
	}
	rows, err := s.q.RuleStatesForUpdate(ctx, notifydb.RuleStatesForUpdateParams{EpisodeID: sig.EpisodeID, RuleIds: ids})
	if err != nil {
		return err
	}
	stored := make(map[[16]byte]*rules.State, len(rows))
	for _, row := range rows {
		stored[row.RuleID.Bytes] = &rules.State{
			RuleVersion: row.RuleVersion, RouteKey: row.RouteKey, Partition: row.Partition, OwnerEpoch: row.OwnerEpoch,
			LastRevision: row.LastRevision, Above: row.Above, Closed: row.Closed,
		}
	}
	var payload []byte
	for i, r := range matched {
		step, err := r.Upsert(stored[r.ID], in, sig.Revision, m.Partition, m.Epoch)
		if err != nil {
			// Engine results are always decimals; never stall the stream on one.
			s.c.logger.Warn("notify rule not evaluated", "rule_id", ids[i], "episode_id", sig.EpisodeID, "error", err)
			continue
		}
		if step.Guarded {
			// replay_guarded counts events, not (rule, event) pairs.
			s.effects.guarded = 1
			continue
		}
		if (step.Arm || step.Refresh) && payload == nil {
			if payload, err = json.Marshal(newAlert(sig)); err != nil {
				return err
			}
		}
		if err := s.transition(ctx, r, ids[i], step, sig, payload); err != nil {
			return err
		}
	}
	return nil
}

// transition writes one rule's step: the alert or its suppression, the
// superseding of unsent alerts, the refresh of an unsent alert, and the
// new state.
func (s *txStore) transition(ctx context.Context, r rule, id pgtype.UUID, step rules.Step, sig engine.Signal, payload []byte) error {
	route := step.State.RouteKey
	switch {
	case step.Arm:
		attempted, err := s.q.RecentlyAttempted(ctx, notifydb.RecentlyAttemptedParams{
			RuleID: id, RouteKey: route, MinIntervalS: int32(r.MinInterval / time.Second),
		})
		if err != nil {
			return err
		}
		if attempted {
			s.effects.suppressed++
			break
		}
		n, err := s.q.InsertDelivery(ctx, notifydb.InsertDeliveryParams{
			RuleID: id, RuleVersion: r.Version, RouteKey: route, EpisodeID: sig.EpisodeID, ArmingRevision: sig.Revision,
			Target: r.Target, UserID: r.Owner, Payload: payload, CalculatedAtMs: sig.CalculatedAtMS,
			ExpiresAtMs: sig.ExpiresAtMS, MinRemainingMs: int32(rules.MinRemaining(sig.MaxAgeMS)),
		})
		if err != nil {
			return err
		}
		s.effects.inserted += n
	case step.Rearm:
		if _, err := s.q.SupersedeRuleEpisode(ctx, notifydb.SupersedeRuleEpisodeParams{EpisodeID: sig.EpisodeID, RuleID: id}); err != nil {
			return err
		}
	case step.Refresh:
		n, err := s.q.RefreshDelivery(ctx, notifydb.RefreshDeliveryParams{
			Payload: payload, CalculatedAtMs: sig.CalculatedAtMS, ExpiresAtMs: sig.ExpiresAtMS,
			Revision: sig.Revision, EpisodeID: sig.EpisodeID, RuleID: id, RuleVersion: r.Version,
		})
		if err != nil {
			return err
		}
		s.effects.refreshed += n
	}
	if !step.Write {
		return nil
	}
	st := step.State
	return s.q.SaveRuleState(ctx, notifydb.SaveRuleStateParams{
		RuleID: id, EpisodeID: sig.EpisodeID, RuleVersion: st.RuleVersion, RouteKey: st.RouteKey,
		Partition: st.Partition, OwnerEpoch: st.OwnerEpoch, LastRevision: st.LastRevision, Above: st.Above,
	})
}

// alert is a delivery's message content: the engine's own result strings
// for the rule's view, never recalculated. The sender formats it.
type alert struct {
	EpisodeID      string `json:"episode_id"`
	Revision       int64  `json:"revision"`
	AssetID        string `json:"asset_id"`
	BuyVenue       string `json:"buy_venue"`
	SellVenue      string `json:"sell_venue"`
	PresetVersion  string `json:"preset_version"`
	RequestedQuote string `json:"requested_quote"`
	QuoteAssetID   string `json:"quote_asset_id"`
	NetProfitQuote string `json:"net_profit_quote"`
	ReturnPct      string `json:"return_on_purchase_cost_pct"`
	DataTimeMS     int64  `json:"data_time_ms"`
	CalculatedAtMS int64  `json:"calculated_at_ms"`
	ExpiresAtMS    int64  `json:"expires_at_ms"`
}

// newAlert takes the oldest leg source time as the data time, the time the
// validity is counted from.
func newAlert(s engine.Signal) alert {
	return alert{
		EpisodeID: s.EpisodeID, Revision: s.Revision, AssetID: s.Buy.BaseAssetID,
		BuyVenue: s.Buy.Venue, SellVenue: s.Sell.Venue, PresetVersion: s.PresetVersion,
		RequestedQuote: s.RequestedQuote, QuoteAssetID: s.Buy.QuoteAssetID,
		NetProfitQuote: s.NetProfitQuote, ReturnPct: s.ReturnOnPurchaseCostPct,
		DataTimeMS: min(s.Buy.SourceTimeMS, s.Sell.SourceTimeMS), CalculatedAtMS: s.CalculatedAtMS,
		ExpiresAtMS: s.ExpiresAtMS,
	}
}
