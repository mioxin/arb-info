package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/mioxin/arb-info/internal/api"
	"github.com/mioxin/arb-info/internal/projection"
	"github.com/mioxin/arb-info/internal/topology"
)

// API is the running read side of one API replica.
type API struct {
	rdb    *redis.Client
	mirror *projection.Mirror
	server *api.Server
}

// NewAPI builds the mirror over Redis and the HTTP surface that validates
// views against the topology.
func NewAPI(redisURL string, topo topology.Config, logger *slog.Logger) (*API, error) {
	if logger == nil {
		logger = slog.Default()
	}
	ropts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, errors.New("lifecycle: invalid Redis URL")
	}
	rdb := redis.NewClient(ropts)
	store, err := projection.NewRedis(rdb, projection.RedisConfig{FenceTTL: time.Hour, LogLength: 10_000})
	if err != nil {
		_ = rdb.Close()
		return nil, err
	}
	now := func() int64 { return time.Now().UnixMilli() }
	mirror := projection.NewMirror(store, projection.MirrorConfig{
		Block: 2 * time.Second, Retry: 500 * time.Millisecond, SubscriberBuffer: 256, Now: now, Logger: logger,
	})
	resolve := func(preset, size string) (string, error) {
		v, err := topo.Resolve(preset, size)
		if err != nil {
			return "", err
		}
		return v.Key(), nil
	}
	return &API{rdb: rdb, mirror: mirror, server: api.NewServer(mirror, resolve, now)}, nil
}

// Handler serves /v1/signals and /v1/stream.
func (a *API) Handler() http.Handler { return a.server.Handler() }

// Ready reports whether the mirror holds a projection epoch.
func (a *API) Ready() bool { return a.mirror.Ready() }

// Run keeps the mirror synchronized until ctx ends.
func (a *API) Run(ctx context.Context) error { return a.mirror.Run(ctx) }

// Close releases the Redis client.
func (a *API) Close() { _ = a.rdb.Close() }
