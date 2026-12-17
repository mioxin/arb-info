package notify

import (
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// DefaultAckWait is the notifier durable's redelivery delay. It is shorter
// than the engine consumers' 30 s: each handling attempt (AckWait/3) must
// end within the arb_notifier session timeouts.
const DefaultAckWait = 12 * time.Second

// maxAttempt is the arb_notifier role's statement_timeout and
// idle_in_transaction_session_timeout (deploy/compose/provision-roles.sql).
// A handling attempt longer than that could outlive a frozen leader's
// session, which those timeouts exist to end.
const maxAttempt = 5 * time.Second

// Config configures the notifier process.
type Config struct {
	// PostgresDSN logs in as arb_notifier.
	PostgresDSN string
	NATSURL     string
	// AckWait is CONSUMER_ACK_WAIT; a third of it bounds each handling
	// attempt and is the pool's statement_timeout.
	AckWait time.Duration
	Logger  *slog.Logger
}

// LoadConfig reads POSTGRES_DSN, NATS_URL and CONSUMER_ACK_WAIT through
// getenv and validates them.
func LoadConfig(getenv func(string) string) (Config, error) {
	c := Config{PostgresDSN: getenv("POSTGRES_DSN"), NATSURL: getenv("NATS_URL"), AckWait: DefaultAckWait}
	if raw := getenv("CONSUMER_ACK_WAIT"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return Config{}, errors.New("notify: invalid CONSUMER_ACK_WAIT")
		}
		c.AckWait = d
	}
	return c, c.validate()
}

func (c Config) validate() error {
	switch {
	case c.PostgresDSN == "" || c.NATSURL == "":
		return errors.New("notify: POSTGRES_DSN and NATS_URL are required")
	case c.AckWait/3 <= 0:
		return errors.New("notify: CONSUMER_ACK_WAIT is too short")
	case c.AckWait/3 > maxAttempt:
		return fmt.Errorf("notify: CONSUMER_ACK_WAIT %s: a third of it must not exceed %s, the arb_notifier session timeouts", c.AckWait, maxAttempt)
	}
	return nil
}
