package marketdata

import (
	"context"
	"errors"
	"testing"
	"time"
)

// NATS never answers here; the end of the process must end the wait.
func TestNewWaitsForNATS(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := New(ctx, Options{NATSURL: "nats://127.0.0.1:1"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("New() = %v, want a wait until the context ends", err)
	}
}
