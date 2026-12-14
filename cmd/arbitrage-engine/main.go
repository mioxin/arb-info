package main

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/mioxin/arb-info/internal/lifecycle"
	"github.com/mioxin/arb-info/internal/service"
	"github.com/mioxin/arb-info/internal/topology"
)

func main() {
	service.MainApp("arbitrage-engine", func(ctx context.Context) (service.App, error) {
		topo, err := topology.Load(os.Getenv("TOPOLOGY_FILE"))
		if err != nil {
			return service.App{}, err
		}
		opts := lifecycle.EngineOptions{
			NATSURL:     os.Getenv("NATS_URL"),
			PostgresDSN: os.Getenv("POSTGRES_DSN"),
			RedisURL:    os.Getenv("REDIS_URL"),
			Topology:    topo,
			AbandonOnce: os.Getenv("QA_ABANDON_ONCE"),
		}
		if raw := os.Getenv("CONSUMER_ACK_WAIT"); raw != "" {
			if opts.AckWait, err = time.ParseDuration(raw); err != nil {
				return service.App{}, errors.New("invalid CONSUMER_ACK_WAIT")
			}
		}
		eng, err := lifecycle.NewEngine(ctx, opts)
		if err != nil {
			return service.App{}, err
		}
		return service.App{Ready: eng.Ready, Run: eng.Run, Close: eng.Close}, nil
	})
}
