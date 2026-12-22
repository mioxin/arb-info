package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"

	"github.com/coder/websocket"

	"github.com/mioxin/arb-info/internal/access"
	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/signals"
)

// view collects every revision of the ETH route that /v1/stream sends for
// one preset. GET /v1/signals serves only the current revision, and history
// keeps only some of them, so neither can be asked for the revision of an
// alert afterwards.
type view struct {
	preset string
	mu     sync.Mutex
	seen   map[int64]engine.Signal // by revision
	err    error                   // why the stream ended
}

// watch follows the view until ctx ends.
func (h *harness) watch(ctx context.Context, u user, preset string) (*view, error) {
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.env.apiURL, "http")+
		"/v1/stream?preset_version="+preset+"&requested_quote="+size,
		&websocket.DialOptions{HTTPHeader: http.Header{"Cookie": {access.SecureCookie + "=" + u.session}}})
	if err != nil {
		return nil, errors.New("the stream refused the connection")
	}
	conn.SetReadLimit(1 << 22)
	v := &view{preset: preset, seen: map[int64]engine.Signal{}}
	go func() {
		defer conn.CloseNow()
		for {
			_, raw, err := conn.Read(ctx)
			if err == nil {
				err = v.add(raw)
			}
			if err != nil {
				v.mu.Lock()
				v.err = err
				v.mu.Unlock()
				return
			}
		}
	}()
	return v, nil
}

func (v *view) add(raw []byte) error {
	var frame struct {
		Signals []engine.Signal `json:"signals"` // stream.snapshot.v1
		Change  json.RawMessage `json:"change"`  // stream.change.v1
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		return err
	}
	if frame.Change != nil {
		ev, err := signals.Decode(frame.Change)
		if err != nil {
			return err
		}
		if ev.Upsert != nil {
			frame.Signals = append(frame.Signals, ev.Upsert.Signal)
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, s := range frame.Signals {
		if s.Buy.BaseAssetID == eth {
			v.seen[s.Revision] = s
		}
	}
	return nil
}

// await waits for a revision: an alert or a REST answer may come before the
// same revision has come through the stream.
func (v *view) await(ctx context.Context, episode string, n int64) (s engine.Signal, err error) {
	err = waitUntil(ctx, alertWithin, "the stream has the revision", func() (err error) {
		s, err = v.revision(episode, n)
		return err
	})
	return s, err
}

// revision is one received revision of an episode.
func (v *view) revision(episode string, n int64) (engine.Signal, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if s, ok := v.seen[n]; ok && s.EpisodeID == episode {
		return s, nil
	}
	return engine.Signal{}, fmt.Errorf("%s: revision %d of %s was not received (stream error: %v)", v.preset, n, episode, v.err)
}

// equalsREST waits until GET /v1/signals serves a later revision than after
// and compares it with the same revision of the stream.
func (h *harness) equalsREST(ctx context.Context, u user, v *view, after int64) (engine.Signal, error) {
	var rest engine.Signal
	err := waitUntil(ctx, alertWithin, "REST has a later revision", func() (err error) {
		if rest, err = h.signal(ctx, u, v.preset); err == nil && rest.Revision <= after {
			err = fmt.Errorf("%s is at revision %d", v.preset, rest.Revision)
		}
		return err
	})
	if err != nil {
		return rest, err
	}
	streamed, err := v.await(ctx, rest.EpisodeID, rest.Revision)
	if err == nil && !reflect.DeepEqual(rest, streamed) {
		err = fmt.Errorf("%s: revision %d differs between REST and the stream", v.preset, rest.Revision)
	}
	return rest, err
}
