// Command telegram-fake serves the in-repo Bot API double
// (internal/notify/telegramtest) for local QA. It listens on a loopback
// address only; point the notifier at it with TELEGRAM_API_URL and
// TELEGRAM_ALLOW_INSECURE_API_URL=1. Faults, updates and chat state are
// driven through its /control/ endpoints.
package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/mioxin/arb-info/internal/notify/telegramtest"
)

func main() {
	addr := flag.String("listen", "127.0.0.1:18081", "loopback listen address")
	flag.Parse()
	host, _, err := net.SplitHostPort(*addr)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		log.Fatal("telegram-fake: -listen must be a loopback IP and port")
	}
	srv := &http.Server{Addr: *addr, Handler: telegramtest.New(), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
