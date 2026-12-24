// Command accessctl bootstraps and repairs access from the operator's shell
// with the database credentials in POSTGRES_DSN, those of arb_api
// (db/privileges.md):
//
//	accessctl invite -role admin -grants api,bot,channel -ttl 24h
//
// invite prints one invitation token, once, to standard output; the token
// is not stored anywhere else.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mioxin/arb-info/internal/access"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "accessctl:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: accessctl invite [flags]")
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
	svc := access.NewService(pool, access.Config{})

	switch args[0] {
	case "invite":
		fs := flag.NewFlagSet("invite", flag.ContinueOnError)
		role := fs.String("role", access.RoleMember, "admin or member")
		grants := fs.String("grants", access.GrantAPI, "comma-separated grants: api, bot, channel")
		ttl := fs.Duration("ttl", 24*time.Hour, "lifetime, at most 168h")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		var gs []string
		for g := range strings.SplitSeq(*grants, ",") {
			if g = strings.TrimSpace(g); g != "" {
				gs = append(gs, g)
			}
		}
		inv, err := svc.CreateInvitation(ctx, pgtype.UUID{}, *role, gs, *ttl)
		if err != nil {
			return err
		}
		fmt.Printf("invitation %s expires %s\n%s\n", inv.ID, inv.ExpiresAt.UTC().Format(time.RFC3339), inv.Token)
		return nil
	}
	return fmt.Errorf("unknown command %q", args[0])
}
