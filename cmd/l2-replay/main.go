// Command l2-replay rebuilds a market's L2 book at a point in time from the
// archive and prints the result as JSON. Exit status 0 means the replay ran
// (exact or not, see "exact"); 1 means the archive could not be read.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/marketdata/formats"
)

func main() {
	exchange := flag.String("exchange", "", "exchange, e.g. binance")
	instrument := flag.String("instrument", "", "instrument, e.g. BTC/USDT")
	at := flag.String("at", "", "point in time: RFC 3339 or unix milliseconds")
	segment := flag.String("segment", "", "replay a whole segment key instead and print its final saved state")
	flag.Parse()
	if err := run(*exchange, *instrument, *at, *segment); err != nil {
		fmt.Fprintln(os.Stderr, "l2-replay:", err)
		os.Exit(1)
	}
}

func run(exchange, instrument, at, segment string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	store, err := archive.NewS3StoreFromConfig(ctx, archive.S3Config{
		Endpoint: os.Getenv("ARCHIVE_S3_ENDPOINT"),
		Region:   os.Getenv("AWS_REGION"),
		Bucket:   os.Getenv("ARCHIVE_S3_BUCKET"),
	})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if segment != "" {
		saved, err := archive.ReplaySegment(ctx, store, formats.Registry(), segment)
		if err != nil {
			return err
		}
		return enc.Encode(saved.Value)
	}
	if exchange == "" || instrument == "" || at == "" {
		return fmt.Errorf("-exchange, -instrument and -at are required")
	}
	atMS, err := parseTime(at)
	if err != nil {
		return err
	}
	res, err := archive.Replay(ctx, store, formats.Registry(), archive.Market{Exchange: exchange, Instrument: instrument}, atMS, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	return enc.Encode(res)
}

func parseTime(s string) (int64, error) {
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		return ms, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, fmt.Errorf("-at must be RFC 3339 or unix milliseconds: %w", err)
	}
	return t.UnixMilli(), nil
}
