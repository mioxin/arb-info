// Command pricing-verify replays one recorded pricing case and verifies
// the complete computed result against the independent expectation. It
// exits nonzero on any mismatch or malformed case and always prints the
// observation, so the qa-pricing gate can retain the evidence.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/mioxin/arb-info/internal/pricing"
)

func main() {
	casePath := flag.String("case", "", "path to the case JSON file")
	flag.Parse()
	if *casePath == "" {
		fmt.Fprintln(os.Stderr, "usage: pricing-verify -case <case.json>")
		os.Exit(2)
	}
	c, err := pricing.LoadCase(*casePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pricing-verify: %v\n", err)
		os.Exit(2)
	}
	result, diff, runErr := c.Diff()
	report := map[string]any{
		"case":   c.Name,
		"result": result,
	}
	raw, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(raw))
	if runErr != nil {
		fmt.Fprintf(os.Stderr, "pricing-verify: %v\n", runErr)
		os.Exit(1)
	}
	if diff != "" {
		fmt.Fprintf(os.Stderr, "pricing-verify: case %s: mismatch at %s\n", c.Name, diff)
		os.Exit(1)
	}
}
