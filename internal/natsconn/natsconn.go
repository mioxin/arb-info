// Package natsconn connects a process to NATS as one of the users of
// deploy/nats/nats.conf.
package natsconn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	"golang.org/x/time/rate"
)

const (
	// limit is for one connection. The HTTP server does not run yet, so
	// the engine with its two connections must stay well below the 60 s
	// after which the liveness probe of the charts kills the process.
	limit    = 10 * time.Second
	interval = 250 * time.Millisecond
)

var errLimit = fmt.Errorf("not reachable within %v", limit)

// The users of deploy/nats/nats.conf that are services.
const (
	Engine     = "engine"
	MarketData = "market-data"
	Notifier   = "notifier"
)

// Login is a user and the seed of its key, NATS_NKEY_SEED.
type Login struct {
	User string
	Seed string
}

func (l Login) options() ([]nats.Option, error) {
	key, err := nkeys.FromSeed([]byte(l.Seed))
	if err != nil {
		return nil, fmt.Errorf("NATS_NKEY_SEED: %w", err)
	}
	public, err := key.PublicKey()
	if err != nil {
		return nil, fmt.Errorf("NATS_NKEY_SEED: %w", err)
	}
	return []nats.Option{
		nats.Nkey(public, key.Sign),
		// A user may read its own replies only.
		nats.CustomInboxPrefix("_INBOX." + l.User),
	}, nil
}

// Conn is a connection that counts and logs what the server refuses.
type Conn struct {
	*nats.Conn
	refused atomic.Uint64
	deaf    atomic.Bool
	// One limit for all lines except refused subscriptions: books are published
	// many times a second, and a stream of refused ones can hide another
	// reason. The log of the server has every refusal.
	log rate.Sometimes
}

// Connect is nats.Connect as a user, which tries again, for at most limit,
// while the server is not reachable: a cluster refuses the connections of a
// new pod until its policy controller knows the pod. Any other error, such as
// a wrong key, is final. The end of ctx ends the wait, at the latest when the
// dial in progress ends (nats.DefaultTimeout).
//
// Once connected it reconnects for ever, also while the server refuses the
// key. By default nats.go closes the connection after the second refusal, and
// the service would go on without it when the server knows the key again.
//
// SkipHostLookup leaves the name to that dial: the lookup of nats.go before
// it has no time limit, so a silent DNS server would hold up the start.
//
// nats.RetryOnFailedConnect does not fit: it returns before a connection
// exists, also retries wrong credentials, and its interval would apply to
// every later reconnect as well.
func Connect(ctx context.Context, url string, login Login, options ...nats.Option) (*Conn, error) {
	identity, err := login.options()
	if err != nil {
		return nil, err
	}
	c := &Conn{log: rate.Sometimes{First: 5, Interval: 10 * time.Second}}
	options = slices.Concat([]nats.Option{
		nats.Name(login.User), nats.SkipHostLookup(), nats.MaxReconnects(-1), nats.IgnoreAuthErrorAbort(), nats.ErrorHandler(c.report),
		nats.ReconnectErrHandler(c.notReconnected),
		// The client has subscribed again by then, and its handlers run in
		// order: a new refusal comes after this.
		nats.ReconnectHandler(func(*nats.Conn) { c.deaf.Store(false) }),
	}, identity, options)
	if c.Conn, err = retry(ctx, func() (*nats.Conn, error) { return nats.Connect(url, options...) }); err != nil {
		return nil, err
	}
	return c, nil
}

func retry(ctx context.Context, connect func() (*nats.Conn, error)) (*nats.Conn, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, limit, errLimit)
	defer cancel()
	for attempt := 1; ; attempt++ {
		nc, err := connect()
		if err == nil || !unreachable(err) {
			return nc, err
		}
		if attempt == 1 {
			slog.Warn("NATS not reachable yet; trying again", "limit", limit, "error", err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", context.Cause(ctx), err)
		case <-time.After(interval):
		}
	}
}

// unreachable reports whether no connection was made at all. nats.go
// replaces a refused connection by ErrNoServers.
func unreachable(err error) bool {
	op, ok := errors.AsType[*net.OpError](err)
	return errors.Is(err, nats.ErrNoServers) || ok && op.Op == "dial"
}

// Refused counts what the server refused on this connection: messages and
// subscriptions without the right to them, and logins after the first one.
func (c *Conn) Refused() uint64 { return c.refused.Load() }

// Deaf reports whether the server refused a subscription of the current
// connection. The service then waits for messages that never come: the
// subscription stays dead until it reconnects, also when the right is back.
func (c *Conn) Deaf() bool { return c.deaf.Load() }

// report makes the errors visible that no call returns. A refused message or
// subscription is one of them: Publish and Subscribe succeed.
func (c *Conn) report(nc *nats.Conn, sub *nats.Subscription, err error) {
	if !errors.Is(err, nats.ErrPermissionViolation) && !errors.Is(err, nats.ErrAuthorization) {
		attrs := []any{"connection", nc.Opts.Name, "error", err}
		if sub != nil {
			attrs = append(attrs, "subject", sub.Subject)
		}
		slog.Warn("NATS reports an error", attrs...)
		return
	}
	// The client gives no other sign of which of the two was refused.
	subscription := strings.Contains(err.Error(), "Subscription to")
	if subscription {
		c.deaf.Store(true)
	}
	refused := c.refused.Add(1)
	line := func() {
		slog.Error("NATS refuses this service; see its key and deploy/nats/nats.conf",
			"connection", nc.Opts.Name, "refused", refused, "error", err)
	}
	if subscription {
		line() // once for each connection, so it needs no limit
		return
	}
	c.log.Do(line)
}

// notReconnected logs why the connection does not come back. Without it a
// server that does not know keys at all would be refused in silence.
func (c *Conn) notReconnected(nc *nats.Conn, err error) {
	if errors.Is(err, nats.ErrAuthorization) {
		return // report has it
	}
	c.log.Do(func() { slog.Warn("no connection to NATS; trying again", "connection", nc.Opts.Name, "error", err) })
}
