package marketdata

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"golang.org/x/sync/errgroup"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/formats"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
	"github.com/mioxin/arb-info/internal/marketdata/synthetic"
	"github.com/mioxin/arb-info/internal/marketmetrics"
	"github.com/mioxin/arb-info/internal/natsconn"
	"github.com/mioxin/arb-info/internal/service"
	"github.com/mioxin/arb-info/internal/signals"
)

// FeedsFile is the MARKET_FEEDS configuration.
type FeedsFile struct {
	Mode           string         `json:"mode"`
	CatalogVersion int64          `json:"catalog_version"`
	MaxAgeMS       int64          `json:"max_age_ms"`
	Markets        []MarketConfig `json:"markets"`
}

// MarketConfig is one feed. Only synthetic feeds exist until a venue use
// is admitted (docs/decisions/collector.md).
type MarketConfig struct {
	Exchange     string `json:"exchange"`
	Instrument   string `json:"instrument"`
	AssetID      string `json:"asset_id"`
	BaseAssetID  string `json:"base_asset_id"`
	QuoteAssetID string `json:"quote_asset_id"`
	// Format is the archive record format (default binance-depth-v1). It
	// picks both the synthetic encoder and the reducer; Symbol is the
	// venue's wire symbol, required by the native venue formats.
	Format    string           `json:"format,omitempty"`
	Symbol    string           `json:"symbol,omitempty"`
	Synthetic synthetic.Config `json:"synthetic"`
}

// LoadFeeds reads and validates the feeds file.
func LoadFeeds(path string) (FeedsFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return FeedsFile{}, err
	}
	var f FeedsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return FeedsFile{}, fmt.Errorf("feeds %s: %w", path, err)
	}
	if f.Mode != "synthetic" {
		return FeedsFile{}, fmt.Errorf("feeds %s: only synthetic mode is admitted, got %q", path, f.Mode)
	}
	if f.MaxAgeMS <= 0 || len(f.Markets) == 0 {
		return FeedsFile{}, fmt.Errorf("feeds %s: max_age_ms and markets are required", path)
	}
	seen := map[string]bool{}
	for _, m := range f.Markets {
		key := m.Exchange + ":" + m.Instrument
		if m.Exchange == "" || m.Instrument == "" || m.AssetID == "" || seen[key] {
			return FeedsFile{}, fmt.Errorf("feeds %s: market %q is incomplete or repeated", path, key)
		}
		if !slices.Contains(synthetic.Formats(), cmp.Or(m.Format, archive.FormatBinanceDepth)) {
			return FeedsFile{}, fmt.Errorf("feeds %s: market %q: the synthetic feed cannot write format %q", path, key, m.Format)
		}
		if native := m.Format != "" && m.Format != archive.FormatBinanceDepth; native != (m.Symbol != "") {
			return FeedsFile{}, fmt.Errorf("feeds %s: market %q: symbol is required by, and only by, a native venue format", path, key)
		}
		seen[key] = true
	}
	return f, nil
}

// Options are the market-data runtime settings, read from the environment
// by Build.
type Options struct {
	Feeds           FeedsFile
	NATSURL         string
	Store           archive.Store
	MetricsURL      string
	SegmentDuration time.Duration
	PruneInterval   time.Duration
	// Reannounce is how often an unchanged book state is republished.
	Reannounce time.Duration
	// ControlDir, when set, receives <exchange>.ndjson control data from
	// the synthetic feeds (acceptance only).
	ControlDir string
	Logger     *slog.Logger
}

// Build is market-data's service builder. Without MARKET_FEEDS the service
// only serves health and readiness, as before stage 7.
func Build(ctx context.Context) (service.App, error) {
	path := os.Getenv("MARKET_FEEDS")
	if path == "" {
		return service.App{}, nil
	}
	feeds, err := LoadFeeds(path)
	if err != nil {
		return service.App{}, err
	}
	store, err := archive.NewS3StoreFromConfig(ctx, archive.S3Config{
		Endpoint: os.Getenv("ARCHIVE_S3_ENDPOINT"),
		Region:   os.Getenv("AWS_REGION"),
		Bucket:   os.Getenv("ARCHIVE_S3_BUCKET"),
	})
	if err != nil {
		return service.App{}, err
	}
	opts := Options{
		Feeds: feeds, NATSURL: os.Getenv("NATS_URL"), Store: store,
		MetricsURL: os.Getenv("METRICS_URL"), ControlDir: os.Getenv("SYNTHETIC_CONTROL_DIR"),
		SegmentDuration: time.Minute, PruneInterval: 5 * time.Minute, Reannounce: time.Second,
	}
	if raw := os.Getenv("BOOK_REANNOUNCE"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || (d != 0 && d < sampleLag) {
			return service.App{}, fmt.Errorf("invalid BOOK_REANNOUNCE: want 0 or a duration of at least %v", sampleLag)
		}
		opts.Reannounce = d
	}
	if raw := os.Getenv("ARCHIVE_SEGMENT_SECONDS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return service.App{}, errors.New("invalid ARCHIVE_SEGMENT_SECONDS")
		}
		opts.SegmentDuration = time.Duration(n) * time.Second
	}
	return New(ctx, opts)
}

// New connects NATS and assembles the loops.
func New(ctx context.Context, opts Options) (service.App, error) {
	if opts.NATSURL == "" {
		return service.App{}, errors.New("marketdata: NATS_URL is required with MARKET_FEEDS")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	nc, err := natsconn.Connect(ctx, opts.NATSURL, nats.Name("market-data"), nats.MaxReconnects(-1))
	if err != nil {
		return service.App{}, fmt.Errorf("marketdata: connect NATS: %w", err)
	}
	runID := archive.NewRunID()
	var loops []*Loop
	var controls []*os.File
	closeAll := func() {
		for _, c := range controls {
			_ = c.Close()
		}
		nc.Close()
	}
	var agg *marketmetrics.Aggregator
	for _, m := range opts.Feeds.Markets {
		partition, err := signals.Partition(m.AssetID)
		if err != nil {
			closeAll()
			return service.App{}, err
		}
		var control *os.File
		if opts.ControlDir != "" {
			control, err = os.OpenFile(ControlFile(opts.ControlDir, m.Exchange, m.Instrument), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				closeAll()
				return service.App{}, err
			}
			controls = append(controls, control)
		}
		scfg := m.Synthetic
		scfg.Venue, scfg.Format, scfg.Symbol = m.Exchange, m.Format, m.Symbol
		var sink io.Writer
		if control != nil {
			sink = control
		}
		feed, err := synthetic.New(scfg, sink, nil)
		if err != nil {
			closeAll()
			return service.App{}, err
		}
		reducer, err := newReducer(opts.Feeds, m, feed.Epoch())
		if err != nil {
			closeAll()
			return service.App{}, err
		}
		market := archive.Market{Exchange: m.Exchange, Instrument: m.Instrument}
		loops = append(loops, &Loop{
			Market:     market,
			Subject:    "book.state.v1." + partition,
			Feed:       feed,
			Reducer:    reducer,
			Reannounce: opts.Reannounce,
			Writer: archive.NewWriter(archive.WriterConfig{
				Store: opts.Store, Market: market, RunID: runID,
				SegmentDuration: opts.SegmentDuration, Logger: opts.Logger,
			}),
			Publish: nc.Publish,
			Logger:  opts.Logger,
		})
	}
	// A segment of a format replay cannot restore would be written fine and
	// then never replay: refuse to start instead.
	registry := formats.Registry()
	for _, l := range loops {
		if f := l.Reducer.Save().Format; registry[f].Restore == nil {
			closeAll()
			return service.App{}, fmt.Errorf("marketdata: %s writes archive format %q that replay cannot read", l.Market, f)
		}
	}
	if opts.MetricsURL != "" {
		agg = marketmetrics.NewAggregator(opts.MetricsURL, func() []marketmetrics.Counter { return counters(loops) }, opts.Logger)
		for _, l := range loops {
			l.Offer = agg.Offer
		}
	}
	run := func(ctx context.Context) error {
		g, gctx := errgroup.WithContext(ctx)
		for _, l := range loops {
			g.Go(func() error { return l.Run(gctx) })
			g.Go(func() error { l.Writer.Run(gctx, 5*time.Second); return nil })
		}
		if agg != nil {
			g.Go(func() error { agg.Run(gctx, time.Second); return nil })
		}
		g.Go(func() error {
			archive.RunPruner(gctx, opts.Store, opts.SegmentDuration, opts.PruneInterval, func(n int, err error) {
				if err != nil {
					opts.Logger.Warn("archive prune failed", "error", err)
				} else if n > 0 {
					opts.Logger.Info("archive pruned", "segments", n)
				}
			})
			return nil
		})
		return g.Wait()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/archive/status", func(w http.ResponseWriter, _ *http.Request) {
		type marketStatus struct {
			archive.Status
			Rejected    int64 `json:"rejected_records"`
			Published   int64 `json:"published_states"`
			Reannounced int64 `json:"reannounced_states"`
		}
		out := struct {
			Markets []marketStatus `json:"markets"`
		}{}
		for _, l := range loops {
			out.Markets = append(out.Markets, marketStatus{Status: l.Writer.Status(), Rejected: l.Rejected(), Published: l.Published(), Reannounced: l.Reannounced()})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	opts.Logger.Info("market feeds configured", "markets", len(loops), "run_id", runID, "segment", opts.SegmentDuration)
	return service.App{
		Routes: mux,
		// Archive and metric-store outages do not make market-data unready
		// (spec §4.2, §4.4); they show on /v1/archive/status.
		Ready: func() bool { return nc.IsConnected() },
		Run:   run,
		Close: closeAll,
	}, nil
}

// ControlFile is where a synthetic market writes its control data.
func ControlFile(dir, exchange, instrument string) string {
	m := archive.Market{Exchange: exchange, Instrument: instrument}
	name := strings.ReplaceAll(strings.Trim(strings.TrimPrefix(m.Prefix(), "l2/"), "/"), "/", "_")
	return filepath.Join(dir, name+".ndjson")
}

func counters(loops []*Loop) []marketmetrics.Counter {
	var out []marketmetrics.Counter
	for _, l := range loops {
		s := l.Writer.Status()
		lbl := func(extra ...string) map[string]string {
			m := map[string]string{"exchange": l.Market.Exchange, "instrument": l.Market.Instrument}
			for i := 0; i+1 < len(extra); i += 2 {
				m[extra[i]] = extra[i+1]
			}
			return m
		}
		out = append(out,
			marketmetrics.Counter{Name: "arb_archive_segments_total", Labels: lbl("result", "written"), Value: float64(s.Written)},
			marketmetrics.Counter{Name: "arb_archive_segments_total", Labels: lbl("result", "failed"), Value: float64(s.Failed)},
			marketmetrics.Counter{Name: "arb_archive_segments_total", Labels: lbl("result", "dropped"), Value: float64(s.Dropped)},
			marketmetrics.Counter{Name: "arb_archive_incomplete_ms_total", Labels: lbl(), Value: float64(s.IncompleteMS)},
			marketmetrics.Counter{Name: "arb_market_rejected_records_total", Labels: lbl(), Value: float64(l.Rejected())},
		)
	}
	return out
}

// newReducer builds the market's reducer for its archive format.
func newReducer(feeds FeedsFile, m MarketConfig, epoch string) (archive.Reducer, error) {
	if m.Format == "" || m.Format == archive.FormatBinanceDepth {
		return archive.NewBinanceReducer(book.New(book.Config{
			Mode: feeds.Mode, Venue: m.Exchange, Instrument: m.Instrument,
			BaseAssetID: m.BaseAssetID, QuoteAssetID: m.QuoteAssetID,
			CatalogVersion: feeds.CatalogVersion, Epoch: epoch, MaxAgeMS: feeds.MaxAgeMS,
		})), nil
	}
	return formats.NewReducer(m.Format, l2.Config{
		Mode: feeds.Mode, Venue: m.Exchange, Symbol: m.Symbol, Instrument: m.Instrument,
		BaseAssetID: m.BaseAssetID, QuoteAssetID: m.QuoteAssetID,
		CatalogVersion: feeds.CatalogVersion, Epoch: epoch, MaxAgeMS: feeds.MaxAgeMS,
	})
}
