package lifecycle

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/natsconn/natsconntest"
	"github.com/mioxin/arb-info/internal/topology"
)

func TestEngineOptionsRetention(t *testing.T) {
	for configured, want := range map[time.Duration]time.Duration{0: 7 * 24 * time.Hour, time.Hour: time.Hour} {
		o := EngineOptions{NATSURL: "nats://x", NATSSeed: "x", PostgresDSN: "postgres://x", RedisURL: "redis://x", Retention: configured}
		if err := o.defaults(); err != nil || o.Retention != want {
			t.Errorf("retention %s becomes %s (%v), want %s", configured, o.Retention, err, want)
		}
	}
}

// NATS never answers here; the end of the process must end the wait.
func TestNewEngineWaitsForNATS(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := NewEngine(ctx, EngineOptions{
		NATSURL: "nats://127.0.0.1:1", NATSSeed: natsconntest.Seed(t), PostgresDSN: "postgres://x", RedisURL: "redis://x",
		Topology: topology.Config{Assets: []topology.Asset{{AssetID: "synthetic:ETH"}}},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NewEngine() = %v, want a wait until the context ends", err)
	}
}

func TestEngineOptionsDelayPartition(t *testing.T) {
	tests := []struct {
		name    string
		spec    string
		wantErr bool
	}{
		{name: "topology partition", spec: "synthetic_ETH:4s"},
		{name: "unknown partition", spec: "synthetic_EHT:4s", wantErr: true},
		{name: "malformed", spec: "synthetic_ETH", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := EngineOptions{
				NATSURL: "nats://x", NATSSeed: "x", PostgresDSN: "postgres://x", RedisURL: "redis://x",
				Topology:       topology.Config{Assets: []topology.Asset{{AssetID: "synthetic:ETH"}}},
				DelayPartition: tt.spec,
				Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			err := o.defaults()
			if (err != nil) != tt.wantErr {
				t.Fatalf("defaults() error = %v, want error %v", err, tt.wantErr)
			}
			if err == nil && (o.delayed != "synthetic_ETH" || o.delay != 4*time.Second) {
				t.Errorf("parsed %q %s, want synthetic_ETH 4s", o.delayed, o.delay)
			}
		})
	}
}
