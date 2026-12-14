package main

import (
	"context"
	"os"

	"github.com/mioxin/arb-info/internal/lifecycle"
	"github.com/mioxin/arb-info/internal/service"
	"github.com/mioxin/arb-info/internal/topology"
)

func main() {
	service.MainApp("api", func(context.Context) (service.App, error) {
		topo, err := topology.Load(os.Getenv("TOPOLOGY_FILE"))
		if err != nil {
			return service.App{}, err
		}
		a, err := lifecycle.NewAPI(os.Getenv("REDIS_URL"), topo, nil)
		if err != nil {
			return service.App{}, err
		}
		return service.App{Routes: a.Handler(), Ready: a.Ready, Run: a.Run, Close: a.Close}, nil
	})
}
