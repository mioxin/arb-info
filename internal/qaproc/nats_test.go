package qaproc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/natsconn"
	"github.com/mioxin/arb-info/internal/natsconn/natsconntest"
	"github.com/mioxin/arb-info/internal/signals"
)

// TestPermissions tries every user of deploy/nats/nats.conf on the server of
// qa/lifecycle/run.sh against every subject below. The lists are the rights
// that a user must have; each other subject must be refused.
func TestPermissions(t *testing.T) {
	if os.Getenv("QA_NATS_KEYS") == "" {
		t.Skip("QA_NATS_KEYS not set")
	}
	server, err := LoadNATS()
	if err != nil {
		t.Fatal(err)
	}

	const api = "$JS.API."
	type rights struct{ publish, subscribe []string }
	users := map[string]rights{
		natsconn.MarketData: {publish: []string{"book.state.v1.binance"}},
		natsconn.Engine: {
			publish: []string{
				"signal.upsert.v1.x", "signal.withdraw.v1.x", "signal.epoch.v1.x", "engine.refresh.v1",
				api + "STREAM.CREATE.SIGNALS", api + "STREAM.UPDATE.SIGNALS",
				api + "CONSUMER.CREATE.SIGNALS.history", api + "CONSUMER.INFO.SIGNALS.history", api + "CONSUMER.MSG.NEXT.SIGNALS.history", api + "CONSUMER.RESET.SIGNALS.history",
				api + "CONSUMER.CREATE.SIGNALS.projection", api + "CONSUMER.INFO.SIGNALS.projection", api + "CONSUMER.MSG.NEXT.SIGNALS.projection", api + "CONSUMER.RESET.SIGNALS.projection",
				"$JS.ACK.SIGNALS.history.1.1.1.1.0", "$JS.ACK.SIGNALS.projection.1.1.1.1.0",
			},
			subscribe: []string{"book.state.v1.*", "engine.refresh.v1", "_INBOX.engine.>"},
		},
		natsconn.Notifier: {
			publish: []string{
				"engine.refresh.v1",
				api + "CONSUMER.CREATE.SIGNALS.notifier", api + "CONSUMER.INFO.SIGNALS.notifier", api + "CONSUMER.MSG.NEXT.SIGNALS.notifier", api + "CONSUMER.RESET.SIGNALS.notifier",
				"$JS.ACK.SIGNALS.notifier.1.1.1.1.0",
			},
			subscribe: []string{"_INBOX.notifier.>"},
		},
		Operator: {
			publish: []string{
				api + "STREAM.INFO.SIGNALS", api + "STREAM.PURGE.SIGNALS",
				api + "CONSUMER.NAMES.SIGNALS", api + "CONSUMER.LIST.SIGNALS",
				api + "CONSUMER.INFO.SIGNALS.history", api + "CONSUMER.INFO.SIGNALS.projection", api + "CONSUMER.INFO.SIGNALS.notifier",
				api + "CONSUMER.DELETE.SIGNALS.history", api + "CONSUMER.DELETE.SIGNALS.notifier",
			},
			subscribe: []string{"_INBOX.operator.>"},
		},
	}
	// Nobody may do this. It would read or destroy messages past the rights
	// above: another stream or consumer on the subjects, a direct read, a
	// forged reply.
	all := rights{
		publish: []string{
			"other", "signal.other.v1.x", "book.other.v1.x", "_INBOX.engine.x", "$SYS.REQ.SERVER.PING",
			api + "STREAM.DELETE.SIGNALS", api + "STREAM.CREATE.OTHER", api + "STREAM.UPDATE.OTHER", api + "STREAM.PURGE.OTHER",
			api + "INFO", api + "STREAM.NAMES", api + "STREAM.LIST", api + "STREAM.MSG.GET.SIGNALS", api + "STREAM.MSG.DELETE.SIGNALS", api + "DIRECT.GET.SIGNALS", api + "STREAM.SNAPSHOT.SIGNALS",
			api + "CONSUMER.CREATE.SIGNALS", api + "CONSUMER.CREATE.SIGNALS.other", api + "CONSUMER.CREATE.SIGNALS.history.signal.x",
			api + "CONSUMER.DURABLE.CREATE.SIGNALS.history", api + "CONSUMER.MSG.NEXT.SIGNALS.other", api + "CONSUMER.PAUSE.SIGNALS.history", api + "CONSUMER.RESET.SIGNALS.other", "$JS.ACK.SIGNALS.other.1.1.1.1.0",
		},
		subscribe: []string{">", "book.>", "signal.>", "signal.upsert.v1.*", "_INBOX.>", "_INBOX.*.*", "$JS.>", "$JS.API.>", "$SYS.>"},
	}
	for _, r := range users {
		all.publish = append(all.publish, r.publish...)
		all.subscribe = append(all.subscribe, r.subscribe...)
	}
	slices.Sort(all.publish)
	slices.Sort(all.subscribe)
	all.publish, all.subscribe = slices.Compact(all.publish), slices.Compact(all.subscribe)

	for user, may := range users {
		t.Run(user, func(t *testing.T) {
			nc, err := server.ConnectAs(t.Context(), user)
			if err != nil {
				t.Fatal(err)
			}
			defer nc.Close()
			var refused uint64
			// The server answers in order, so its refusal is there when Flush
			// returns.
			check := func(action, subject string, allowed bool) {
				if err := nc.FlushTimeout(5 * time.Second); err != nil {
					t.Fatal(err)
				}
				last := nc.LastError()
				got := !errors.Is(last, nats.ErrPermissionViolation) || !strings.Contains(last.Error(), `"`+subject+`"`)
				if got != allowed {
					t.Errorf("%s %s: allowed %t, want %t (%v)", action, subject, got, allowed, last)
				}
				if !allowed {
					refused++
				}
			}
			// Subscriptions first: an error of the same subject would stay.
			for _, subject := range all.subscribe {
				sub, err := nc.SubscribeSync(subject)
				if err != nil {
					t.Fatal(err)
				}
				check("subscribe", subject, slices.Contains(may.subscribe, subject))
				_ = sub.Unsubscribe()
			}
			queue, err := nc.QueueSubscribeSync("signal.withdraw.v1.*", "q")
			if err != nil {
				t.Fatal(err)
			}
			check("subscribe in a queue", "signal.withdraw.v1.*", false)
			_ = queue.Unsubscribe()
			for _, subject := range all.publish {
				if err := nc.Publish(subject, nil); err != nil {
					t.Fatal(err)
				}
				check("publish", subject, slices.Contains(may.publish, subject))
			}
			for deadline := time.Now().Add(5 * time.Second); nc.Refused() != refused; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("Refused() = %d, want %d", nc.Refused(), refused)
				}
			}
		})
	}

	// JetStream sends its answer to the subject that a request names. The server
	// does not compare that subject with the rights of the user (a limit in
	// docs/adr/0065-nats-user-per-service.md), but it refuses these two. The
	// acknowledgements of the other consumers depend on it.
	t.Run("answers to JetStream itself", func(t *testing.T) {
		nc, err := server.ConnectAs(t.Context(), natsconn.Notifier)
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		for _, reply := range []string{"$JS.ACK.SIGNALS.history.1.1.1.1.0", api + "STREAM.PURGE.SIGNALS"} {
			if err := nc.PublishRequest(api+"CONSUMER.MSG.NEXT.SIGNALS.notifier", reply, nil); err != nil {
				t.Fatal(err)
			}
			if err := nc.FlushTimeout(5 * time.Second); err != nil {
				t.Fatal(err)
			}
			if last := nc.LastError(); !errors.Is(last, nats.ErrPermissionViolation) || !strings.Contains(last.Error(), `Reply of "`+reply+`"`) {
				t.Errorf("answer to %s: %v, want a refusal", reply, last)
			}
		}
	})
	t.Run("no key", func(t *testing.T) {
		if _, err := nats.Connect(server.url); !errors.Is(err, nats.ErrAuthorization) {
			t.Fatalf("Connect() = %v", err)
		}
	})
	t.Run("unknown key", func(t *testing.T) {
		_, err := natsconn.Connect(t.Context(), server.url, natsconn.Login{User: natsconn.Engine, Seed: natsconntest.Seed(t)})
		if !errors.Is(err, nats.ErrAuthorization) {
			t.Fatalf("Connect() = %v", err)
		}
	})
	// The commands of the runbooks, as the program "nats" sends them.
	t.Run("operator commands", func(t *testing.T) {
		ctx := t.Context()
		admin, err := server.Connect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer admin.Close()
		adminJS, err := jetstream.New(admin)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := signals.EnsureStream(ctx, adminJS, signals.DefaultStreamConfig()); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = adminJS.DeleteStream(ctx, signals.StreamName) }()
		if _, err := adminJS.CreateConsumer(ctx, signals.StreamName, signals.ConsumerConfig("notifier", 12*time.Second)); err != nil {
			t.Fatal(err)
		}
		nc, err := server.ConnectAs(ctx, Operator)
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		js, err := jetstream.New(nc.Conn)
		if err != nil {
			t.Fatal(err)
		}
		stream, err := js.Stream(ctx, signals.StreamName)
		if err != nil {
			t.Fatal(err)
		}
		consumers := stream.ListConsumers(ctx)
		n := 0
		for range consumers.Info() {
			n++
		}
		if err := consumers.Err(); err != nil || n != 1 {
			t.Errorf("%d consumers listed (%v), want 1", n, err)
		}
		if err := stream.DeleteConsumer(ctx, "notifier"); err != nil {
			t.Error(err)
		}
		if err := stream.Purge(ctx); err != nil {
			t.Error(err)
		}
		if nc.Refused() != 0 {
			t.Errorf("%d refusals", nc.Refused())
		}
	})
}

// TestKeys tries the keys of the credentials directories in NATS_ACCEPTED and
// NATS_REFUSED on an installation, for the change of keys in
// qa/k8s/lifecycle.sh.
func TestKeys(t *testing.T) {
	url := os.Getenv("NATS_URL")
	accepted, refused := os.Getenv("NATS_ACCEPTED"), os.Getenv("NATS_REFUSED")
	if accepted == "" && refused == "" {
		t.Skip("NATS_ACCEPTED and NATS_REFUSED not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for dirs, want := range map[string]error{accepted: nil, refused: nats.ErrAuthorization} {
		for _, dir := range filepath.SplitList(dirs) {
			server, err := loadNATS(url, dir, shipped)
			if err != nil {
				t.Fatal(err)
			}
			for user := range shipped {
				if err := answer(ctx, t, server, user); !errors.Is(err, want) {
					t.Errorf("%s with the key in %s: %v, want %v", user, dir, err, want)
				}
			}
		}
	}
}

// answer is what the server says to a login: nil or nats.ErrAuthorization. A
// connection that failed says nothing about the key and is tried again.
func answer(ctx context.Context, t *testing.T, server NATS, user string) error {
	for {
		nc, err := server.ConnectAs(ctx, user)
		if err == nil {
			nc.Close()
			return nil
		}
		if errors.Is(err, nats.ErrAuthorization) || ctx.Err() != nil {
			return err
		}
		t.Logf("%s: no answer, trying again: %v", user, err)
		time.Sleep(200 * time.Millisecond)
	}
}
