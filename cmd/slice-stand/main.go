package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/mioxin/arb-info/internal/api"
	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/marketdata/bybit"
	"github.com/mioxin/arb-info/internal/projection"
)

type config struct {
	Engine  engine.Config `json:"engine"`
	Binance book.Config   `json:"binance"`
	Bybit   bybit.Config  `json:"bybit"`
}

type replayEvent struct {
	Venue   string
	At      int64
	Index   int
	Binance *book.Event
	Bybit   *bybit.Event
}

type runtimeState struct {
	mu           sync.RWMutex
	phase        string
	clock        int64
	cursor       int64
	startCh      chan struct{}
	startOnce    sync.Once
	verifierCh   chan struct{}
	verifierOnce sync.Once
}

func (s *runtimeState) snapshot() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return map[string]any{"phase": s.phase, "clock_ms": s.clock, "cursor": s.cursor}
}

func (s *runtimeState) setClock(now int64) {
	s.mu.Lock()
	s.clock = now
	s.mu.Unlock()
}

func (s *runtimeState) setPhase(phase string) {
	s.mu.Lock()
	s.phase = phase
	s.mu.Unlock()
}

func (s *runtimeState) setCursor(cursor int64) {
	s.mu.Lock()
	s.cursor = cursor
	s.mu.Unlock()
}

func main() {
	caseDir := flag.String("case", "testdata/slice/golden-slice", "synthetic replay case directory")
	addr := flag.String("addr", "127.0.0.1:8901", "HTTP listen address")
	staticDir := flag.String("static", "frontend/dist", "frontend build directory")
	delay := flag.Duration("delay-start", 250*time.Millisecond, "delay before replay starts")
	sweepMS := flag.Int64("sweep-ms", 25, "virtual sweep interval in milliseconds")
	horizonMS := flag.Int64("horizon-ms", 1200, "virtual tail duration after the last event")
	pace := flag.Float64("pace", 0, "wall-clock milliseconds per virtual millisecond; zero means no pacing")
	waitStart := flag.Bool("wait-start", false, "wait for POST /v1/start before replay")
	flag.Parse()

	cfg, err := loadConfig(filepath.Join(*caseDir, "config.json"))
	if err != nil {
		log.Fatal(err)
	}
	binanceEvents, err := book.LoadEvents(filepath.Join(*caseDir, "binance.ndjson"))
	if err != nil {
		log.Fatal(err)
	}
	bybitEvents, err := bybit.LoadEvents(filepath.Join(*caseDir, "bybit.ndjson"))
	if err != nil {
		log.Fatal(err)
	}
	events := mergeEvents(binanceEvents, bybitEvents)
	if *sweepMS <= 0 || *horizonMS <= 0 || *pace < 0 {
		log.Fatal("sweep-ms and horizon-ms must be positive; pace must be non-negative")
	}

	state := &runtimeState{
		phase:      "waiting",
		startCh:    make(chan struct{}),
		verifierCh: make(chan struct{}),
	}
	store := projection.NewMemory("slice-view-1", 4096)
	cfg.Engine.Clock = func() int64 {
		state.mu.RLock()
		defer state.mu.RUnlock()
		return state.clock
	}
	view, err := projection.ViewKey(cfg.Engine.PresetVersion, cfg.Engine.RequestedQuote)
	if err != nil {
		log.Fatal(err)
	}
	mirror := projection.NewMirror(store, projection.MirrorConfig{
		Block: 100 * time.Millisecond, Retry: 50 * time.Millisecond, SubscriberBuffer: 1024, Now: cfg.Engine.Clock,
	})
	go func() { _ = mirror.Run(context.Background()) }()
	resolve := func(preset, size string) (string, error) {
		if preset == "" {
			preset = cfg.Engine.PresetVersion
		}
		if size == "" {
			size = cfg.Engine.RequestedQuote
		}
		if key, err := projection.ViewKey(preset, size); err == nil && key == view {
			return key, nil
		}
		return "", fmt.Errorf("unknown preset %q or size %q", preset, size)
	}
	eng, err := engine.New(cfg.Engine)
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("/v1/", api.NewServer(mirror, resolve, cfg.Engine.Clock).Handler())
	mux.HandleFunc("GET /v1/state", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, state.snapshot())
	})
	mux.HandleFunc("GET /v1/clock", func(w http.ResponseWriter, r *http.Request) {
		state.mu.RLock()
		now := state.clock
		state.mu.RUnlock()
		writeJSON(w, map[string]int64{"now_ms": now})
	})
	mux.HandleFunc("POST /v1/start", func(w http.ResponseWriter, r *http.Request) {
		state.startOnce.Do(func() { close(state.startCh) })
		writeJSON(w, map[string]bool{"started": true})
	})
	mux.HandleFunc("POST /v1/verifier-ready", func(w http.ResponseWriter, r *http.Request) {
		state.verifierOnce.Do(func() { close(state.verifierCh) })
		writeJSON(w, map[string]bool{"ready": true})
	})
	// The workspace needs a signed-in user and a view. The stand has no
	// accounts, so it answers with a fixed member and its only view.
	mux.HandleFunc("GET /v1/me", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"user_id": "00000000-0000-0000-0000-000000000001", "username": "slice", "role": "member", "grants": []string{},
		})
	})
	mux.HandleFunc("GET /v1/settings", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{
			"preset_version": cfg.Engine.PresetVersion, "requested_quote": cfg.Engine.RequestedQuote,
		})
	})
	mux.HandleFunc("GET /v1/presets", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, []map[string]any{{
			"preset_version": cfg.Engine.PresetVersion, "quote_asset_id": "synthetic:USDT",
			"quote_budgets": []string{cfg.Engine.RequestedQuote},
			"fee_source":    "synthetic replay case", "reviewed_on": "2026-12-22",
		}})
	})
	mux.Handle("/", staticHandler(*staticDir, *pace))

	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("stand: listen %s: %v", *addr, err)
	}
	server := &http.Server{Handler: mux}
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Printf("stand: %v", err)
		}
	}()
	log.Printf("slice-stand listening on http://%s", *addr)
	go replay(state, store, eng, cfg, events, *delay, *sweepMS, *horizonMS, *pace, *waitStart)
	select {}
}

func loadConfig(path string) (config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return config{}, fmt.Errorf("read config: %w", err)
	}
	var cfg config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return config{}, fmt.Errorf("decode config: %w", err)
	}
	return cfg, nil
}

func mergeEvents(binanceEvents []book.Event, bybitEvents []bybit.Event) []replayEvent {
	out := make([]replayEvent, 0, len(binanceEvents)+len(bybitEvents))
	for i := range binanceEvents {
		ev := binanceEvents[i]
		out = append(out, replayEvent{Venue: "binance", At: ev.ReceivedAtMS, Index: i, Binance: &ev})
	}
	for i := range bybitEvents {
		ev := bybitEvents[i]
		out = append(out, replayEvent{Venue: "bybit", At: ev.ReceivedAtMS, Index: i, Bybit: &ev})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].At != out[j].At {
			return out[i].At < out[j].At
		}
		if out[i].Venue != out[j].Venue {
			return out[i].Venue < out[j].Venue
		}
		return out[i].Index < out[j].Index
	})
	return out
}

func replay(state *runtimeState, store *projection.Memory, eng *engine.Engine, cfg config, events []replayEvent, delay time.Duration, sweepMS, horizonMS int64, pace float64, waitStart bool) {
	if waitStart {
		<-state.startCh
		<-state.verifierCh
	}
	time.Sleep(delay)
	state.setPhase("running")
	var last int64
	binanceBook := book.New(cfg.Binance)
	bybitBook := bybit.New(cfg.Bybit)
	for _, ev := range events {
		if last != 0 && ev.At > last {
			cursor := last
			for cursor+sweepMS < ev.At {
				next := cursor + sweepMS
				if pace > 0 {
					time.Sleep(time.Duration(float64(next-cursor)*pace) * time.Millisecond)
				}
				state.setClock(next)
				applyMutations(state, store, eng.Sweep(next))
				cursor = next
			}
			if pace > 0 && ev.At > cursor {
				time.Sleep(time.Duration(float64(ev.At-cursor)*pace) * time.Millisecond)
			}
		}
		state.setClock(ev.At)
		last = ev.At
		var st book.State
		var err error
		switch ev.Venue {
		case "binance":
			err = applyBinanceEvent(binanceBook, *ev.Binance)
			st = binanceBook.State()
		case "bybit":
			err = applyBybitEvent(bybitBook, *ev.Bybit)
			st = bybitBook.State()
		}
		if err != nil {
			log.Printf("replay %s at %d: %v", ev.Venue, ev.At, err)
			if ev.Venue != "bybit" {
				continue
			}
		}
		if mutations, err := eng.Apply(st); err != nil {
			log.Printf("engine at %d: %v", ev.At, err)
		} else {
			applyMutations(state, store, mutations)
		}
	}
	end := last + horizonMS
	for now := last + sweepMS; now <= end; now += sweepMS {
		if pace > 0 {
			time.Sleep(time.Duration(float64(sweepMS)*pace) * time.Millisecond)
		}
		state.setClock(now)
		applyMutations(state, store, eng.Sweep(now))
	}
	state.setClock(end)
	applyMutations(state, store, eng.Sweep(end))
	state.setPhase("done")
}

func applyMutations(state *runtimeState, store *projection.Memory, mutations []engine.Mutation) {
	for _, mutation := range mutations {
		m, err := projection.FromEngine(mutation)
		if err == nil {
			_, err = store.Apply(context.Background(), m)
		}
		if err != nil {
			log.Printf("store mutation: %v", err)
			continue
		}
		_, gseq, _ := store.Head(context.Background())
		state.setCursor(gseq)
	}
}

func applyBinanceEvent(b *book.Book, ev book.Event) error {
	switch ev.Kind {
	case book.KindSnapshot:
		s, err := ev.Snapshot()
		if err != nil {
			return err
		}
		return b.ApplySnapshot(s, ev.ReceivedAtMS)
	case book.KindDelta:
		d, err := ev.Delta()
		if err != nil {
			return err
		}
		return b.ApplyDelta(d, ev.ReceivedAtMS)
	case book.KindInterrupt:
		return b.Interrupt(ev.Epoch, ev.Reason)
	case book.KindEpoch:
		return b.NewEpoch(ev.Reason)
	default:
		return fmt.Errorf("unknown binance event kind %q", ev.Kind)
	}
}

func applyBybitEvent(b *bybit.Book, ev bybit.Event) error {
	return b.Apply(ev)
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func staticHandler(dir string, wallMSPerVirtualMS float64) http.Handler {
	if _, err := os.Stat(dir); err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "frontend is not built", http.StatusNotFound)
		})
	}
	index, err := os.ReadFile(filepath.Join(dir, "index.html"))
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "frontend index is not available", http.StatusNotFound)
		})
	}
	if wallMSPerVirtualMS <= 0 {
		wallMSPerVirtualMS = 1
	}
	config := []byte(fmt.Sprintf("<script>window.__SLICE_CLOCK_RATE__=%g;</script>", wallMSPerVirtualMS))
	index = bytes.Replace(index, []byte("</head>"), append(config, []byte("</head>")...), 1)
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(index)
			return
		}
		files.ServeHTTP(w, r)
	})
}
