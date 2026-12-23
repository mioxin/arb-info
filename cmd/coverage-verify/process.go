package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mioxin/arb-info/internal/lifecycle"
	"github.com/mioxin/arb-info/internal/qaproc"
)

// spawn starts a service; its output goes to <evidence>/<name>.log. The
// process is returned even when it does not become ready, so the caller can
// stop it.
func (h *harness) spawn(ctx context.Context, name, bin string, env []string) (*qaproc.Process, error) {
	logFile, err := os.Create(h.logPath(name))
	if err != nil {
		return nil, err
	}
	return qaproc.Start(ctx, name, bin, env, stampedLog{logFile})
}

func (h *harness) logPath(name string) string {
	return filepath.Join(h.env.evidence, name+".log")
}

const stampLayout = "2006-01-02T15:04:05.000000Z"

// stampedLog prefixes each line with its receive time: the services log
// with one-second resolution, and the consumer handoff check orders lines
// of two processes.
type stampedLog struct{ *os.File }

func (l stampedLog) Write(line []byte) (int, error) {
	if _, err := fmt.Fprintf(l.File, "%s %s", time.Now().UTC().Format(stampLayout), line); err != nil {
		return 0, err
	}
	return len(line), nil
}

type stampedLine struct {
	at   time.Time
	text string
}

// logLines returns the stamped lines of the process log from since on that
// contain every one of the given substrings.
func (h *harness) logLines(p *qaproc.Process, since time.Time, substrings ...string) ([]stampedLine, error) {
	path := h.logPath(p.Name)
	raw, err := os.ReadFile(path)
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
			return nil, fmt.Errorf("%s: unstamped line %q", path, line)
		}
		if !t.Before(since) {
			out = append(out, stampedLine{at: t, text: text})
		}
	}
	return out, nil
}

func containsAll(s string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

// status GETs a path of the service port and decodes a JSON body into v
// (when v is not nil).
func status(p *qaproc.Process, path string, v any) (int, error) {
	c := http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(p.Base + path)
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
func partitions(p *qaproc.Process) (lifecycle.Status, error) {
	var st lifecycle.Status
	code, err := status(p, "/v1/partitions", &st)
	if err == nil && code != http.StatusOK {
		err = fmt.Errorf("%s /v1/partitions %d", p.Name, code)
	}
	return st, err
}
