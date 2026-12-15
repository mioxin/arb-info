package main

import (
	"context"
	"fmt"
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
	done chan error
	log  *os.File
}

var starts = map[string]int{}

func (h *harness) spawn(ctx context.Context, name, bin string, extra []string) (*process, error) {
	addr, err := freeAddr()
	if err != nil {
		return nil, err
	}
	starts[name]++
	logFile, err := os.Create(filepath.Join(h.env.evidence, fmt.Sprintf("%s-%d.log", name, starts[name])))
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin)
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HTTP_ADDR=" + addr,
		"TOPOLOGY_FILE=" + h.env.topology,
		"REDIS_URL=" + h.env.redisURL,
	}, extra...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, err
	}
	p := &process{name: name, base: "http://" + addr, cmd: cmd, done: make(chan error, 1), log: logFile}
	go func() { p.done <- cmd.Wait(); logFile.Close() }()
	// The process is returned even when it is not ready, so a caller that
	// expects a crash can inspect it.
	return p, p.waitReady(ctx, 60*time.Second)
}

func (h *harness) startEngine(ctx context.Context, extra []string) (*process, error) {
	env := append([]string{
		"NATS_URL=" + h.env.natsURL,
		"POSTGRES_DSN=" + h.env.postgresDSN,
		"CONSUMER_ACK_WAIT=2s",
	}, extra...)
	return h.spawn(ctx, "arbitrage-engine", h.env.engineBin, env)
}

func (h *harness) startAPI(ctx context.Context) (*process, error) {
	return h.spawn(ctx, "api", h.env.apiBin, []string{"POSTGRES_DSN=" + h.env.postgresDSN})
}

func (p *process) waitReady(ctx context.Context, timeout time.Duration) error {
	err := waitUntil(ctx, timeout, func() (bool, error) {
		select {
		case err := <-p.done:
			p.done <- err
			return false, fmt.Errorf("%w: %s exited: %v", errFinal, p.name, err)
		default:
		}
		resp, err := http.Get(p.base + "/ready")
		if err != nil {
			return false, err
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK, fmt.Errorf("%s /ready %d", p.name, resp.StatusCode)
	})
	return err
}

// exited waits for the process to end on its own.
func (p *process) exited(timeout time.Duration) (error, bool) {
	select {
	case err := <-p.done:
		p.done <- err
		return err, true
	case <-time.After(timeout):
		return nil, false
	}
}

func (p *process) stop() {
	if p == nil {
		return
	}
	select {
	case err := <-p.done:
		p.done <- err
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	if _, ok := p.exited(10 * time.Second); !ok {
		_ = p.cmd.Process.Kill()
		p.exited(5 * time.Second)
	}
}

func freeAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.Addr().String(), nil
}
