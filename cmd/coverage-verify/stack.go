package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/natsconn"
	"github.com/mioxin/arb-info/internal/qaproc"
	"github.com/mioxin/arb-info/internal/signals"
)

// start launches the observers, then every process, and waits until each
// is ready.
func (h *harness) start(ctx context.Context) error {
	var err error
	if h.bus, err = startBus(ctx, h.nc); err != nil {
		return err
	}
	h.log = startLogTail(ctx, h.store)
	h.backlog = startBacklog(ctx, h.js)
	for _, path := range h.env.feedsFiles {
		venue := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "feeds-"), ".json")
		env := slices.Concat(h.env.nats.Env(natsconn.MarketData), []string{"MARKET_FEEDS=" + path}, h.env.archive)
		if h.markets[venue], err = h.spawn(ctx, "market-data-"+venue, h.env.marketBin, env); err != nil {
			return err
		}
	}
	delay := "QA_DELAY_PARTITION=" + moved + ":" + movedDelay.String()
	if h.engines[engineA], err = h.startEngine(ctx, engineA, engineA, delay); err != nil {
		return err
	}
	if h.engines[engineB], err = h.startEngine(ctx, engineB, engineB); err != nil {
		return err
	}
	for i := range 2 {
		p, err := h.spawn(ctx, fmt.Sprintf("api-%d", i+1), h.env.apiBin, []string{
			"POSTGRES_DSN=" + h.env.apiDSN, "REDIS_URL=" + h.env.redisURL, "TOPOLOGY_FILE=" + h.env.topologyFile,
		})
		h.apis = append(h.apis, p)
		if err != nil {
			return err
		}
	}
	return nil
}

// startEngine runs one engine process of an instance; logName names its
// log (a same-name start gets its own).
func (h *harness) startEngine(ctx context.Context, logName, instance string, extra ...string) (*qaproc.Process, error) {
	dsn := h.env.engineDSN
	if instance == engineB {
		dsn = h.env.engineBDSN
	}
	return h.spawn(ctx, logName, h.env.engineBin, slices.Concat(h.env.nats.Env(natsconn.Engine), []string{
		"POSTGRES_DSN=" + dsn, "REDIS_URL=" + h.env.redisURL,
		"TOPOLOGY_FILE=" + h.env.topologyFile, "PARTITIONS_FILE=" + h.env.partitionsFile,
		"ENGINE_INSTANCE=" + instance,
		"OWNERSHIP_GRACE=" + grace.String(), "CONSUMER_ACK_WAIT=" + ackWait.String(),
	}, extra))
}

// seedReader creates a member with the api grant and a read key through
// the access service, as an invitation and a web session would.
func seedReader(ctx context.Context, apiDSN string) (string, error) {
	pool, err := pgxpool.New(ctx, apiDSN)
	if err != nil {
		return "", err
	}
	defer pool.Close()
	svc := access.NewService(pool, access.Config{})
	inv, err := svc.CreateInvitation(ctx, pgtype.UUID{}, access.RoleMember, []string{access.GrantAPI}, time.Hour)
	if err != nil {
		return "", err
	}
	user, err := svc.Register(ctx, inv.Token, "coverage-verify", rand.Text())
	if err != nil {
		return "", err
	}
	key, err := svc.CreateKey(ctx, access.Principal{UserID: user, Kind: access.KindSession, Grants: []string{access.GrantAPI}},
		"coverage-verify", []string{access.ScopeRead})
	return key.Secret, err
}

// composeCmd runs one docker compose command against the harness stack.
func (h *harness) composeCmd(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, h.env.compose[0], append(h.env.compose[1:], args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("compose %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return nil
}

// partitionctl runs the operator CLI with the operator role.
func (h *harness) partitionctl(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, h.env.ctlBin, args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "POSTGRES_DSN=" + h.env.operatorDSN}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("partitionctl %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// cutOffEngineB takes engine-b's login away and ends its connections: the
// engine keeps running but can no longer reach its ownership store.
func (h *harness) cutOffEngineB(ctx context.Context) error {
	if _, err := h.admin.Exec(ctx, `ALTER ROLE arb_engine_b NOLOGIN`); err != nil {
		return err
	}
	_, err := h.admin.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'arb_engine_b'`)
	return err
}

func (h *harness) restoreEngineB(ctx context.Context) error {
	_, err := h.admin.Exec(context.WithoutCancel(ctx), `ALTER ROLE arb_engine_b LOGIN`)
	return err
}

// consumerState is one durable's position.
type consumerState struct {
	pending    uint64
	ackPending int
	ackFloor   uint64 // stream sequence
}

func (h *harness) consumer(ctx context.Context, name string) (consumerState, error) {
	cons, err := h.js.Consumer(ctx, signals.StreamName, name)
	if err != nil {
		return consumerState{}, err
	}
	info, err := cons.Info(ctx)
	if err != nil {
		return consumerState{}, err
	}
	return consumerState{info.NumPending, info.NumAckPending, info.AckFloor.Stream}, nil
}

// waitConsumed waits until both durables committed stream sequence seq.
func (h *harness) waitConsumed(ctx context.Context, seq uint64, timeout time.Duration) error {
	return waitUntil(ctx, timeout, func() (bool, error) {
		for _, name := range []string{"history", "projection"} {
			st, err := h.consumer(ctx, name)
			if err != nil || st.ackFloor < seq {
				return false, fmt.Errorf("%s at %d, want %d (%v)", name, st.ackFloor, seq, err)
			}
		}
		return true, nil
	})
}

// streamSeq is the stream's last sequence.
func (h *harness) streamSeq(ctx context.Context) (uint64, error) {
	s, err := h.js.Stream(ctx, signals.StreamName)
	if err != nil {
		return 0, err
	}
	info, err := s.Info(ctx)
	if err != nil {
		return 0, err
	}
	return info.State.LastSeq, nil
}

// historyOpen lists a partition's open history episodes that have not
// expired at nowMS.
func (h *harness) historyOpen(ctx context.Context, p string, nowMS int64) ([]string, error) {
	rows, err := h.pool.Query(ctx, `
		SELECT episode_id FROM arb.signal_episodes
		WHERE partition = $1 AND withdrawn_at_ms IS NULL AND expires_at_ms >= $2
		ORDER BY episode_id`, p, nowMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// redisOpen lists a partition's active Redis signals that have not expired
// at nowMS.
func (h *harness) redisOpen(ctx context.Context, p string, nowMS int64) ([]string, error) {
	st, err := h.store.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for id, it := range st.Active {
		if partitionOf(id) == p && it.ExpiresAtMS >= nowMS {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}

// historyEqualsRedis waits until history's open, unexpired episodes of a
// partition equal the Redis active set. Both stores apply the same stream
// in order, so a lasting difference is a fence or close mismatch; a short
// one is only consumer lag.
func (h *harness) historyEqualsRedis(ctx context.Context, p string) (string, error) {
	var hist, red []string
	err := waitUntil(ctx, 30*time.Second, func() (bool, error) {
		now := time.Now().UnixMilli()
		var err error
		if hist, err = h.historyOpen(ctx, p, now); err != nil {
			return false, err
		}
		if red, err = h.redisOpen(ctx, p, now); err != nil {
			return false, err
		}
		return slices.Equal(hist, red), fmt.Errorf("history %v, redis %v", hist, red)
	})
	return fmt.Sprintf("history = redis for %s (%d open episodes)", p, len(red)), err
}

// partitionOf is the partition token of an episode ID
// (<epoch>.<partition>.<preset>.<size>-...).
func partitionOf(episodeID string) string {
	parts := strings.SplitN(episodeID, ".", 3)
	if len(parts) < 3 {
		return ""
	}
	return parts[1]
}
