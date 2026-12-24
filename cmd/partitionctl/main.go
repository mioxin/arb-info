// Command partitionctl inspects and moves calculation-partition ownership
// (docs/decisions/partitions.md) with the database credentials in
// POSTGRES_DSN, those of arb_operator (db/privileges.md):
//
//	partitionctl list
//	partitionctl handover [-force] <partition> <from> <to>
//	partitionctl bump <partition>
//
// handover refuses a target instance without a heartbeat in the last 5 s
// unless -force: the partition would stay unserved.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/partition"
)

const usage = "usage: partitionctl list | handover [-force] <partition> <from> <to> | bump <partition>"

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "partitionctl:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// An empty DSN would fall back to libpq defaults and PG* variables.
	dsn := os.Getenv("POSTGRES_DSN")
	if dsn == "" {
		return errors.New("POSTGRES_DSN is missing or invalid")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return errors.New("POSTGRES_DSN is missing or invalid")
	}
	defer pool.Close()
	store := partition.NewStore(pool)

	switch args[0] {
	case "list":
		rows, err := store.List(ctx)
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "PARTITION\tOWNER\tSESSION\tEPOCH\tUPDATED")
		for _, r := range rows {
			session := "-"
			if r.Session != "" {
				session = r.Session[:min(8, len(r.Session))]
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", r.Partition, r.Owner, session, r.Epoch, r.UpdatedAt.UTC().Format(time.RFC3339))
		}
		return w.Flush()
	case "handover":
		fs := flag.NewFlagSet("handover", flag.ContinueOnError)
		force := fs.Bool("force", false, "hand over even if the target has no recent heartbeat")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 3 {
			return errors.New(usage)
		}
		p, from, to := fs.Arg(0), fs.Arg(1), fs.Arg(2)
		epoch, err := store.Handover(ctx, p, from, to, *force)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "%s handed over from %s to %s at epoch %d\n", p, from, to, epoch)
		return nil
	case "bump":
		if len(args) != 2 {
			return errors.New(usage)
		}
		epoch, err := store.Bump(ctx, args[1])
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "%s bumped to epoch %d\n", args[1], epoch)
		return nil
	}
	return fmt.Errorf("unknown command %q\n%s", args[0], usage)
}
