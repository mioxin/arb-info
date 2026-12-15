package synthetic

import "fmt"

// Archive format names the generator can write. They match the reducer
// formats in internal/archive and internal/marketdata/{bybit,okx,bitget};
// the generator does not import them, so its true book stays independent.
const (
	FormatBinanceDepth = "binance-depth-v1"
	FormatBybit        = "bybit-orderbook-v1"
	FormatOKX          = "okx-books-v1"
	FormatBitget       = "bitget-books-v1"
)

// encoder writes the shared schedule in one venue's native wire shape.
// seq is the generator's message counter: a delta carries the counter
// before (prev) and after it, a snapshot the current one. eventMS is the
// venue time the record claims.
type encoder interface {
	snapshot(epoch, symbol string, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any
	delta(epoch, symbol string, prev, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any
	interrupt(oldEpoch, reason string) map[string]any
	newEpoch(epoch string) map[string]any
	// lossVisible reports whether a delta lost on the wire breaks the
	// venue's own sequence link. Bybit does not promise contiguous
	// sequences, so a loss there is reported by the recorder instead.
	lossVisible() bool
	// readyOnSnapshot reports whether a snapshot alone makes the book
	// ready; Binance waits for the first bridging delta.
	readyOnSnapshot() bool
}

func newEncoder(format string) (encoder, error) {
	switch format {
	case "", FormatBinanceDepth:
		return binanceEncoder{}, nil
	case FormatBybit:
		return bybitEncoder{}, nil
	case FormatOKX:
		return okxEncoder{}, nil
	case FormatBitget:
		return bitgetEncoder{}, nil
	}
	return nil, fmt.Errorf("synthetic: no encoder for format %q", format)
}

// Formats lists the formats the generator can write.
func Formats() []string { return []string{FormatBinanceDepth, FormatBybit, FormatOKX, FormatBitget} }

type binanceEncoder struct{}

func (binanceEncoder) snapshot(epoch, _ string, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any {
	return map[string]any{"kind": "snapshot", "epoch": epoch, "lastUpdateId": seq, "E": eventMS, "bids": bids, "asks": asks}
}

func (binanceEncoder) delta(epoch, _ string, _, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any {
	return map[string]any{"kind": "delta", "epoch": epoch, "U": seq, "u": seq, "E": eventMS, "b": bids, "a": asks}
}

func (binanceEncoder) interrupt(old, reason string) map[string]any {
	return map[string]any{"kind": "interrupt", "epoch": old, "reason": reason}
}

func (binanceEncoder) newEpoch(epoch string) map[string]any {
	return map[string]any{"kind": "epoch", "reason": epoch}
}

func (binanceEncoder) lossVisible() bool     { return true }
func (binanceEncoder) readyOnSnapshot() bool { return false }

// controls are the recorder lines shared by the native venue formats.
type controls struct{}

func (controls) interrupt(old, reason string) map[string]any {
	return map[string]any{"kind": "interrupt", "epoch": old, "reason": reason}
}

func (controls) newEpoch(epoch string) map[string]any {
	return map[string]any{"kind": "epoch", "epoch": epoch}
}

type bybitEncoder struct{ controls }

func (bybitEncoder) frame(epoch, symbol, kind string, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any {
	return map[string]any{
		"epoch": epoch, "topic": "orderbook.50." + symbol, "type": kind, "ts": eventMS, "cts": eventMS,
		"data": map[string]any{"s": symbol, "u": seq, "seq": seq, "b": bids, "a": asks},
	}
}

func (e bybitEncoder) snapshot(epoch, symbol string, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any {
	return e.frame(epoch, symbol, "snapshot", seq, bids, asks, eventMS)
}

func (e bybitEncoder) delta(epoch, symbol string, _, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any {
	return e.frame(epoch, symbol, "delta", seq, bids, asks, eventMS)
}

func (bybitEncoder) lossVisible() bool     { return false }
func (bybitEncoder) readyOnSnapshot() bool { return true }

type okxEncoder struct{ controls }

// okxEntries widens pairs to OKX's [price, size, "0", order count].
func okxEntries(pairs [][2]string) [][4]string {
	out := make([][4]string, len(pairs))
	for i, p := range pairs {
		orders := "1"
		if p[1] == "0" {
			orders = "0"
		}
		out[i] = [4]string{p[0], p[1], "0", orders}
	}
	return out
}

func (okxEncoder) push(epoch, symbol, action string, prev int64, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any {
	return map[string]any{
		"epoch": epoch, "arg": map[string]any{"channel": "books", "instId": symbol}, "action": action,
		"data": []map[string]any{{
			"asks": okxEntries(asks), "bids": okxEntries(bids), "ts": fmt.Sprint(eventMS),
			"checksum": 0, "prevSeqId": prev, "seqId": seq,
		}},
	}
}

func (e okxEncoder) snapshot(epoch, symbol string, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any {
	return e.push(epoch, symbol, "snapshot", -1, seq, bids, asks, eventMS)
}

func (e okxEncoder) delta(epoch, symbol string, prev, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any {
	return e.push(epoch, symbol, "update", int64(prev), seq, bids, asks, eventMS)
}

func (okxEncoder) lossVisible() bool     { return true }
func (okxEncoder) readyOnSnapshot() bool { return true }

type bitgetEncoder struct{ controls }

// push writes seq as a string and pseq as a number, the two forms the
// venue documents, so both decode paths run.
func (bitgetEncoder) push(epoch, symbol, action string, pseq, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any {
	return map[string]any{
		"epoch": epoch, "arg": map[string]any{"instType": "spot", "topic": "books", "symbol": symbol}, "action": action,
		"data": []map[string]any{{
			"a": asks, "b": bids, "pseq": pseq, "seq": fmt.Sprint(seq), "maxDepth": "50", "ts": fmt.Sprint(eventMS),
		}},
		"ts": eventMS,
	}
}

func (e bitgetEncoder) snapshot(epoch, symbol string, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any {
	return e.push(epoch, symbol, "snapshot", 0, seq, bids, asks, eventMS)
}

func (e bitgetEncoder) delta(epoch, symbol string, prev, seq uint64, bids, asks [][2]string, eventMS int64) map[string]any {
	return e.push(epoch, symbol, "update", prev, seq, bids, asks, eventMS)
}

func (bitgetEncoder) lossVisible() bool     { return true }
func (bitgetEncoder) readyOnSnapshot() bool { return true }
