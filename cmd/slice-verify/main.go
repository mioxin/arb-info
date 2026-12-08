package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
)

type state struct {
	Phase  string `json:"phase"`
	Cursor int64  `json:"cursor"`
}

type frame struct {
	Type   string          `json:"type"`
	Cursor int64           `json:"cursor"`
	Change json.RawMessage `json:"change"`
}

type expectation struct {
	OpeningCursor int64 `json:"opening_cursor"`
	Changes       []struct {
		Cursor                  int64  `json:"cursor"`
		Type                    string `json:"type"`
		EpisodeID               string `json:"episode_id"`
		Revision                int64  `json:"revision"`
		NetProfitQuote          string `json:"net_profit_quote"`
		ReturnDenominatorQuote  string `json:"return_denominator_quote"`
		ReturnOnPurchaseCostPct string `json:"return_on_purchase_cost_pct"`
		ExpiresAtMS             int64  `json:"expires_at_ms"`
		Reason                  string `json:"reason"`
		WithdrawnAtMS           int64  `json:"withdrawn_at_ms"`
	} `json:"changes"`
	FinalCursor   int64 `json:"final_cursor"`
	ActiveSignals int   `json:"active_signals"`
}

func main() {
	addr := "http://127.0.0.1:8901"
	if len(os.Args) > 1 {
		addr = strings.TrimRight(os.Args[1], "/")
	}
	expectedPath := "testdata/slice/golden-slice/expected.json"
	if len(os.Args) > 2 {
		expectedPath = os.Args[2]
	}
	var expected expectation
	rawExpected, err := os.ReadFile(expectedPath)
	if err != nil {
		fatal("read expected", err)
	}
	if err := json.Unmarshal(rawExpected, &expected); err != nil {
		fatal("decode expected", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(addr, "http")+"/v1/stream", nil)
	if err != nil {
		fatal("dial websocket", err)
	}
	defer conn.CloseNow()

	frames := make(chan frame, 64)
	errs := make(chan error, 1)
	go readFrames(ctx, conn, frames, errs)

	var first frame
	select {
	case first = <-frames:
	case err := <-errs:
		fatal("read snapshot", err)
	case <-ctx.Done():
		fatal("read snapshot", ctx.Err())
	}
	if first.Type != "stream.snapshot.v1" || first.Cursor != expected.OpeningCursor {
		fatalf("unexpected opening snapshot: %+v", first)
	}

	var final state
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for final.Phase != "done" {
		select {
		case err := <-errs:
			fatal("read stream", err)
		case <-ticker.C:
			response, err := http.Get(addr + "/v1/state")
			if err != nil {
				fatal("get state", err)
			}
			err = json.NewDecoder(response.Body).Decode(&final)
			response.Body.Close()
			if err != nil {
				fatal("decode state", err)
			}
		case <-ctx.Done():
			fatal("wait for stand", ctx.Err())
		}
	}

	var changes []frame
	drain := true
	for drain {
		select {
		case f := <-frames:
			changes = append(changes, f)
		default:
			drain = false
		}
	}
	if len(changes) != len(expected.Changes) {
		fatalf("got %d change frames, want %d", len(changes), len(expected.Changes))
	}
	for i, change := range changes {
		assertChange(change, expected.Changes[i])
	}
	if final.Cursor != expected.FinalCursor {
		fatalf("final cursor %d want %d", final.Cursor, expected.FinalCursor)
	}

	response, err := http.Get(addr + "/v1/signals")
	if err != nil {
		fatal("get final signals", err)
	}
	defer response.Body.Close()
	var snapshot struct {
		Cursor  int64             `json:"cursor"`
		Signals []json.RawMessage `json:"signals"`
	}
	if err := json.NewDecoder(response.Body).Decode(&snapshot); err != nil {
		fatal("decode final signals", err)
	}
	if snapshot.Cursor != expected.FinalCursor || len(snapshot.Signals) != expected.ActiveSignals {
		fatalf("final REST snapshot cursor=%d signals=%d", snapshot.Cursor, len(snapshot.Signals))
	}
	fmt.Printf("slice verify: snapshot=%d changes=%d final_cursor=%d active_signals=%d\n", expected.OpeningCursor, len(changes), snapshot.Cursor, len(snapshot.Signals))
}

func readFrames(ctx context.Context, conn *websocket.Conn, frames chan<- frame, errs chan<- error) {
	for {
		typ, reader, err := conn.Reader(ctx)
		if err != nil {
			errs <- err
			return
		}
		if typ != websocket.MessageText {
			errs <- fmt.Errorf("unexpected websocket message type %v", typ)
			return
		}
		raw, err := io.ReadAll(reader)
		if err != nil {
			errs <- err
			return
		}
		var f frame
		if err := json.Unmarshal(raw, &f); err != nil {
			errs <- err
			return
		}
		frames <- f
	}
}

func assertChange(f frame, want struct {
	Cursor                  int64  `json:"cursor"`
	Type                    string `json:"type"`
	EpisodeID               string `json:"episode_id"`
	Revision                int64  `json:"revision"`
	NetProfitQuote          string `json:"net_profit_quote"`
	ReturnDenominatorQuote  string `json:"return_denominator_quote"`
	ReturnOnPurchaseCostPct string `json:"return_on_purchase_cost_pct"`
	ExpiresAtMS             int64  `json:"expires_at_ms"`
	Reason                  string `json:"reason"`
	WithdrawnAtMS           int64  `json:"withdrawn_at_ms"`
}) {
	if f.Type != "stream.change.v1" || f.Cursor != want.Cursor {
		fatalf("unexpected frame at cursor %d: %+v", want.Cursor, f)
	}
	var mutation struct {
		Type          string `json:"type"`
		EpisodeID     string `json:"episode_id"`
		Revision      int64  `json:"revision"`
		Reason        string `json:"reason"`
		WithdrawnAtMS int64  `json:"withdrawn_at_ms"`
		ExpiresAtMS   int64  `json:"expires_at_ms"`
		Signal        *struct {
			EpisodeID               string `json:"episode_id"`
			Revision                int64  `json:"revision"`
			NetProfitQuote          string `json:"net_profit_quote"`
			ReturnDenominatorQuote  string `json:"return_denominator_quote"`
			ReturnOnPurchaseCostPct string `json:"return_on_purchase_cost_pct"`
			ExpiresAtMS             int64  `json:"expires_at_ms"`
		} `json:"signal"`
	}
	if err := json.Unmarshal(f.Change, &mutation); err != nil {
		fatal("decode mutation", err)
	}
	if mutation.Type != want.Type {
		fatalf("cursor %d mutation %q want %q", want.Cursor, mutation.Type, want.Type)
	}
	if mutation.Type == "signal.upsert.v1" {
		if mutation.Signal == nil || mutation.Signal.EpisodeID != want.EpisodeID || mutation.Signal.Revision != want.Revision ||
			mutation.Signal.NetProfitQuote != want.NetProfitQuote || mutation.Signal.ReturnDenominatorQuote != want.ReturnDenominatorQuote ||
			mutation.Signal.ReturnOnPurchaseCostPct != want.ReturnOnPurchaseCostPct || mutation.Signal.ExpiresAtMS != want.ExpiresAtMS {
			fatalf("cursor %d unexpected signal payload: %s", want.Cursor, f.Change)
		}
	} else if mutation.EpisodeID != want.EpisodeID || mutation.Revision != want.Revision ||
		mutation.Reason != want.Reason || mutation.WithdrawnAtMS != want.WithdrawnAtMS || mutation.ExpiresAtMS != want.ExpiresAtMS {
		fatalf("cursor %d unexpected withdrawal payload: %s", want.Cursor, f.Change)
	}
}

func fatal(label string, err error) {
	fatalf("%s: %v", label, err)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "slice verify: "+format+"\n", args...)
	os.Exit(1)
}
