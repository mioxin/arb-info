package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// process is one service binary run by the harness.
type process struct {
	name string
	base string
	cmd  *exec.Cmd
	done chan struct{} // closed when it has ended
}

// spawn starts a service with only the given environment and waits until it
// is ready. Its log is evidence.
func (h *harness) spawn(ctx context.Context, name string, vars ...string) (*process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err // the run is over
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	addr := l.Addr().String()
	l.Close()
	h.starts[name]++
	logFile, err := os.Create(filepath.Join(h.env.evidence, fmt.Sprintf("verify-%s-%d.log", name, h.starts[name])))
	if err != nil {
		return nil, err
	}
	defer logFile.Close() // the process has its own descriptor
	cmd := exec.Command(filepath.Join(h.env.bin, name))
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HTTP_ADDR=" + addr, "NATS_URL=" + h.env.natsURL}, vars...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &process{name: name, base: "http://" + addr, cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(p.done) }()
	if err := p.waitReady(ctx); err != nil {
		p.stop()
		return nil, err
	}
	return p, nil
}

func (p *process) waitReady(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client := http.Client{Timeout: 2 * time.Second}
	err := waitUntil(ctx, 60*time.Second, p.name+" is ready", func() error {
		if p.ended() {
			cancel()
			return errors.New("it ended")
		}
		resp, err := client.Get(p.base + "/ready")
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("/ready %d", resp.StatusCode)
		}
		return nil
	})
	if err != nil && p.ended() {
		return fmt.Errorf("%s ended while it started; see its log", p.name)
	}
	return err
}

func (p *process) ended() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// stop ends the process and waits for it; nil and ended ones are fine.
func (p *process) stop() {
	if p == nil {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(15 * time.Second):
		log.Printf("%s ignored SIGTERM for 15 s; killing it", p.name)
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func (h *harness) startEngine(ctx context.Context, topology string) (err error) {
	h.engine, err = h.spawn(ctx, "arbitrage-engine",
		"REDIS_URL="+h.env.redisURL, "TOPOLOGY_FILE="+topology, "POSTGRES_DSN="+h.env.appDSN)
	return err
}

func (h *harness) startNotifier(ctx context.Context) (err error) {
	h.notifier, err = h.spawn(ctx, "notifier",
		"POSTGRES_DSN="+h.env.notifierDSN, "TELEGRAM_BOT_TOKEN_FILE="+h.env.tokenFile,
		"TELEGRAM_API_URL="+h.env.telegramURL, "TELEGRAM_ALLOW_INSECURE_API_URL=1", "WEB_BASE_URL="+h.env.webURL)
	return err
}

// restartEngine replaces the engine. The new one owns the partitions under
// a new epoch, so every opportunity becomes a new episode.
func (h *harness) restartEngine(ctx context.Context, topology string) error {
	h.engine.stop()
	return h.startEngine(ctx, topology)
}
