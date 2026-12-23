package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mioxin/arb-info/internal/access"
)

// examples runs the published examples as an integrator would: with a
// platform key and nothing else in the environment.
func (h *harness) examples(ctx context.Context) (string, error) {
	u, err := h.member(ctx, "examples", access.RoleMember, access.GrantAPI)
	if err != nil {
		return "", err
	}
	var key struct {
		ID     string `json:"key_id"`
		Secret string `json:"secret"`
	}
	err = h.api(ctx, u, "POST", "/v1/keys", map[string]any{"name": "examples", "scopes": []string{access.ScopeRead, access.ScopeSettings}},
		&key, http.StatusCreated)
	if err != nil {
		return "", err
	}
	if err := h.secret("api-key", key.Secret); err != nil {
		return "", err
	}
	if err := h.restExample(ctx, key.Secret); err != nil {
		return "", fmt.Errorf("rest.sh: %w", err)
	}
	stream, err := h.streamExample(ctx, u, key.ID, key.Secret)
	if err != nil {
		return "", fmt.Errorf("wsclient: %w", err)
	}
	return "rest.sh printed every section and saved the view fee-high/100; wsclient: " + stream, nil
}

// restOutput is what rest.sh must print, in this order.
var restOutput = regexp.MustCompile(`^== presets
(?:\S+ sizes=100,500 quote=synthetic:USDT fees=.+ reviewed=\d{4}-\d\d-\d\d
){2}== snapshot (fee-\w+)/100
epoch=\S+ cursor=\d+ signals=[1-9]\d*
(?:  \S+ rev=\d+ net=[\d.]+ expires_at_ms=\d+
)+== history of fee-\w+/100, newest first, 3 pages of 2
(?:page \d: 2 changes
(?:  signal\.\w+\.v1 \S+ rev=\d+
){2}){3}== history of the last hour
[1-9]\d* changes, more=(?:true|false)
== settings
saved view: fee-low/100
saved view now: fee-high/100
$`)

func (h *harness) restExample(ctx context.Context, key string) error {
	cmd := exec.CommandContext(ctx, "bash", "docs/api/examples/rest.sh")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "ARB_API_KEY=" + key, "ARB_BASE_URL=" + h.env.apiURL,
		"ARB_SETTINGS_PRESET=" + feeHigh, "ARB_SETTINGS_SIZE=" + size}
	out, err := cmd.CombinedOutput()
	if err := errors.Join(err, h.keep("example-rest.log", out)); err != nil {
		return err
	}
	if !restOutput.Match(out) {
		return errors.New("unexpected output; see example-rest.log")
	}
	return nil
}

// keep writes evidence.
func (h *harness) keep(name string, data []byte) error {
	return os.WriteFile(filepath.Join(h.env.evidence, name), data, 0o644)
}

// revokedWithin is the contract's bound for closing the stream of a revoked
// key.
const revokedWithin = 5 * time.Second

// streamExample follows fee-low, switches to fee-high and then revokes the
// key.
func (h *harness) streamExample(ctx context.Context, u user, keyID, key string) (_ string, err error) {
	low, err := h.signal(ctx, u, feeLow)
	if err != nil {
		return "", err
	}
	high, err := h.signal(ctx, u, feeHigh)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // ends the client after a failure
	var out transcript
	cmd := exec.CommandContext(ctx, filepath.Join(h.env.bin, "wsclient"), "-url", h.env.apiURL, "-preset", feeLow, "-size", size)
	cmd.Env = []string{"ARB_API_KEY=" + key}
	cmd.Stdout, cmd.Stderr = &out, &out
	input, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	defer func() { err = errors.Join(err, h.keep("example-wsclient.log", []byte(out.String()))) }()

	// The ETH route's episode of the view shows whose changes arrive.
	follows := func(what, episode string) error {
		return waitUntil(ctx, alertWithin, what, func() error {
			if n := strings.Count(out.String(), " upsert episode="+episode+" "); n < 3 {
				return fmt.Errorf("%d changes of its ETH signal", n)
			}
			return nil
		})
	}
	if err := follows("the client follows fee-low", low.EpisodeID); err != nil {
		return "", err
	}
	if _, err := fmt.Fprintf(input, "view %s %s\n", feeHigh, size); err != nil {
		return "", err
	}
	if err := follows("the client follows fee-high", high.EpisodeID); err != nil {
		return "", err
	}
	if err := h.api(ctx, u, "DELETE", "/v1/keys/"+keyID, nil, nil, http.StatusNoContent); err != nil {
		return "", err
	}
	revoked := time.Now()
	select {
	case err = <-ended:
	case <-time.After(revokedWithin):
		return "", fmt.Errorf("still running %s after the revocation", revokedWithin)
	}
	closed := time.Since(revoked)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 {
		return "", fmt.Errorf("ended with %v, want the exit code 2 of a revoked key", err)
	}
	before, after, err := readStream(out.String(), low.EpisodeID, high.EpisodeID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("a snapshot and %d changes of fee-low, a new snapshot and %d changes of fee-high after the view change, 4401 and exit code 2 within %d ms of the revocation",
		before, after, closed.Milliseconds()), nil
}

var (
	snapshotLine = regexp.MustCompile(`^snapshot epoch=\S+ cursor=(\d+) signals=[1-9]\d* shown=[1-9]\d*$`)
	changeLine   = regexp.MustCompile(`^change cursor=(\d+) (?:upsert|withdraw) episode=(\S+) revision=\d+`)
)

const (
	viewChangeLine = "view change " + feeLow + "/" + size + " -> " + feeHigh + "/" + size + ": new snapshot"
	revokedLines   = "closed code=4401 (access revoked)\nstopped: access revoked\n"
)

// readStream checks the whole output of wsclient: per view one snapshot and
// then changes at consecutive cursors, none of the other view's ETH episode,
// and the revocation at the end. It returns the changes per view.
func readStream(out, lowEpisode, highEpisode string) (low, high int, err error) {
	views, ok := strings.CutSuffix(out, revokedLines)
	if !ok {
		return 0, 0, errors.New("the output does not end with the revocation")
	}
	first, second, ok := strings.Cut(views, viewChangeLine+"\n")
	if !ok {
		return 0, 0, errors.New("no view change in the output")
	}
	if low, err = readView(first, highEpisode); err != nil {
		return 0, 0, fmt.Errorf("fee-low: %w", err)
	}
	if high, err = readView(second, lowEpisode); err != nil {
		return 0, 0, fmt.Errorf("fee-high: %w", err)
	}
	return low, high, nil
}

func readView(out, foreign string) (changes int, err error) {
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	m := snapshotLine.FindStringSubmatch(lines[0])
	if m == nil {
		return 0, fmt.Errorf("it starts with %q, not a snapshot with signals", lines[0])
	}
	cursor, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, err
	}
	for _, line := range lines[1:] {
		m := changeLine.FindStringSubmatch(line)
		if m == nil {
			return 0, fmt.Errorf("unexpected line %q", line)
		}
		if cursor++; m[1] != strconv.FormatInt(cursor, 10) {
			return 0, fmt.Errorf("cursor %s where %d is next", m[1], cursor)
		}
		if m[2] == foreign {
			return 0, errors.New("a change of the other view")
		}
	}
	return len(lines) - 1, nil
}

// transcript collects a program's output while it is read.
type transcript struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (t *transcript) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.Write(p)
}

func (t *transcript) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}
