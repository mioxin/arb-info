// Command book-verify replays one synthetic depth-stream case and verifies
// its checkpoints. It exits nonzero on any violation and always writes the
// observation report, so the qa-book gate can retain the evidence.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/mioxin/arb-info/internal/book"
)

func main() {
	casePath := flag.String("case", "", "path to the case JSON file")
	flag.Parse()
	if *casePath == "" {
		fmt.Fprintln(os.Stderr, "usage: book-verify -case <case.json>")
		os.Exit(2)
	}
	c, events, err := book.LoadCase(*casePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "book-verify: %v\n", err)
		os.Exit(2)
	}
	observations, runErr := book.Run(c, events)
	report := map[string]any{
		"case":         c.Name,
		"events":       len(events),
		"observations": observations,
	}
	raw, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(raw))
	if runErr != nil {
		fmt.Fprintf(os.Stderr, "book-verify: %v\n", runErr)
		os.Exit(1)
	}
}
