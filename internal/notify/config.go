package notify

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"time"

	"github.com/mioxin/arb-info/internal/notify/telegram"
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

// Sender worker pool size: SENDER_WORKERS, default 6, allowed 4 to 8.
const (
	defaultSenderWorkers = 6
	minSenderWorkers     = 4
	maxSenderWorkers     = 8
)

// Config configures the notifier process.
type Config struct {
	// PostgresDSN logs in as arb_notifier.
	PostgresDSN string
	NATSURL     string
	// NATSSeed is the key of the NATS user notifier.
	NATSSeed string
	// AckWait is CONSUMER_ACK_WAIT; a third of it bounds each handling
	// attempt and is the pool's statement_timeout.
	AckWait time.Duration
	Logger  *slog.Logger

	// BotTokenFile (TELEGRAM_BOT_TOKEN_FILE) holds the bot token; without
	// it nothing is sent and the sender is recorded as disabled.
	BotTokenFile string
	// TelegramAPIURL (TELEGRAM_API_URL) overrides the Bot API origin; an
	// override needs AllowInsecureAPIURL (TELEGRAM_ALLOW_INSECURE_API_URL=1)
	// and a loopback host, because every request carries the token.
	TelegramAPIURL      string
	AllowInsecureAPIURL bool
	// WebBaseURL (WEB_BASE_URL) is the web UI origin alert links point to;
	// required with a bot token.
	WebBaseURL string
	// SenderWorkers (SENDER_WORKERS) bounds the concurrent sends.
	SenderWorkers int
}

// LoadConfig reads POSTGRES_DSN, NATS_URL, NATS_NKEY_SEED, CONSUMER_ACK_WAIT
// and the Telegram settings through getenv and validates them. The token is
// accepted only from a file: TELEGRAM_BOT_TOKEN is refused.
func LoadConfig(getenv func(string) string) (Config, error) {
	c := Config{
		PostgresDSN: getenv("POSTGRES_DSN"), NATSURL: getenv("NATS_URL"), NATSSeed: getenv("NATS_NKEY_SEED"), AckWait: DefaultAckWait,
		BotTokenFile: getenv("TELEGRAM_BOT_TOKEN_FILE"), TelegramAPIURL: getenv("TELEGRAM_API_URL"),
		AllowInsecureAPIURL: getenv("TELEGRAM_ALLOW_INSECURE_API_URL") == "1",
		WebBaseURL:          getenv("WEB_BASE_URL"), SenderWorkers: defaultSenderWorkers,
	}
	if raw := getenv("CONSUMER_ACK_WAIT"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return Config{}, errors.New("notify: invalid CONSUMER_ACK_WAIT")
		}
		c.AckWait = d
	}
	if getenv("TELEGRAM_BOT_TOKEN") != "" {
		return Config{}, errors.New("notify: TELEGRAM_BOT_TOKEN is not accepted; mount the token and set TELEGRAM_BOT_TOKEN_FILE")
	}
	if raw := getenv("SENDER_WORKERS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, errors.New("notify: invalid SENDER_WORKERS")
		}
		c.SenderWorkers = n
	}
	return c, c.validate()
}

func (c Config) validate() error {
	switch {
	case c.PostgresDSN == "" || c.NATSURL == "" || c.NATSSeed == "":
		return errors.New("notify: POSTGRES_DSN, NATS_URL and NATS_NKEY_SEED are required")
	case c.AckWait/3 <= 0:
		return errors.New("notify: CONSUMER_ACK_WAIT is too short")
	case c.AckWait/3 > maxAttempt:
		return fmt.Errorf("notify: CONSUMER_ACK_WAIT %s: a third of it must not exceed %s, the arb_notifier session timeouts", c.AckWait, maxAttempt)
	}
	if _, err := telegram.CheckAPIURL(c.TelegramAPIURL, c.AllowInsecureAPIURL); err != nil {
		return err
	}
	if c.BotTokenFile == "" {
		return nil
	}
	if c.SenderWorkers < minSenderWorkers || c.SenderWorkers > maxSenderWorkers {
		return fmt.Errorf("notify: SENDER_WORKERS must be between %d and %d", minSenderWorkers, maxSenderWorkers)
	}
	u, err := url.Parse(c.WebBaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" {
		return errors.New("notify: WEB_BASE_URL must be an absolute http(s) URL without credentials, query or fragment")
	}
	return nil
}
