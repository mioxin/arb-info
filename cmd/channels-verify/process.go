package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mioxin/arb-info/internal/natsconn"
	"github.com/mioxin/arb-info/internal/qaproc"
)

// spawn starts a service of the stand's build and waits until it is ready.
// Its log is evidence.
func (h *harness) spawn(ctx context.Context, name string, env ...string) (*qaproc.Process, error) {
	h.starts[name]++
	logFile, err := os.Create(filepath.Join(h.env.evidence, fmt.Sprintf("verify-%s-%d.log", name, h.starts[name])))
	if err != nil {
		return nil, err
	}
	p, err := qaproc.Start(ctx, name, filepath.Join(h.env.bin, name), env, logFile)
	if err != nil {
		p.Stop()
		return nil, err
	}
	return p, nil
}

func (h *harness) startEngine(ctx context.Context, topology string) (err error) {
	h.engine, err = h.spawn(ctx, "arbitrage-engine", append(h.env.nats.Env(natsconn.Engine),
		"REDIS_URL="+h.env.redisURL, "TOPOLOGY_FILE="+topology, "POSTGRES_DSN="+h.env.engineDSN)...)
	return err
}

// startNotifier starts one more notifier that reaches the Telegram double at
// telegramURL; the caller stops it.
func (h *harness) startNotifier(ctx context.Context, telegramURL string) (*qaproc.Process, error) {
	return h.startNotifierOf(ctx, h.env.tokenFile, telegramURL)
}

// startNotifierOf starts a notifier for the bot of a token file.
func (h *harness) startNotifierOf(ctx context.Context, tokenFile, telegramURL string) (*qaproc.Process, error) {
	return h.spawn(ctx, "notifier", append(h.env.nats.Env(natsconn.Notifier),
		"POSTGRES_DSN="+h.env.notifierDSN, "TELEGRAM_BOT_TOKEN_FILE="+tokenFile,
		"TELEGRAM_API_URL="+telegramURL, "TELEGRAM_ALLOW_INSECURE_API_URL=1", "WEB_BASE_URL="+h.env.webURL)...)
}

// restartEngine replaces the engine. The new one owns the partitions under
// a new epoch, so every opportunity becomes a new episode.
func (h *harness) restartEngine(ctx context.Context, topology string) error {
	h.engine.Stop()
	return h.startEngine(ctx, topology)
}
