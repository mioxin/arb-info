// Command wsclient follows the live signals of one view over the v1
// WebSocket stream with a platform key. It shows the client rules of the
// contract (docs/contracts/v1/README.md):
//
//   - the first frame is a snapshot; it replaces the whole local view;
//   - a change applies only at the next integer cursor of the same epoch;
//     an older or repeated cursor is ignored; a skipped cursor or another
//     epoch needs a new snapshot, so the client reconnects;
//   - a view change (another preset or size) is a new subscription that
//     starts from its own snapshot;
//   - close code 4401 (access revoked) is final; 1011 (access
//     unverifiable), a dropped connection, a 429 or a 503 is retried with
//     jittered exponential backoff, which starts after the Retry-After of
//     the answer;
//   - filters the server does not offer (here: base asset, minimum net
//     profit) are applied by the client to the view it receives.
//
// Usage:
//
//	ARB_API_KEY=arbk_... go run ./docs/api/examples/wsclient \
//	    -url http://127.0.0.1:8080 -preset demo-preset-1 -size 100 [-asset synthetic:BTC] [-min-net 0.5]
//
// Typing "view <preset> <size>" on standard input switches the view. Every
// event is printed as one line.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/big"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Close codes of the stream.
const (
	closeAccessRevoked      = 4401
	closeAccessUnverifiable = websocket.StatusInternalError // 1011
)

type view struct{ preset, size string }

type signalJSON struct {
	EpisodeID      string `json:"episode_id"`
	Revision       int64  `json:"revision"`
	ExpiresAtMS    int64  `json:"expires_at_ms"`
	NetProfitQuote string `json:"net_profit_quote"`
	Buy            struct {
		Venue       string `json:"venue"`
		BaseAssetID string `json:"base_asset_id"`
	} `json:"buy"`
	Sell struct {
		Venue string `json:"venue"`
	} `json:"sell"`
}

type frame struct {
	Type    string            `json:"type"`
	Epoch   string            `json:"epoch"`
	Cursor  int64             `json:"cursor"`
	Signals []json.RawMessage `json:"signals"`
	Change  json.RawMessage   `json:"change"`
}

type mutation struct {
	Type      string          `json:"type"`
	Signal    json.RawMessage `json:"signal"`
	EpisodeID string          `json:"episode_id"`
	Revision  int64           `json:"revision"`
}

// errResnapshot ends a connection whose state can no longer be trusted.
var errResnapshot = errors.New("resnapshot")

// errRevoked is final: the key no longer grants access.
var errRevoked = errors.New("access revoked")

// refusedError is a limit or an outage: the server takes no stream before
// retryAfter.
type refusedError struct {
	status     int
	retryAfter time.Duration
}

func (e *refusedError) Error() string {
	return fmt.Sprintf("HTTP %d, retry after %s", e.status, e.retryAfter)
}

type client struct {
	base   *url.URL
	key    string
	asset  string
	minNet *big.Rat

	epoch   string
	cursor  int64
	signals map[string]signalJSON
}

func main() {
	rawURL := flag.String("url", "http://127.0.0.1:8080", "API base URL")
	preset := flag.String("preset", "", "preset_version (empty: the key owner's saved view)")
	size := flag.String("size", "", "requested_quote (empty: the key owner's saved view)")
	asset := flag.String("asset", "", "client-side filter: base asset ID")
	minNet := flag.String("min-net", "", "client-side filter: minimum net_profit_quote")
	flag.Parse()

	key := os.Getenv("ARB_API_KEY")
	if key == "" {
		log.Fatal("set ARB_API_KEY to a platform key (arbk_...)")
	}
	base, err := url.Parse(*rawURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") {
		log.Fatalf("-url must be an http or https URL")
	}
	c := &client{base: base, key: key, asset: *asset}
	if *minNet != "" {
		r, ok := new(big.Rat).SetString(*minNet)
		if !ok {
			log.Fatalf("-min-net %q is not a decimal", *minNet)
		}
		c.minNet = r
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	views := make(chan view)
	go readViews(views)
	if err := c.run(ctx, view{*preset, *size}, views); err != nil {
		fmt.Printf("stopped: %v\n", err)
		if errors.Is(err, errRevoked) {
			os.Exit(2)
		}
	}
}

// readViews turns "view <preset> <size>" lines into view changes.
func readViews(views chan<- view) {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 3 && f[0] == "view" {
			views <- view{f[1], f[2]}
		}
	}
}

// run keeps one subscription open, reconnecting with backoff, until ctx
// ends or access is revoked.
func (c *client) run(ctx context.Context, v view, views <-chan view) error {
	failures := 0
	for {
		connCtx, cancel := context.WithCancel(ctx)
		changed := make(chan view, 1)
		watcherDone := make(chan struct{})
		go func() {
			defer close(watcherDone)
			select {
			case nv := <-views:
				changed <- nv
				cancel()
			case <-connCtx.Done():
			}
		}()
		started := time.Now()
		err := c.follow(connCtx, v)
		cancel()
		// The watcher may hold a view change it received just as follow
		// returned: wait for it, so the change is not lost.
		<-watcherDone
		select {
		case nv := <-changed:
			fmt.Printf("view change %s/%s -> %s/%s: new snapshot\n", v.preset, v.size, nv.preset, nv.size)
			v, failures = nv, 0
			continue
		default:
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, errRevoked):
			return err
		case errors.Is(err, errResnapshot):
			failures = 0 // the server is healthy; reconnect at once
			continue
		}
		if time.Since(started) > time.Minute {
			failures = 0 // a long healthy connection resets the backoff
		}
		wait := backoff(failures)
		if r, ok := errors.AsType[*refusedError](err); ok {
			wait += r.retryAfter
		}
		failures++
		fmt.Printf("reconnect in %s after: %v\n", wait.Round(time.Millisecond), err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case nv := <-views:
			// A new view needs no wait: it is a new subscription.
			fmt.Printf("view change %s/%s -> %s/%s: new snapshot\n", v.preset, v.size, nv.preset, nv.size)
			v, failures = nv, 0
		case <-time.After(wait):
		}
	}
}

// backoff is full-jitter exponential backoff: a random wait up to
// 500 ms * 2^n, capped at 30 s, so clients do not reconnect in step after
// an outage.
func backoff(n int) time.Duration {
	ceiling := min(500*time.Millisecond<<min(n, 6), 30*time.Second)
	return time.Duration(rand.Int64N(int64(ceiling))) + 100*time.Millisecond
}

// follow opens one subscription and applies its frames until it ends.
func (c *client) follow(ctx context.Context, v view) error {
	u := *c.base
	u.Path = strings.TrimSuffix(u.Path, "/") + "/v1/stream"
	q := url.Values{}
	if v.preset != "" {
		q.Set("preset_version", v.preset)
	}
	if v.size != "" {
		q.Set("requested_quote", v.size)
	}
	u.RawQuery = q.Encode()
	// The key goes only in the Authorization header, never in the URL.
	header := http.Header{"Authorization": {"Bearer " + c.key}}
	conn, resp, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		if resp == nil {
			return err
		}
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("%w: HTTP %d", errRevoked, resp.StatusCode)
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			// Without a usable header the backoff alone decides. A number too
			// large for an int reads as the largest one, so it waits a minute
			// like every other long wait.
			seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			return &refusedError{status: resp.StatusCode, retryAfter: time.Duration(min(max(0, seconds), 60)) * time.Second}
		}
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(16 << 20) // a snapshot carries the whole view

	c.epoch, c.cursor, c.signals = "", 0, nil
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			switch websocket.CloseStatus(err) {
			case closeAccessRevoked:
				fmt.Printf("closed code=4401 (access revoked)\n")
				return errRevoked
			case closeAccessUnverifiable:
				fmt.Printf("closed code=1011 (access unverifiable)\n")
			}
			return err
		}
		var f frame
		if err := json.Unmarshal(data, &f); err != nil {
			return fmt.Errorf("decode frame: %w", err)
		}
		if err := c.apply(f); err != nil {
			conn.Close(websocket.StatusNormalClosure, "resnapshot")
			return err
		}
	}
}

// apply enforces the cursor and epoch rules.
func (c *client) apply(f frame) error {
	switch f.Type {
	case "stream.snapshot.v1":
		// A snapshot (the first frame, or a replacement after the server
		// lost continuity) replaces everything.
		c.epoch, c.cursor, c.signals = f.Epoch, f.Cursor, map[string]signalJSON{}
		for _, raw := range f.Signals {
			var s signalJSON
			if err := json.Unmarshal(raw, &s); err != nil {
				return fmt.Errorf("decode signal: %w", err)
			}
			c.signals[s.EpisodeID] = s
		}
		fmt.Printf("snapshot epoch=%s cursor=%d signals=%d shown=%d\n", c.epoch, c.cursor, len(c.signals), c.shown())
	case "stream.change.v1":
		switch {
		case c.signals == nil:
			return fmt.Errorf("%w: change before snapshot", errResnapshot)
		case f.Epoch != c.epoch:
			fmt.Printf("resnapshot reason=epoch %s -> %s\n", c.epoch, f.Epoch)
			return errResnapshot
		case f.Cursor <= c.cursor:
			return nil // repeated or older: already applied
		case f.Cursor > c.cursor+1:
			fmt.Printf("resnapshot reason=gap cursor %d -> %d\n", c.cursor, f.Cursor)
			return errResnapshot
		}
		c.cursor = f.Cursor
		var m mutation
		if err := json.Unmarshal(f.Change, &m); err != nil {
			return fmt.Errorf("decode change: %w", err)
		}
		switch m.Type {
		case "signal.upsert.v1":
			var s signalJSON
			if err := json.Unmarshal(m.Signal, &s); err != nil {
				return fmt.Errorf("decode signal: %w", err)
			}
			c.signals[s.EpisodeID] = s
			fmt.Printf("change cursor=%d upsert episode=%s revision=%d shown=%t\n", f.Cursor, s.EpisodeID, s.Revision, c.keep(s))
		case "signal.withdraw.v1":
			// Withdrawals are terminal.
			delete(c.signals, m.EpisodeID)
			fmt.Printf("change cursor=%d withdraw episode=%s revision=%d\n", f.Cursor, m.EpisodeID, m.Revision)
		}
	}
	return nil
}

// keep applies the client-side filters and the signal's own expiry. A
// precise client measures its offset to the server once with GET /v1/clock.
func (c *client) keep(s signalJSON) bool {
	if s.ExpiresAtMS < time.Now().UnixMilli() {
		return false
	}
	if c.asset != "" && s.Buy.BaseAssetID != c.asset {
		return false
	}
	if c.minNet != nil {
		net, ok := new(big.Rat).SetString(s.NetProfitQuote)
		if !ok || net.Cmp(c.minNet) < 0 {
			return false
		}
	}
	return true
}

func (c *client) shown() int {
	n := 0
	for _, s := range c.signals {
		if c.keep(s) {
			n++
		}
	}
	return n
}
