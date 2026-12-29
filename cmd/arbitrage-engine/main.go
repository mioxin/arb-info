package main

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/mioxin/arb-info/internal/lifecycle"
	"github.com/mioxin/arb-info/internal/partition"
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
			NATSSeed:    os.Getenv("NATS_NKEY_SEED"),
			PostgresDSN: os.Getenv("POSTGRES_DSN"),
			RedisURL:    os.Getenv("REDIS_URL"),
			Topology:    topo,
			Instance:    os.Getenv("ENGINE_INSTANCE"),
			AbandonOnce: os.Getenv("QA_ABANDON_ONCE"),
			// QA only: holds one partition's mutations back (qa-coverage).
			DelayPartition: os.Getenv("QA_DELAY_PARTITION"),
		}
		// Without a partitions file one instance owns every asset and the
		// consumer role.
		if path := os.Getenv("PARTITIONS_FILE"); path != "" {
			if opts.Instance == "" {
				return service.App{}, errors.New("ENGINE_INSTANCE is required with PARTITIONS_FILE")
			}
			if opts.Partitions, err = partition.LoadFile(path); err != nil {
				return service.App{}, err
			}
		}
		for name, d := range map[string]*time.Duration{
			"CONSUMER_ACK_WAIT": &opts.AckWait,
			"OWNERSHIP_GRACE":   &opts.Grace,
		} {
			if raw := os.Getenv(name); raw != "" {
				if *d, err = time.ParseDuration(raw); err != nil || *d <= 0 {
					return service.App{}, errors.New("invalid " + name)
				}
			}
		}
		eng, err := lifecycle.NewEngine(ctx, opts)
		if err != nil {
			return service.App{}, err
		}
		return service.App{Routes: eng.Routes(), Ready: eng.Ready, Metrics: eng.Metrics(), Run: eng.Run, Close: eng.Close}, nil
	})
}
