// Command load-verify prepares and judges load runs
// (docs/operations/targets.md). It runs from the repository root:
//
//	load-verify render -run steady|burst|soak [-rate N] -out DIR
//	load-verify env -out FILE
//
// render expands qa/load/profile.yaml into the feeds, topology and
// partitions files of the services. env records the machine a run is
// measured on, without anything that identifies it. It measures the disk of
// FILE, which must be the one that holds the database volumes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"

	"github.com/mioxin/arb-info/internal/loadprofile"
)

const usage = `usage: load-verify render -run steady|burst|soak [-rate N] -out DIR
       load-verify env -out FILE   (on the disk that holds the database volumes)
both take -profile FILE (default qa/load/profile.yaml)`

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "load-verify:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	profileFile := fs.String("profile", "qa/load/profile.yaml", "load profile")
	out := fs.String("out", "", "output directory of render, output file of env")
	parse := func() (loadprofile.Profile, error) {
		if err := fs.Parse(args[1:]); err != nil {
			return loadprofile.Profile{}, err
		}
		if *out == "" || fs.NArg() != 0 {
			return loadprofile.Profile{}, errors.New(usage)
		}
		return loadprofile.Load(".", *profileFile)
	}
	switch args[0] {
	case "render":
		kind := fs.String("run", "", "steady, burst or soak")
		rate := fs.Int("rate", 0, "updates per second of every market; between the bursts of a burst run; not for a soak")
		profile, err := parse()
		if err != nil {
			return err
		}
		files, err := profile.Render(*kind, *rate)
		if err != nil {
			return err
		}
		return files.Write(*out)
	case "env":
		profile, err := parse()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		record, err := recordEnvironment(ctx, filepath.Dir(*out), *profileFile, profile.Input.Fees, "compose.yaml")
		if err != nil {
			return err
		}
		raw, err := json.MarshalIndent(record, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(*out, append(raw, '\n'), 0o644)
	}
	return fmt.Errorf("unknown command %q\n%s", args[0], usage)
}
