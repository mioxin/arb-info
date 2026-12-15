package lifecycle

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/mioxin/arb-info/internal/topology"
)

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
				NATSURL: "nats://x", PostgresDSN: "postgres://x", RedisURL: "redis://x",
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
