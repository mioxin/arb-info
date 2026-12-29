// Command notifier evaluates alert rules on the engine's lifecycle stream,
// keeps the delivery outbox and, with a bot token, delivers it to Telegram
// and manages the private channel's membership (docs/contracts/v1/README.md,
// "Notifier"; docs/decisions/notifier.md).
//
// Environment: POSTGRES_DSN, NATS_URL, NATS_NKEY_SEED (the key of the NATS
// user notifier), CONSUMER_ACK_WAIT (default 12s), TELEGRAM_BOT_TOKEN_FILE
// (the token, file only), WEB_BASE_URL (required with a token),
// SENDER_WORKERS (4-8, default 6), and for a local Bot API double
// TELEGRAM_API_URL with TELEGRAM_ALLOW_INSECURE_API_URL=1 (loopback hosts
// only).
package main

import (
	"github.com/mioxin/arb-info/internal/notify"
	"github.com/mioxin/arb-info/internal/service"
)

func main() {
	service.MainApp("notifier", notify.App)
}
