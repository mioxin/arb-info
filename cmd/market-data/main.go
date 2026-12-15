package main

import (
	"github.com/mioxin/arb-info/internal/marketdata"
	"github.com/mioxin/arb-info/internal/service"
)

func main() {
	service.MainApp("market-data", marketdata.Build)
}
