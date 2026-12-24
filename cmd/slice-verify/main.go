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
	Phase   string `json:"phase"`
	ClockMS int64  `json:"clock_ms"`
	Cursor  int64  `json:"cursor"`
}

type frame struct {
	Type          string            `json:"type"`
	Epoch         string            `json:"epoch"`
	Cursor        int64             `json:"cursor"`
	Signals       []json.RawMessage `json:"signals"`
	Change        json.RawMessage   `json:"change"`
	cursorPresent bool
}

func (f *frame) UnmarshalJSON(raw []byte) error {
	var wire struct {
		Type    string            `json:"type"`
		Epoch   string            `json:"epoch"`
		Cursor  *int64            `json:"cursor"`
		Signals []json.RawMessage `json:"signals"`
		Change  json.RawMessage   `json:"change"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	f.Type, f.Epoch, f.Signals, f.Change = wire.Type, wire.Epoch, wire.Signals, wire.Change
	f.cursorPresent = wire.Cursor != nil
	if wire.Cursor != nil {
		f.Cursor = *wire.Cursor
	}
	return nil
}

type restSnapshot struct {
	Type          string           `json:"type"`
	Epoch         string           `json:"epoch"`
	Cursor        int64            `json:"cursor"`
	Signals       []restSignalView `json:"signals"`
	cursorPresent bool
}

func (s *restSnapshot) UnmarshalJSON(raw []byte) error {
	var wire struct {
		Type    string           `json:"type"`
		Epoch   string           `json:"epoch"`
		Cursor  *int64           `json:"cursor"`
		Signals []restSignalView `json:"signals"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	s.Type, s.Epoch, s.Signals = wire.Type, wire.Epoch, wire.Signals
	s.cursorPresent = wire.Cursor != nil
	if wire.Cursor != nil {
		s.Cursor = *wire.Cursor
	}
	return nil
}

type restSignalView struct {
	EpisodeID               string `json:"episode_id"`
	Revision                int64  `json:"revision"`
	NetProfitQuote          string `json:"net_profit_quote"`
	ReturnDenominatorQuote  string `json:"return_denominator_quote"`
	ReturnOnPurchaseCostPct string `json:"return_on_purchase_cost_pct"`
	ExpiresAtMS             int64  `json:"expires_at_ms"`
	Buy                     *struct {
		BookEpoch string `json:"book_epoch"`
	} `json:"buy"`
	Sell *struct {
		BookEpoch string `json:"book_epoch"`
	} `json:"sell"`
	raw json.RawMessage
}

func (s *restSignalView) UnmarshalJSON(raw []byte) error {
	type signalAlias restSignalView
	var decoded signalAlias
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	*s = restSignalView(decoded)
	s.raw = append(s.raw[:0], raw...)
	return nil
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
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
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
	if first.Type != "stream.snapshot.v1" || first.Epoch == "" || !first.cursorPresent ||
		first.Signals == nil || first.Cursor != expected.OpeningCursor {
		fatalf("unexpected opening snapshot: %+v", first)
	}
	if len(first.Signals) != 0 {
		fatalf("opening snapshot has %d active signals", len(first.Signals))
	}
	streamEpoch := first.Epoch
	markVerifierReady(ctx, addr)

	var final state
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	restByCursor := map[int64]restSnapshot{}
	lastRESTCursor := int64(-1)
	for final.Phase != "done" {
		select {
		case err := <-errs:
			fatal("read stream", err)
		case <-ticker.C:
			final = getState(ctx, addr)
			snapshot := getSignals(ctx, addr)
			assertRESTEnvelope(snapshot, streamEpoch)
			if snapshot.Cursor < lastRESTCursor {
				fatalf("REST cursor moved backward from %d to %d", lastRESTCursor, snapshot.Cursor)
			}
			if len(snapshot.Signals) == 0 && expiredAt(ctx, addr, snapshot.Cursor, expected) {
				continue
			}
			assertRESTSnapshot(snapshot, expected)
			if snapshot.Cursor != lastRESTCursor {
				restByCursor[snapshot.Cursor] = snapshot
				lastRESTCursor = snapshot.Cursor
			}
		case <-ctx.Done():
			fatal("wait for stand", ctx.Err())
		}
	}

	var changes []frame
	for len(changes) < len(expected.Changes) {
		select {
		case f := <-frames:
			changes = append(changes, f)
		case err := <-errs:
			fatal("read final stream changes", err)
		case <-ctx.Done():
			fatal("read final stream changes", ctx.Err())
		}
	}
	quiet := time.NewTimer(2 * time.Second)
	defer quiet.Stop()
	for {
		select {
		case f := <-frames:
			changes = append(changes, f)
			if len(changes) > len(expected.Changes) {
				fatalf("got surplus WebSocket frame at cursor %d", f.Cursor)
			}
			if !quiet.Stop() {
				select {
				case <-quiet.C:
				default:
				}
			}
			quiet.Reset(250 * time.Millisecond)
		case err := <-errs:
			fatal("read trailing stream changes", err)
		case <-quiet.C:
			goto drained
		}
	}
drained:
	if len(changes) != len(expected.Changes) {
		fatalf("got %d change frames, want %d", len(changes), len(expected.Changes))
	}
	for i, change := range changes {
		assertChange(change, streamEpoch, expected.Changes[i])
	}
	if final.Cursor != expected.FinalCursor {
		fatalf("final cursor %d want %d", final.Cursor, expected.FinalCursor)
	}
	finalSnapshot := getSignals(ctx, addr)
	assertRESTEnvelope(finalSnapshot, streamEpoch)
	if finalSnapshot.Cursor != expected.FinalCursor {
		fatalf("final REST cursor %d want %d", finalSnapshot.Cursor, expected.FinalCursor)
	}
	assertRESTSnapshot(finalSnapshot, expected)
	restByCursor[finalSnapshot.Cursor] = finalSnapshot
	if len(finalSnapshot.Signals) != expected.ActiveSignals {
		fatalf("final REST signals=%d want %d", len(finalSnapshot.Signals), expected.ActiveSignals)
	}
	if len(restByCursor) < len(expected.Changes)+1 {
		fatalf("REST lifecycle observations %d want at least %d", len(restByCursor), len(expected.Changes)+1)
	}
	fmt.Printf("slice verify: snapshot=%d changes=%d rest_observations=%d final_cursor=%d active_signals=%d\n",
		expected.OpeningCursor, len(changes), len(restByCursor), finalSnapshot.Cursor, len(finalSnapshot.Signals))
}

func markVerifierReady(ctx context.Context, addr string) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, addr+"/v1/verifier-ready", nil)
	if err != nil {
		fatal("mark verifier ready", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		fatal("mark verifier ready", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		fatalf("mark verifier ready: status %d", response.StatusCode)
	}
}

func getState(ctx context.Context, addr string) state {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, addr+"/v1/state", nil)
	if err != nil {
		fatal("get state", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		fatal("get state", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		fatalf("get state: status %d", response.StatusCode)
	}
	var current state
	if err := json.NewDecoder(response.Body).Decode(&current); err != nil {
		fatal("decode state", err)
	}
	return current
}

func getSignals(ctx context.Context, addr string) restSnapshot {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, addr+"/v1/signals", nil)
	if err != nil {
		fatal("get signals", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		fatal("get signals", err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		fatalf("get signals: status %d", response.StatusCode)
	}
	defer response.Body.Close()
	var snapshot restSnapshot
	if err := json.NewDecoder(response.Body).Decode(&snapshot); err != nil {
		fatal("decode signals", err)
	}
	return snapshot
}

func assertRESTEnvelope(snapshot restSnapshot, streamEpoch string) {
	if snapshot.Type != "stream.snapshot.v1" || snapshot.Epoch != streamEpoch ||
		!snapshot.cursorPresent || snapshot.Signals == nil {
		fatalf("unexpected REST snapshot envelope: %+v", snapshot)
	}
}

func validateSignalPayload(raw json.RawMessage) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		fatal("decode signal payload", err)
	}
	for _, field := range []string{
		"episode_id", "revision", "status", "mode", "strategy", "model_version",
		"preset_version", "catalog_version", "first_seen_ms", "last_seen_ms",
		"calculated_at_ms", "expires_at_ms", "max_age_ms", "max_leg_difference_ms",
		"requested_quote", "fill", "buy", "sell", "prefunded",
		"execution_buffer_quote", "rebalancing_quote", "net_profit_quote",
		"return_denominator_quote", "return_on_purchase_cost_pct", "assumptions",
	} {
		value, ok := object[field]
		if !ok || string(value) == "null" {
			fatalf("signal payload is missing required field %q", field)
		}
	}
	for _, field := range []string{"buy", "sell"} {
		var leg map[string]json.RawMessage
		if err := json.Unmarshal(object[field], &leg); err != nil {
			fatalf("signal payload %s leg is not an object: %v", field, err)
		}
		for _, required := range []string{
			"venue", "instrument", "base_asset_id", "quote_asset_id", "book_epoch",
			"book_version", "source_time_ms", "received_at_ms", "quality", "price_tick",
			"quantity_step", "min_quantity", "min_notional", "levels", "filled_base",
			"gross_quote", "fee",
		} {
			value, ok := leg[required]
			if !ok || string(value) == "null" {
				fatalf("signal payload %s leg is missing required field %q", field, required)
			}
		}
		for _, required := range []string{
			"venue", "instrument", "base_asset_id", "quote_asset_id", "book_epoch",
			"quality", "price_tick", "quantity_step", "min_quantity", "min_notional",
			"filled_base", "gross_quote",
		} {
			var text string
			if err := json.Unmarshal(leg[required], &text); err != nil || text == "" {
				fatalf("signal payload %s leg field %q must be a nonempty string", field, required)
			}
		}
		for _, required := range []string{"book_version", "source_time_ms", "received_at_ms"} {
			var number int64
			if err := json.Unmarshal(leg[required], &number); err != nil || number < 0 {
				fatalf("signal payload %s leg field %q must be a nonnegative integer", field, required)
			}
		}
		var levels []json.RawMessage
		if err := json.Unmarshal(leg["levels"], &levels); err != nil || len(levels) == 0 {
			fatalf("signal payload %s leg must contain levels", field)
		}
		for i, levelRaw := range levels {
			var level map[string]json.RawMessage
			if err := json.Unmarshal(levelRaw, &level); err != nil {
				fatalf("signal payload %s level %d is not an object: %v", field, i, err)
			}
			for _, required := range []string{"price", "quantity"} {
				value, ok := level[required]
				if !ok || string(value) == "null" {
					fatalf("signal payload %s level %d is missing required field %q", field, i, required)
				}
				var text string
				if err := json.Unmarshal(value, &text); err != nil || text == "" {
					fatalf("signal payload %s level %d field %q must be a nonempty string", field, i, required)
				}
			}
		}
		var fee map[string]json.RawMessage
		if err := json.Unmarshal(leg["fee"], &fee); err != nil {
			fatalf("signal payload %s fee is not an object: %v", field, err)
		}
		for _, required := range []string{"asset_id", "amount", "rate_fraction", "quote_rate"} {
			value, ok := fee[required]
			if !ok || string(value) == "null" {
				fatalf("signal payload %s fee is missing required field %q", field, required)
			}
			var text string
			if err := json.Unmarshal(value, &text); err != nil || text == "" {
				fatalf("signal payload %s fee field %q must be a nonempty string", field, required)
			}
		}
	}
	var assumptions []json.RawMessage
	if err := json.Unmarshal(object["assumptions"], &assumptions); err != nil {
		fatalf("signal payload assumptions must be an array: %v", err)
	}
	for i, assumption := range assumptions {
		var text string
		if err := json.Unmarshal(assumption, &text); err != nil || text == "" {
			fatalf("signal payload assumption %d must be a nonempty string", i)
		}
	}
	var prefunded map[string]json.RawMessage
	if err := json.Unmarshal(object["prefunded"], &prefunded); err != nil {
		fatalf("signal payload prefunded is not an object: %v", err)
	}
	for _, required := range []string{"buy_quote", "sell_base"} {
		value, ok := prefunded[required]
		if !ok || string(value) == "null" {
			fatalf("signal payload prefunded is missing required field %q", required)
		}
		var money map[string]json.RawMessage
		if err := json.Unmarshal(value, &money); err != nil {
			fatalf("signal payload prefunded %s is not an object: %v", required, err)
		}
		for _, moneyField := range []string{"asset_id", "amount"} {
			fieldValue, fieldOK := money[moneyField]
			if !fieldOK || string(fieldValue) == "null" {
				fatalf("signal payload prefunded %s is missing required field %q", required, moneyField)
			}
			var text string
			if err := json.Unmarshal(fieldValue, &text); err != nil || text == "" {
				fatalf("signal payload prefunded %s field %q must be a nonempty string", required, moneyField)
			}
		}
	}
}

// expiredAt reports whether a cursor shows a signal that is past its expiry on
// the stand's clock. REST hides such a signal at once, while the withdrawal that
// moves the cursor follows a moment later.
func expiredAt(ctx context.Context, addr string, cursor int64, expected expectation) bool {
	if cursor < 1 || cursor > int64(len(expected.Changes)) {
		return false
	}
	change := expected.Changes[cursor-1]
	return change.Type == "signal.upsert.v1" && getState(ctx, addr).ClockMS > change.ExpiresAtMS
}

func assertRESTSnapshot(snapshot restSnapshot, expected expectation) {
	if snapshot.Cursor == 0 || snapshot.Cursor == 3 || snapshot.Cursor == 5 {
		if len(snapshot.Signals) != 0 {
			fatalf("REST cursor %d has %d active signals, want empty", snapshot.Cursor, len(snapshot.Signals))
		}
		return
	}
	if snapshot.Cursor != 1 && snapshot.Cursor != 2 && snapshot.Cursor != 4 {
		fatalf("unexpected REST cursor %d", snapshot.Cursor)
	}
	if len(snapshot.Signals) != 1 {
		fatalf("REST cursor %d has %d signals, want one", snapshot.Cursor, len(snapshot.Signals))
	}
	want := expected.Changes[snapshot.Cursor-1]
	got := snapshot.Signals[0]
	validateSignalPayload(got.raw)
	if got.Buy == nil || got.Sell == nil || got.Buy.BookEpoch == "" || got.Sell.BookEpoch == "" {
		fatalf("REST cursor %d signal is missing trading legs", snapshot.Cursor)
	}
	if got.EpisodeID != want.EpisodeID || got.Revision != want.Revision ||
		got.NetProfitQuote != want.NetProfitQuote ||
		got.ReturnDenominatorQuote != want.ReturnDenominatorQuote ||
		got.ReturnOnPurchaseCostPct != want.ReturnOnPurchaseCostPct ||
		got.ExpiresAtMS != want.ExpiresAtMS {
		fatalf("REST cursor %d unexpected signal: %+v", snapshot.Cursor, got)
	}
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

func assertChange(f frame, streamEpoch string, want struct {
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
	if f.Type != "stream.change.v1" || f.Epoch != streamEpoch || !f.cursorPresent || len(f.Change) == 0 || f.Cursor != want.Cursor {
		fatalf("unexpected frame at cursor %d: %+v", want.Cursor, f)
	}
	var mutation struct {
		Type          string          `json:"type"`
		Epoch         string          `json:"epoch"`
		EpisodeID     string          `json:"episode_id"`
		Revision      int64           `json:"revision"`
		Reason        string          `json:"reason"`
		WithdrawnAtMS int64           `json:"withdrawn_at_ms"`
		ExpiresAtMS   int64           `json:"expires_at_ms"`
		Signal        json.RawMessage `json:"signal"`
	}
	if err := json.Unmarshal(f.Change, &mutation); err != nil {
		fatal("decode mutation", err)
	}
	var mutationFields map[string]json.RawMessage
	if err := json.Unmarshal(f.Change, &mutationFields); err != nil {
		fatal("decode mutation fields", err)
	}
	epochRaw, ok := mutationFields["epoch"]
	if !ok || string(epochRaw) == "null" {
		fatalf("cursor %d mutation is missing required lowercase epoch", want.Cursor)
	}
	var calculationEpoch string
	if err := json.Unmarshal(epochRaw, &calculationEpoch); err != nil || calculationEpoch == "" {
		fatalf("cursor %d mutation has invalid calculation epoch", want.Cursor)
	}
	if mutation.Type != want.Type {
		fatalf("cursor %d mutation %q want %q", want.Cursor, mutation.Type, want.Type)
	}
	if mutation.Type == "signal.upsert.v1" {
		var signal restSignalView
		if err := json.Unmarshal(mutation.Signal, &signal); err != nil {
			fatal("decode upsert signal", err)
		}
		validateSignalPayload(signal.raw)
		if len(mutation.Signal) == 0 || signal.Buy == nil || signal.Sell == nil ||
			signal.Buy.BookEpoch == "" || signal.Sell.BookEpoch == "" ||
			signal.EpisodeID != want.EpisodeID || signal.Revision != want.Revision ||
			signal.NetProfitQuote != want.NetProfitQuote || signal.ReturnDenominatorQuote != want.ReturnDenominatorQuote ||
			signal.ReturnOnPurchaseCostPct != want.ReturnOnPurchaseCostPct || signal.ExpiresAtMS != want.ExpiresAtMS {
			fatalf("cursor %d unexpected signal payload: %s", want.Cursor, f.Change)
		}
	} else if mutation.Type != "signal.withdraw.v1" || mutation.EpisodeID == "" || mutation.Revision == 0 ||
		mutation.Reason == "" || mutation.WithdrawnAtMS == 0 ||
		mutation.EpisodeID != want.EpisodeID || mutation.Revision != want.Revision ||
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
