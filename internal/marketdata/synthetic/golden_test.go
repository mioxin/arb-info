package synthetic

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"
)

// TestExistingFeedsKeepTheirBytes pins what a feed without the optional
// load fields writes, control data included, across duplicates, reconnects
// and gaps. The QA gates and their recorded evidence rely on these bytes.
func TestExistingFeedsKeepTheirBytes(t *testing.T) {
	base := Config{
		Venue: "v", Seed: 100, Rate: 2, MidCents: 10_200, TickCents: 1, Levels: 20,
		Reconnect: Dur{20 * time.Second}, SyncFor: Dur{time.Second}, Gap: Dur{15 * time.Second}, Duplicate: 25,
	}
	defaults := Config{Venue: "v", Seed: 1}
	for _, tc := range []struct {
		name   string
		cfg    Config
		format string
		want   string
	}{
		{"binance", base, FormatBinanceDepth, "289e960cb0a467694f8a20e2aa2403a8c9c49da7ad82b19141ad592012f1fd0f"},
		{"bybit", base, FormatBybit, "6044b316a37a6b440ed2cd8a44e3791821c44f82ff4350b27406b4fafbdf5f22"},
		{"okx", base, FormatOKX, "270ce7e0a672cd7fe550ca2182f1492e6e55aa5cdc77d21ebb182c08aac9c518"},
		{"bitget", base, FormatBitget, "3c7de41af732ecd3181eda5e68a428ff066f7efb451afaa647956fceeab3e671"},
		{"defaults", defaults, FormatBinanceDepth, "32dbe97520da7a86dc2cbd960786f904958c74ce6cda2aa5eb1c91382194245e"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.Format = tc.format
			if tc.format != FormatBinanceDepth {
				tc.cfg.Symbol = "BTCUSDT"
			}
			if got := streamHash(t, tc.cfg, 5_000); got != tc.want {
				t.Fatalf("stream hash %s, want %s: existing feeds changed", got, tc.want)
			}
		})
	}
}

// streamHash hashes a feed's first steps with the random epoch base
// replaced by a fixed one.
func streamHash(t *testing.T, cfg Config, steps int) string {
	t.Helper()
	clock := time.UnixMilli(1_000_000)
	var control, stream bytes.Buffer
	f, err := New(cfg, &control, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	write := func(line []byte) {
		stream.Write(bytes.ReplaceAll(line, []byte(f.base), []byte("base")))
		stream.WriteByte('\n')
		if err := f.writeControl(); err != nil {
			t.Fatal(err)
		}
	}
	f.schedule(clock)
	write(f.Snapshot())
	for range steps {
		clock = clock.Add(time.Second / time.Duration(f.cfg.Rate))
		for _, line := range f.Step() {
			write(line)
		}
	}
	if err := f.flush(); err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	h.Write(stream.Bytes())
	h.Write(control.Bytes())
	return hex.EncodeToString(h.Sum(nil))
}
