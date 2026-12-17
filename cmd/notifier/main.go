// Command notifier evaluates alert rules on the engine's lifecycle stream
// and keeps the delivery outbox (docs/contracts/v1/README.md, "Notifier").
package main

import (
	"github.com/mioxin/arb-info/internal/notify"
	"github.com/mioxin/arb-info/internal/service"
)

func main() {
	service.MainApp("notifier", notify.App)
}
