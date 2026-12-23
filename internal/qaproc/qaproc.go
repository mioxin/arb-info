// Package qaproc runs the real service binaries for the acceptance
// verifiers (cmd/*-verify).
package qaproc

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"syscall"
	"time"
)

const (
	readyWithin = 60 * time.Second
	stopWithin  = 15 * time.Second
)

// Process is one running service.
type Process struct {
	Name string
	Base string // http://host:port, once it listens

	cmd  *exec.Cmd
	done chan struct{} // closed when it has ended and its output is written
	err  error         // the exit error; read it after done
}

// Start runs a service binary with only PATH, HTTP_ADDR and env, and waits
// until it is ready. The service binds a port of the kernel's choice, so no
// one else can take the port first. Its output goes to out, one Write per
// line; out is closed when the process ends. The service must not leave
// children that hold its output open.
//
// A process that started is returned even when it does not become ready, so
// that the caller can inspect or stop it.
func Start(ctx context.Context, name, bin string, env []string, out io.WriteCloser) (*Process, error) {
	if err := ctx.Err(); err != nil {
		out.Close()
		return nil, err
	}
	cmd := exec.Command(bin)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HTTP_ADDR=127.0.0.1:0"}, env...)
	dieWithParent(cmd)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		out.Close()
		return nil, err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		out.Close()
		return nil, err
	}
	p := &Process{Name: name, cmd: cmd, done: make(chan struct{})}
	addr := make(chan string, 1)
	go func() {
		defer close(p.done)
		copyLines(out, pipe, addr)
		out.Close()
		p.err = cmd.Wait()
	}()
	return p, p.waitReady(ctx, addr)
}

// listening matches the line internal/service logs once it has its port.
var listening = regexp.MustCompile(` listening service=\S+ address=(\S+)`)

// copyLines copies in to out until in ends, and sends the address the
// service listens on to addr.
func copyLines(out io.Writer, in io.Reader, addr chan<- string) {
	r := bufio.NewReader(in)
	for found := false; ; {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			_, _ = out.Write(line) // keep reading, or the service would block
		}
		if !found {
			if m := listening.FindSubmatch(line); m != nil {
				found = true
				addr <- string(m[1])
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *Process) waitReady(ctx context.Context, addr <-chan string) error {
	ctx, cancel := context.WithTimeout(ctx, readyWithin)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	client := http.Client{Timeout: 2 * time.Second}
	state := "it does not listen"
	for {
		select {
		case a := <-addr:
			p.Base = "http://" + a
		case <-p.done:
			return fmt.Errorf("%s exited while it started: %v; see its log", p.Name, p.err)
		case <-ctx.Done():
			return fmt.Errorf("%s is not ready: %w: %s", p.Name, ctx.Err(), state)
		case <-tick.C:
			if p.Base == "" {
				continue
			}
			resp, err := client.Get(p.Base + "/ready")
			if err != nil {
				state = err.Error()
				continue
			}
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			state = fmt.Sprintf("/ready %d", resp.StatusCode)
		}
	}
}

// Exited waits up to timeout for the process to end on its own and returns
// its exit error; a zero timeout only checks.
func (p *Process) Exited(timeout time.Duration) (error, bool) {
	select {
	case <-p.done:
	case <-time.After(timeout):
		select {
		case <-p.done: // both were ready
		default:
			return nil, false
		}
	}
	return p.err, true
}

// PID is the process ID, for reading the usage of the process.
func (p *Process) PID() int { return p.cmd.Process.Pid }

// Signal sends a signal. A process stopped with SIGSTOP needs SIGCONT before
// Stop, which would otherwise wait and kill it.
func (p *Process) Signal(sig os.Signal) error { return p.cmd.Process.Signal(sig) }

// Stop ends the process and waits for it; nil and ended ones are fine.
func (p *Process) Stop() {
	if p == nil {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	if _, ok := p.Exited(stopWithin); !ok {
		log.Printf("%s ignored SIGTERM for %s; killing it", p.Name, stopWithin)
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}
