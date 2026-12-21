package notify

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// clock is the time source of the Telegram side (sender, limiters, probes
// and the membership reconciler). Every time those components compare in
// PostgreSQL is passed from it, so tests drive them with a fake clock.
type clock interface {
	Now() time.Time
	// Sleep waits for d or until ctx ends.
	Sleep(ctx context.Context, d time.Duration) error
}

// systemClock is the wall clock.
type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// timestamptz converts a clock reading for a query parameter.
func timestamptz(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }
