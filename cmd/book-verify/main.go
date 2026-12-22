// Command book-verify replays one synthetic depth-stream case and verifies
// its checkpoints. -venue binance (the default) uses the Binance driver in
// internal/book; bybit, okx and bitget cases replay through the archive
// Reducer seam (internal/marketdata/bookcase). It exits nonzero on any
// violation and always writes the observation report, so the qa-book gate can
// retain the evidence.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/mioxin/arb-info/internal/book"
	"github.com/mioxin/arb-info/internal/marketdata/bookcase"
)

func main() {
	casePath := flag.String("case", "", "path to the case JSON file")
	venue := flag.String("venue", "binance", "case driver: binance, bybit, okx or bitget")
	flag.Parse()
	if *casePath == "" {
		fmt.Fprintln(os.Stderr, "usage: book-verify [-venue binance|bybit|okx|bitget] -case <case.json>")
		os.Exit(2)
	}
	var (
		name         string
		events       int
		observations []book.Observation
		runErr       error
	)
	switch *venue {
	case "binance":
		c, evs, err := book.LoadCase(*casePath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "book-verify: %v\n", err)
			os.Exit(2)
		}
		name, events = c.Name, len(evs)
		observations, runErr = book.Run(c, evs)
	case "bybit", "okx", "bitget":
		c, lines, err := bookcase.Load(*casePath)
		if err == nil && c.Config.Venue != *venue {
			err = fmt.Errorf("case venue %q is not %q", c.Config.Venue, *venue)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "book-verify: %v\n", err)
			os.Exit(2)
		}
		name, events = c.Name, len(lines)
		observations, runErr = bookcase.Run(c, lines)
	default:
		fmt.Fprintf(os.Stderr, "book-verify: unknown venue %q\n", *venue)
		os.Exit(2)
	}
	report := map[string]any{
		"case":         name,
		"venue":        *venue,
		"events":       events,
		"observations": observations,
	}
	raw, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(raw))
	if runErr != nil {
		fmt.Fprintf(os.Stderr, "book-verify: %v\n", runErr)
		os.Exit(1)
	}
}
