package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/api"
	"github.com/mioxin/arb-info/internal/api/apidb"
	"github.com/mioxin/arb-info/internal/notify/notifyapi"
	"github.com/mioxin/arb-info/internal/projection"
	"github.com/mioxin/arb-info/internal/topology"
)

// APIConfig configures one API replica.
type APIConfig struct {
	RedisURL    string
	PostgresDSN string
	Topology    topology.Config
	// TrustedProxies is a comma-separated CIDR list whose X-Forwarded-For
	// hops are believed when finding the client address.
	TrustedProxies string
	// AuthPerMinute limits login and registration per client address
	// (default 5 a minute, burst 5).
	AuthPerMinute   int
	InsecureCookies bool
	// TelegramBotUsername is the bot that binding links open; empty
	// disables issuing them.
	TelegramBotUsername string
	Logger              *slog.Logger
}

// API is the running read side of one API replica: the projection mirror
// behind the access checks.
type API struct {
	rdb     *redis.Client
	pool    *pgxpool.Pool
	sweep   *pgxpool.Pool
	logs    *pgxpool.Pool // signal history and notify deliveries
	mirror  *projection.Mirror
	streams *access.Streams
	server  *api.Server
	svc     *access.Service
	notify  *notifyapi.API
	refused *prometheus.CounterVec
	handler http.Handler
	logger  *slog.Logger
}

// NewAPI builds the mirror over Redis, the access service over PostgreSQL
// and the HTTP surface that validates views against the topology.
func NewAPI(ctx context.Context, cfg APIConfig) (*API, error) {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	clientIP, err := access.NewClientIP(cfg.TrustedProxies, logger)
	if err != nil {
		return nil, errors.New("lifecycle: invalid trusted proxy list")
	}
	ropts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return nil, errors.New("lifecycle: invalid Redis URL")
	}
	// An empty DSN would parse and fall back to libpq defaults; the API
	// cannot authenticate anyone without its database, so fail at start.
	pcfg, err := pgxpool.ParseConfig(cfg.PostgresDSN)
	if cfg.PostgresDSN == "" || err != nil {
		return nil, errors.New("lifecycle: invalid PostgreSQL DSN")
	}
	catalog, err := api.NewCatalog(cfg.Topology)
	if err != nil {
		return nil, err
	}
	pcfg.MaxConns = 8
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, err
	}
	// The stream sweep has its own connection, so request load cannot
	// starve it into closing healthy streams.
	scfg := pcfg.Copy()
	scfg.MaxConns = 1
	sweep, err := pgxpool.NewWithConfig(ctx, scfg)
	if err != nil {
		pool.Close()
		return nil, err
	}
	logs, err := pgxpool.NewWithConfig(ctx, api.LogPoolConfig(pcfg))
	if err != nil {
		pool.Close()
		sweep.Close()
		return nil, err
	}
	notify, err := notifyapi.New(notifyapi.Config{
		Pool: pool, DeliveryReads: logs, Topology: cfg.Topology, BotUsername: cfg.TelegramBotUsername, Logger: logger,
	})
	if err != nil {
		pool.Close()
		sweep.Close()
		logs.Close()
		return nil, err
	}
	rdb := redis.NewClient(ropts)
	store, err := projection.NewRedis(rdb, projection.RedisConfig{FenceTTL: time.Hour, LogLength: 10_000})
	if err != nil {
		_ = rdb.Close()
		pool.Close()
		sweep.Close()
		logs.Close()
		return nil, err
	}
	now := func() int64 { return time.Now().UnixMilli() }
	mirror := projection.NewMirror(store, projection.MirrorConfig{
		Block: 2 * time.Second, Retry: 500 * time.Millisecond, SubscriberBuffer: 256, Now: now, Logger: logger,
	})
	topo := cfg.Topology
	resolve := func(preset, size string) (string, error) {
		v, err := topo.Resolve(preset, size)
		if err != nil {
			return "", err
		}
		return v.Key(), nil
	}
	authPerMinute := cfg.AuthPerMinute
	if authPerMinute <= 0 {
		authPerMinute = 5
	}
	svc := access.NewService(pool, access.Config{})
	streams := access.NewStreams(sweep, access.StreamsConfig{Logger: logger})
	server := api.NewServer(mirror, resolve, now)
	refused := access.NewRefused()
	handler := access.Handler(access.HTTPConfig{
		Service: svc, Streams: streams, ClientIP: clientIP, Refused: refused,
		AuthLimit: access.NewLimiter(time.Minute/time.Duration(authPerMinute), authPerMinute),
		KeyLimit:  access.NewLimiter(6*time.Second, 10),
		// Ten failed logins per username and client, then one more every 90 s.
		LoginFailures:   access.NewLimiter(90*time.Second, 10),
		InsecureCookies: cfg.InsecureCookies,
		ResolveView: func(preset, size string) (string, string, error) {
			v, err := topo.Resolve(preset, size)
			return v.PresetVersion, v.RequestedQuote, err
		},
		Logger: logger,
	}, slices.Concat(server.Routes(),
		api.ReadRoutes(catalog, api.NewHistory(apidb.New(logs), logger), now), notify.Routes())...)
	return &API{
		rdb: rdb, pool: pool, sweep: sweep, logs: logs, mirror: mirror, streams: streams,
		server: server, svc: svc, notify: notify, refused: refused, handler: handler, logger: logger,
	}, nil
}

// Handler serves the access endpoints and the guarded read and notify
// endpoints.
func (a *API) Handler() http.Handler { return a.handler }

// Ready reports whether the mirror holds a projection epoch.
func (a *API) Ready() bool { return a.mirror.Ready() }

// Run keeps the mirror synchronized, re-validates open streams and purges
// long-expired credentials, binding tokens and deleted rules until ctx
// ends.
func (a *API) Run(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return a.mirror.Run(ctx) })
	g.Go(func() error { return a.streams.Run(ctx) })
	g.Go(func() error {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			if err := a.svc.Housekeep(ctx); err != nil && ctx.Err() == nil {
				a.logger.Warn("access housekeeping failed", "error", err)
			}
			if err := a.notify.Housekeep(ctx); err != nil && ctx.Err() == nil {
				a.logger.Warn("notify housekeeping failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
			}
		}
	})
	return g.Wait()
}

// Close releases the Redis client and the PostgreSQL pool.
func (a *API) Close() {
	_ = a.rdb.Close()
	a.pool.Close()
	a.sweep.Close()
	a.logs.Close()
}
