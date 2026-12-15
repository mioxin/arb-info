package enginehost

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/mioxin/arb-info/internal/engine"
)

func TestParseDelay(t *testing.T) {
	tests := []struct {
		name, spec, partition string
		d                     time.Duration
		ok                    bool
	}{
		{"valid", "synthetic_ETH:4s", "synthetic_ETH", 4 * time.Second, true},
		{"no separator", "synthetic_ETH", "", 0, false},
		{"empty partition", ":4s", "", 0, false},
		{"bad duration", "synthetic_ETH:soon", "", 0, false},
		{"zero duration", "synthetic_ETH:0s", "", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, d, err := ParseDelay(tt.spec)
			if (err == nil) != tt.ok || p != tt.partition || d != tt.d {
				t.Fatalf("ParseDelay(%q) = %q, %v, %v", tt.spec, p, d, err)
			}
		})
	}
}

func TestDelayPartitionHoldsOnlyItsPartition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := &sink{}
		s, err := DelayPartition(out, "slow", 4*time.Second, nil)
		if err != nil {
			t.Fatal(err)
		}
		w := engine.Withdrawal{Type: "signal.withdraw.v1", EpisodeID: "e", Revision: 2}
		if err := s.Publish(w, "slow"); err != nil {
			t.Fatal(err)
		}
		if err := s.Publish(w, "fast"); err != nil {
			t.Fatal(err)
		}
		if _, parts := out.snapshot(); len(parts) != 1 || parts[0] != "fast" {
			t.Fatalf("before the delay the sink got %v, want only the other partition", parts)
		}
		time.Sleep(4*time.Second - time.Nanosecond)
		synctest.Wait()
		if _, parts := out.snapshot(); len(parts) != 1 {
			t.Fatalf("delayed mutation arrived early: %v", parts)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if _, parts := out.snapshot(); len(parts) != 2 || parts[1] != "slow" {
			t.Fatalf("after the delay the sink got %v", parts)
		}
	})
}
