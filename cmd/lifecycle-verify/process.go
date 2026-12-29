package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mioxin/arb-info/internal/natsconn"
	"github.com/mioxin/arb-info/internal/qaproc"
)

var starts = map[string]int{}

// spawn returns the process even when it is not ready, so a caller that
// expects a crash can inspect it.
func (h *harness) spawn(ctx context.Context, name, bin string, extra []string) (*qaproc.Process, error) {
	starts[name]++
	logFile, err := os.Create(filepath.Join(h.env.evidence, fmt.Sprintf("%s-%d.log", name, starts[name])))
	if err != nil {
		return nil, err
	}
	env := append([]string{"TOPOLOGY_FILE=" + h.env.topology, "REDIS_URL=" + h.env.redisURL}, extra...)
	return qaproc.Start(ctx, name, bin, env, logFile)
}

func (h *harness) startEngine(ctx context.Context, extra []string) (*qaproc.Process, error) {
	env := append(h.env.nats.Env(natsconn.Engine), "POSTGRES_DSN="+h.env.engineDSN, "CONSUMER_ACK_WAIT=2s")
	return h.spawn(ctx, "arbitrage-engine", h.env.engineBin, append(env, extra...))
}

func (h *harness) startAPI(ctx context.Context) (*qaproc.Process, error) {
	return h.spawn(ctx, "api", h.env.apiBin, []string{"POSTGRES_DSN=" + h.env.apiDSN})
}
