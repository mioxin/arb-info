package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mioxin/arb-info/internal/lifecycle"
)

// process is one service binary run by the harness. Its output goes to
// <evidence>/<name>.log, each line prefixed with the harness's receive
// time: the services log with one-second resolution, and the consumer
// handoff check orders lines of two processes.
type process struct {
	name    string
	base    string
	logPath string
	cmd     *exec.Cmd
	done    chan error
}

// spawn starts a binary with a fresh loopback HTTP address. The process is
// returned even when it does not become ready, so the caller can stop it.
func (h *harness) spawn(ctx context.Context, name, bin string, env []string) (*process, error) {
	addr, err := freeAddr()
	if err != nil {
		return nil, err
	}
	p := &process{name: name, base: "http://" + addr, logPath: filepath.Join(h.env.evidence, name+".log")}
	logFile, err := os.Create(p.logPath)
	if err != nil {
		return nil, err
	}
	out, err := p.pipe(bin, append([]string{"PATH=" + os.Getenv("PATH"), "HTTP_ADDR=" + addr}, env...))
	if err != nil {
		logFile.Close()
		return nil, err
	}
	go func() {
		stamp(out, logFile)
		out.Close()
		logFile.Close()
		p.done <- p.cmd.Wait()
	}()
	return p, p.waitReady(ctx, 60*time.Second)
}

// pipe starts the binary with stdout and stderr on one pipe; the reader
// ends when the process exits.
func (p *process) pipe(bin string, env []string) (io.ReadCloser, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer w.Close()
	p.cmd = exec.Command(bin)
	p.cmd.Env = env
	p.cmd.Stdout, p.cmd.Stderr = w, w
	dieWithParent(p.cmd)
	p.done = make(chan error, 1)
	if err := p.cmd.Start(); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// stamp copies lines, each prefixed with the receive time.
func stamp(in io.Reader, out io.Writer) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		fmt.Fprintf(out, "%s %s\n", time.Now().UTC().Format(stampLayout), sc.Text())
	}
}

const stampLayout = "2006-01-02T15:04:05.000000Z"

// logLines returns the stamped lines of the process log from since on that
// contain every one of the given substrings.
func (p *process) logLines(since time.Time, substrings ...string) ([]stampedLine, error) {
	raw, err := os.ReadFile(p.logPath)
	if err != nil {
		return nil, err
	}
	var out []stampedLine
	for _, line := range strings.Split(string(raw), "\n") {
		at, text, ok := strings.Cut(line, " ")
		if !ok || !containsAll(text, substrings) {
			continue
		}
		t, err := time.Parse(stampLayout, at)
		if err != nil {
			return nil, fmt.Errorf("%s: unstamped line %q", p.logPath, line)
		}
		if !t.Before(since) {
			out = append(out, stampedLine{at: t, text: text})
		}
	}
	return out, nil
}

type stampedLine struct {
	at   time.Time
	text string
}

func containsAll(s string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

func (p *process) waitReady(ctx context.Context, timeout time.Duration) error {
	return waitUntil(ctx, timeout, func() (bool, error) {
		if err, exited := p.exited(0); exited {
			return false, fmt.Errorf("%w: %s exited: %v", errFinal, p.name, err)
		}
		code, err := p.status("/ready", nil)
		return code == http.StatusOK, fmt.Errorf("%s /ready %d %v", p.name, code, err)
	})
}

// status GETs a path of the service port and decodes a JSON body into v
// (when v is not nil).
func (p *process) status(path string, v any) (int, error) {
	c := http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(p.base + path)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if v != nil && resp.StatusCode == http.StatusOK {
		return resp.StatusCode, json.NewDecoder(resp.Body).Decode(v)
	}
	return resp.StatusCode, nil
}

// partitions reads an engine's GET /v1/partitions.
func (p *process) partitions() (lifecycle.Status, error) {
	var st lifecycle.Status
	code, err := p.status("/v1/partitions", &st)
	if err == nil && code != http.StatusOK {
		err = fmt.Errorf("%s /v1/partitions %d", p.name, code)
	}
	return st, err
}

// exited reports whether the process ended within timeout; a zero
// timeout only checks.
func (p *process) exited(timeout time.Duration) (error, bool) {
	if timeout <= 0 {
		select {
		case err := <-p.done:
			p.done <- err
			return err, true
		default:
			return nil, false
		}
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case err := <-p.done:
		p.done <- err
		return err, true
	case <-t.C:
		return nil, false
	}
}

// stop ends the process with SIGTERM, then SIGKILL after 15 s.
func (p *process) stop() {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	if _, gone := p.exited(0); gone {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	if _, ok := p.exited(15 * time.Second); !ok {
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
