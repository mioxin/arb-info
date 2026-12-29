package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/sync/errgroup"

	"github.com/mioxin/arb-info/internal/metrics"
	"github.com/mioxin/arb-info/internal/notify/notifydb"
	"github.com/mioxin/arb-info/internal/notify/telegram"
	"github.com/mioxin/arb-info/internal/signals/fenced"
)

// Delivery targets (arb.notify_rules.target).
const (
	targetBot     = "bot"
	targetChannel = "channel"
)

// Sender settings (docs/decisions/notifier.md, "Delivery state machine").
const (
	// candidateBatch is how many due deliveries one dispatch reads.
	candidateBatch = 50
	// maxAttempts is the attempt budget of a delivery; a due delivery that
	// spent it fails (retries_exhausted).
	maxAttempts = 5
	// staleSendAfter is when a claim without an outcome is declared
	// unknown: the send timeout plus the bound of a leader overlap.
	staleSendAfter  = telegram.SendTimeout + 7*time.Second
	retryBackoffMin = time.Second
	retryBackoffMax = 30 * time.Second
	retryJitter     = 250 * time.Millisecond
)

// Sender states (arb.telegram_settings.sender_state).
const (
	senderRunning  = "running"
	senderHalted   = "halted"
	senderDisabled = "disabled" // no bot token
)

// db is what the Telegram side needs from PostgreSQL: queries and
// transactions (*pgxpool.Pool).
type db interface {
	notifydb.DBTX
	fenced.Beginner
}

// sender delivers the outbox to Telegram on the leader. One dispatcher
// reads due deliveries without claiming them and hands each ready chat's
// oldest one to a bounded worker pool; a worker claims its one row with
// every send condition re-checked, re-checks validity right before the
// call, and writes the outcome fenced on the claim.
type sender struct {
	db      db
	q       *notifydb.Queries
	bot     telegram.Bot
	lease   *Lease
	clock   clock
	limits  *limits
	workers int
	webURL  string
	metrics *deliveryMetrics
	logger  *slog.Logger

	// running mirrors sender_state = 'running' as this process last set
	// it: false until the first successful GetMe, and after a halt.
	running atomic.Bool
}

func newSender(d db, bot telegram.Bot, lease *Lease, c clock, workers int, webBaseURL string, m *deliveryMetrics, logger *slog.Logger) *sender {
	return &sender{
		db: d, q: notifydb.New(d), bot: bot, lease: lease, clock: c, limits: newLimits(), workers: workers,
		webURL: strings.TrimRight(webBaseURL, "/"), metrics: m, logger: logger,
	}
}

// ready reports whether sends may start: the term is proven and the
// sender runs.
func (s *sender) ready() bool { return s.running.Load() && s.lease.Valid() }

// probe verifies the token with GetMe. A rejected token (401/404) halts
// the sender; success resumes a halted one, so a fixed token needs no
// restart. Any other failure leaves the state as it is.
func (s *sender) probe(ctx context.Context) (telegram.Me, error) {
	me, err := s.bot.GetMe(ctx)
	if err != nil {
		e := telegram.AsError(err)
		if e.Kind != telegram.Halt {
			return me, err
		}
		return me, errors.Join(err, s.setState(ctx, senderHalted, e.Reason()))
	}
	return me, s.setState(ctx, senderRunning, "")
}

// setState records the sender state and audits a change.
func (s *sender) setState(ctx context.Context, state, reason string) error {
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		return recordSenderState(ctx, s.q.WithTx(tx), state, reason, s.clock.Now())
	})
	s.running.Store(err == nil && state == senderRunning)
	return err
}

// recordSenderState writes the state and audits a halt or a resume
// (telegram.sender.halted, telegram.sender.resumed).
func recordSenderState(ctx context.Context, q *notifydb.Queries, state, reason string, now time.Time) error {
	previous, err := q.SetSenderState(ctx, notifydb.SetSenderStateParams{
		State: state, Error: pgtype.Text{String: reason, Valid: reason != ""}, Now: timestamptz(now),
	})
	if err != nil || previous == state {
		return err
	}
	action := "telegram.sender.resumed"
	if state != senderRunning {
		action = "telegram.sender." + state
	}
	detail, err := json.Marshal(map[string]string{"from": previous, "reason": reason})
	if err != nil {
		return err
	}
	return q.RecordAudit(ctx, notifydb.RecordAuditParams{Action: action, Target: "telegram", Detail: detail})
}

// run dispatches on every wake and every outboxTick until ctx ends, then
// waits for its workers, so a new term never finds orphan sends.
func (s *sender) run(ctx context.Context, wake <-chan struct{}) error {
	tick := time.NewTicker(outboxTick)
	defer tick.Stop()
	var workers errgroup.Group
	workers.SetLimit(s.workers)
	defer func() { _ = workers.Wait() }()
	for {
		if s.ready() {
			if err := s.dispatch(ctx, &workers); err != nil && ctx.Err() == nil {
				s.logger.Warn("delivery dispatch failed", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		case <-wake:
		}
	}
}

// dispatch hands the ready chats' oldest due deliveries to the workers.
// The rate limits are taken before the claim, never while a row is
// sending; Go blocks while every worker is busy.
func (s *sender) dispatch(ctx context.Context, workers *errgroup.Group) error {
	due, err := s.q.DueCandidates(ctx, notifydb.DueCandidatesParams{Now: timestamptz(s.clock.Now()), Batch: candidateBatch})
	if err != nil {
		return err
	}
	for _, c := range due {
		if !s.limits.acquire(c.ChatID, c.Target == targetChannel, s.clock.Now()) {
			continue
		}
		if err := s.clock.Sleep(ctx, s.limits.reserveGlobal(s.clock.Now())); err != nil {
			s.limits.release(c.ChatID)
			return err
		}
		workers.Go(func() error {
			defer s.limits.release(c.ChatID)
			if err := s.attempt(ctx, c); err != nil && ctx.Err() == nil {
				s.logger.Warn("delivery attempt failed", "delivery_id", c.DeliveryID, "error", err)
			}
			return nil // one delivery's failure never stops the others
		})
	}
	return nil
}

// claim is one claimed send.
type claim struct {
	notifydb.ClaimDeliveryRow
	id     int64
	chat   int64
	target string
}

// attempt claims one delivery and sends it.
func (s *sender) attempt(ctx context.Context, c notifydb.DueCandidatesRow) error {
	if !s.ready() || s.limits.paused(s.clock.Now()) {
		return nil
	}
	now := s.clock.Now()
	row, err := s.q.ClaimDelivery(ctx, notifydb.ClaimDeliveryParams{
		Now: timestamptz(now), NowMs: now.UnixMilli(), ChatID: c.ChatID, DeliveryID: c.DeliveryID, MaxAttempts: maxAttempts,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // no longer sendable; the sweep classifies it
	}
	if err != nil {
		return err
	}
	cl := claim{ClaimDeliveryRow: row, id: c.DeliveryID, chat: c.ChatID, target: c.Target}
	// Outcome writes must land even when the term ends during the call.
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), maxAttempt)
	defer cancel()
	// Re-checked right before the call: the sender may have halted, the
	// term may have become unproven, or validity may have run out.
	if !s.ready() {
		return s.finish(write, cl, outcome{state: "pending", refund: true})
	}
	if row.ExpiresAtMs-s.clock.Now().UnixMilli() < int64(row.MinRemainingMs) {
		return s.finish(write, cl, outcome{state: "expired"})
	}
	var p alert
	if err := json.Unmarshal(cl.Payload, &p); err != nil {
		return errors.Join(fmt.Errorf("delivery %d payload: %w", cl.id, err),
			s.finish(write, cl, outcome{state: "failed", reason: "invalid payload"}))
	}
	call, stop := context.WithTimeout(ctx, telegram.SendTimeout)
	defer stop()
	messageID, err := s.bot.SendMessage(call, c.ChatID, s.message(cl, p))
	if err != nil {
		e := telegram.AsError(err)
		if e.Kind == telegram.RetryAfter {
			s.limits.pause(c.ChatID, e.RetryAfter, s.clock.Now())
		}
		o := classifySend(e, cl.Attempts)
		if e.Kind == telegram.Retry && ctx.Err() != nil {
			// The term ended before the request was written: not the
			// delivery's attempt.
			o = outcome{state: "pending", reason: e.Reason(), refund: true}
		}
		return s.finish(write, cl, o)
	}
	s.metrics.delay.Observe(metrics.Delay(p.CalculatedAtMS, s.clock.Now().UnixMilli()))
	return s.finish(write, cl, outcome{state: "sent", messageID: messageID})
}

// outcome is what a claim ends in.
type outcome struct {
	state     string
	reason    string
	messageID int64
	// retryAfter delays the next attempt of a retry_wait outcome.
	retryAfter time.Duration
	// refund returns the attempt: the send never happened through no
	// fault of the delivery.
	refund bool
	// halt: the token was rejected; the sender stops.
	halt bool
	// blocked: the user blocked the bot or the private chat is gone (a
	// personal delivery); the binding stops receiving until a new /start.
	blocked bool
	// rightsLost: the bot cannot post to the chat (a channel delivery).
	rightsLost bool
}

// classifySend maps a failed send to its outcome (the delivery state
// machine). Only an error whose request may have reached Telegram and
// cannot be classified is unknown, and an unknown send is never repeated.
func classifySend(e *telegram.Error, attempts int32) outcome {
	switch e.Kind {
	case telegram.RetryAfter:
		// Always retry_wait: expiry is judged at the next claim against
		// the expiry the consumer keeps refreshing.
		return outcome{state: "retry_wait", reason: e.Reason(), retryAfter: e.RetryAfter}
	case telegram.Retry:
		backoff := min(retryBackoffMax, retryBackoffMin<<min(max(attempts-1, 0), 5))
		return outcome{state: "retry_wait", reason: e.Reason(), retryAfter: backoff}
	case telegram.Halt:
		return outcome{state: "pending", reason: e.Reason(), refund: true, halt: true}
	case telegram.Forbidden:
		return outcome{state: "failed", reason: "bot_blocked", blocked: true, rightsLost: true}
	case telegram.Rejected:
		gone := strings.Contains(strings.ToLower(e.Description), "chat not found")
		return outcome{state: "failed", reason: e.Reason(), blocked: gone, rightsLost: gone || e.RightsMissing()}
	default:
		return outcome{state: "unknown", reason: e.Reason()}
	}
}

// finish writes the claim's outcome, fenced on the claim, with its side
// effects in the same transaction: a halt, a blocked binding, or lost
// channel rights.
func (s *sender) finish(ctx context.Context, c claim, o outcome) error {
	now := s.clock.Now()
	next := now
	if o.retryAfter > 0 {
		next = now.Add(o.retryAfter + rand.N(retryJitter))
	}
	var refund int32
	if o.refund {
		refund = 1
	}
	var n int64
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) (err error) {
		q := s.q.WithTx(tx)
		n, err = q.FinishDelivery(ctx, notifydb.FinishDeliveryParams{
			State: o.state, LastError: pgtype.Text{String: o.reason, Valid: o.reason != ""},
			NextAttemptAt: timestamptz(next), Refund: refund,
			MessageID: pgtype.Int8{Int64: o.messageID, Valid: o.state == "sent"},
			Now:       timestamptz(now), NowMs: now.UnixMilli(),
			DeliveryID: c.id, Attempts: c.Attempts, AttemptStartedAt: c.AttemptStartedAt,
		})
		if err != nil || n == 0 {
			return err // a stale writer changes nothing
		}
		switch {
		case o.halt:
			s.running.Store(false)
			s.logger.Warn("telegram sender halted", "reason", o.reason)
			return recordSenderState(ctx, q, senderHalted, o.reason, now)
		case o.blocked && c.target == targetBot:
			return q.BlockBinding(ctx, notifydb.BlockBindingParams{UserID: c.UserID, ChatID: c.chat})
		case o.rightsLost && c.target == targetChannel:
			return q.ChannelRightsLost(ctx, notifydb.ChannelRightsLostParams{
				Reason: pgtype.Text{String: o.reason, Valid: true}, ChatID: pgtype.Int8{Int64: c.chat, Valid: true},
			})
		}
		return nil
	})
	if err == nil {
		state := o.state
		if o.blocked && c.target == targetBot {
			state = "blocked"
		}
		s.metrics.count(state, n) // n is 0 for a stale writer
	}
	return err
}

// message is the alert text: plain, always with its validity time, a link
// to the signal and the delivery reference.
func (s *sender) message(c claim, p alert) string {
	utc := func(ms int64) string { return time.UnixMilli(ms).UTC().Format("15:04:05 UTC") }
	return fmt.Sprintf("%s: buy %s → sell %s\n"+
		"View %s, %s %s\n"+
		"Net profit %s %s, return %s%%\n"+
		"Data %s, calculated %s, valid until %s\n"+
		"%s/#/signals/%s\n"+
		"ref D%d",
		p.AssetID, p.BuyVenue, p.SellVenue,
		p.PresetVersion, p.RequestedQuote, p.QuoteAssetID,
		p.NetProfitQuote, p.QuoteAssetID, p.ReturnPct,
		utc(p.DataTimeMS), utc(p.CalculatedAtMS), utc(c.ExpiresAtMs),
		s.webURL, url.PathEscape(p.EpisodeID),
		c.id)
}
