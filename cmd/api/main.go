package main

import (
	"context"
	"errors"
	"os"
	"strconv"

	"github.com/mioxin/arb-info/internal/lifecycle"
	"github.com/mioxin/arb-info/internal/service"
	"github.com/mioxin/arb-info/internal/topology"
)

func main() {
	service.MainApp("api", func(ctx context.Context) (service.App, error) {
		topo, err := topology.Load(os.Getenv("TOPOLOGY_FILE"))
		if err != nil {
			return service.App{}, err
		}
		authPerMinute := 0
		if v := os.Getenv("API_RATE_AUTH_PER_MINUTE"); v != "" {
			if authPerMinute, err = strconv.Atoi(v); err != nil || authPerMinute <= 0 {
				return service.App{}, errors.New("API_RATE_AUTH_PER_MINUTE must be a positive integer")
			}
		}
		a, err := lifecycle.NewAPI(ctx, lifecycle.APIConfig{
			RedisURL:            os.Getenv("REDIS_URL"),
			PostgresDSN:         os.Getenv("POSTGRES_DSN"),
			Topology:            topo,
			TrustedProxies:      os.Getenv("API_TRUSTED_PROXIES"),
			AuthPerMinute:       authPerMinute,
			InsecureCookies:     os.Getenv("API_INSECURE_COOKIES") == "1",
			TelegramBotUsername: os.Getenv("TELEGRAM_BOT_USERNAME"),
		})
		if err != nil {
			return service.App{}, err
		}
		return service.App{Routes: a.Handler(), Ready: a.Ready, Metrics: a.Metrics(), Run: a.Run, Close: a.Close}, nil
	})
}
