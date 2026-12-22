package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/mioxin/arb-info/internal/service"
	"github.com/mioxin/arb-info/internal/signals"
)

// childEnv makes the test binary run the notifier command instead of the
// tests: the failover test needs real processes to stop and resume.
const childEnv = "ARB_NOTIFY_TEST_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(childEnv) == "1" {
		service.MainApp("notifier", App)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestLoadConfig(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(k string) string { return vars[k] }
	}
	base := map[string]string{"POSTGRES_DSN": "postgres://x", "NATS_URL": "nats://x"}
	cfg, err := LoadConfig(env(base))
	if err != nil || cfg.AckWait != 12*time.Second {
		t.Fatalf("default: %+v %v, want AckWait 12s", cfg, err)
	}
	cases := []struct {
		name, ackWait string
		ok            bool
	}{
		{"a third at the session timeout", "15s", true},
		{"a third above the session timeout", "15001ms", false},
		{"the engine default", "30s", false},
		{"invalid", "soon", false},
		{"negative", "-1s", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vars := map[string]string{"CONSUMER_ACK_WAIT": c.ackWait}
			for k, v := range base {
				vars[k] = v
			}
			if _, err := LoadConfig(env(vars)); (err == nil) != c.ok {
				t.Fatalf("LoadConfig(%s) error %v, want ok=%v", c.ackWait, err, c.ok)
			}
		})
	}
	if _, err := LoadConfig(env(map[string]string{"NATS_URL": "nats://x"})); err == nil {
		t.Fatal("missing DSN accepted")
	}
}

// TestRolePrivileges checks the grant matrix of migration 00007 in both
// directions. Every denial must be SQLSTATE 42501, so a missing table or
// column cannot pass as one; the allowed statements run in a rolled-back
// transaction.
func TestRolePrivileges(t *testing.T) {
	f := newFixture(t)
	user := f.user(t)
	denied := map[string][]string{
		"arb_notifier": {
			`SELECT password_hash FROM arb.users`,
			`SELECT * FROM arb.sessions`,
			`SELECT * FROM arb.api_keys`,
			`SELECT * FROM arb.partition_assignments`,
			`SELECT * FROM arb.signal_events`,
			`INSERT INTO arb.notify_rules (target, preset_version, requested_quote, metric, threshold) VALUES ('channel', 'p', 'q', 'return_pct', 1)`,
			`UPDATE arb.notify_rules SET enabled = false`,
			`DELETE FROM arb.notify_rules`,
			`UPDATE arb.telegram_settings SET channel_chat_id = 1`,
			`UPDATE arb.telegram_settings SET updated_by = NULL`,
			`UPDATE arb.telegram_settings SET updated_at = now()`,
		},
		"arb_app": {
			`INSERT INTO arb.notify_deliveries (rule_id, rule_version, route_key, episode_id, arming_revision, payload_revision, target, payload, calculated_at_ms, expires_at_ms, min_remaining_ms) VALUES (gen_random_uuid(), 1, 'r', 'e', 1, 1, 'channel', '{}', 0, 0, 0)`,
			`UPDATE arb.notify_deliveries SET state = 'sent'`,
			`INSERT INTO arb.notify_consumer_offset VALUES ('notifier', 1)`,
			`UPDATE arb.notify_consumer_offset SET stream_seq = 1`,
			`DELETE FROM arb.notify_consumer_offset`,
			`INSERT INTO arb.notify_partition_epochs (partition, epoch) VALUES ('BTC', 1)`,
			`UPDATE arb.notify_partition_epochs SET epoch = 1`,
			`DELETE FROM arb.notify_partition_epochs`,
			`INSERT INTO arb.notify_stream_gaps (from_seq, to_seq, lost_count) VALUES (1, 1, 1)`,
			`UPDATE arb.notify_stream_gaps SET lost_count = 1`,
			`DELETE FROM arb.notify_stream_gaps`,
			`INSERT INTO arb.notify_rule_state (rule_id, episode_id, rule_version, route_key, partition, owner_epoch, last_revision, above) VALUES (gen_random_uuid(), 'e', 1, 'r', 'p', 1, 1, true)`,
			`UPDATE arb.notify_rule_state SET above = false`,
			`DELETE FROM arb.notify_rule_state`,
			`UPDATE arb.telegram_binding_tokens SET consumed_at = now()`,
			`INSERT INTO arb.telegram_bindings (user_id, telegram_user_id, chat_id, state) VALUES (gen_random_uuid(), 1, 1, 'active')`,
			`DELETE FROM arb.telegram_bindings`,
			`UPDATE arb.channel_memberships SET state = 'member'`,
			`DELETE FROM arb.channel_memberships`,
			fmt.Sprintf(`INSERT INTO arb.channel_memberships (user_id, telegram_user_id, state) VALUES ('%s', 1, 'member')`, user.String()),
			`UPDATE arb.telegram_settings SET rights_ok = true`,
			`UPDATE arb.telegram_settings SET rights = '{}'`,
			`UPDATE arb.telegram_settings SET rights_error = NULL`,
			`UPDATE arb.telegram_settings SET rights_checked_at = now()`,
			`UPDATE arb.telegram_settings SET sender_state = 'running'`,
			`UPDATE arb.telegram_settings SET sender_error = NULL`,
			`UPDATE arb.telegram_settings SET sender_checked_at = now()`,
			`UPDATE arb.telegram_settings SET channel_title = 'x'`,
			`SELECT nextval('arb.notify_deliveries_delivery_id_seq')`,
			`SELECT nextval('arb.notify_stream_gaps_id_seq')`,
			`SELECT nextval('arb.channel_memberships_membership_id_seq')`,
		},
	}
	allowed := map[string][]string{
		"arb_notifier": {
			`SELECT user_id, username, disabled_at FROM arb.users`,
			`SELECT * FROM arb.grants`,
			`SELECT * FROM arb.notify_rules`,
			`UPDATE arb.telegram_settings SET rights_ok = true, sender_state = 'running', channel_title = 'x'`,
			`UPDATE arb.telegram_binding_tokens SET consumed_at = now()`,
			`INSERT INTO arb.access_audit (action, target) VALUES ('test', 'privileges')`,
		},
		"arb_app": {
			`SELECT * FROM arb.notify_deliveries`,
			`UPDATE arb.telegram_settings SET channel_chat_id = 1, updated_at = now()`,
			`UPDATE arb.telegram_bindings SET state = 'revoked', updated_at = now()`,
			fmt.Sprintf(`INSERT INTO arb.channel_memberships (user_id, telegram_user_id) VALUES ('%s', 1)`, user.String()),
			`INSERT INTO arb.notify_rules (target, preset_version, requested_quote, metric, threshold) VALUES ('channel', 'p', 'q', 'return_pct', 1)`,
		},
	}
	for role, db := range map[string]*pgxpool.Pool{"arb_notifier": f.db, "arb_app": f.app} {
		for _, stmt := range denied[role] {
			t.Run(role+" denied: "+stmt, func(t *testing.T) {
				err := inRollback(t, db, stmt)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
					t.Fatalf("got %v, want SQLSTATE 42501", err)
				}
			})
		}
		for _, stmt := range allowed[role] {
			t.Run(role+" allowed: "+stmt, func(t *testing.T) {
				if err := inRollback(t, db, stmt); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// TestBindConsumer checks that a missing durable is created with the
// shared consumer configuration and an existing one is bound unchanged.
func TestBindConsumer(t *testing.T) {
	js := natsFixture(t)
	ctx := t.Context()
	c, err := BindConsumer(ctx, js, DefaultAckWait)
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := signals.ConsumerConfig(ConsumerName, DefaultAckWait)
	if info.Config.DeliverPolicy != jetstream.DeliverAllPolicy || info.Config.AckWait != want.AckWait || info.Config.MaxAckPending != 1 {
		t.Fatalf("created consumer %+v", info.Config)
	}
	recreated := recreateDurable(t, js, 1)
	c, err = BindConsumer(ctx, js, DefaultAckWait)
	if err != nil {
		t.Fatal(err)
	}
	if info, err = c.Info(ctx); err != nil {
		t.Fatal(err)
	}
	if info.Config.DeliverPolicy != jetstream.DeliverByStartSequencePolicy || !info.Created.Equal(recreated) {
		t.Fatalf("bound consumer changed: %+v created %s, want %s", info.Config, info.Created, recreated)
	}

	// A durable whose delivery settings differ is refused, never changed.
	mismatches := []struct {
		name   string
		mutate func(*jetstream.ConsumerConfig)
	}{
		{"max ack pending", func(c *jetstream.ConsumerConfig) { c.MaxAckPending = 1000 }},
		{"ack wait", func(c *jetstream.ConsumerConfig) { c.AckWait = 30 * time.Second }},
		{"filter subjects", func(c *jetstream.ConsumerConfig) { c.FilterSubjects = c.FilterSubjects[:2] }},
		{"ack policy", func(c *jetstream.ConsumerConfig) { c.AckPolicy = jetstream.AckAllPolicy }},
	}
	for _, m := range mismatches {
		t.Run(m.name, func(t *testing.T) {
			cfg := signals.ConsumerConfig(ConsumerName, DefaultAckWait)
			m.mutate(&cfg)
			if err := js.DeleteConsumer(ctx, signals.StreamName, ConsumerName); err != nil {
				t.Fatal(err)
			}
			if _, err := js.CreateConsumer(ctx, signals.StreamName, cfg); err != nil {
				t.Fatal(err)
			}
			_, err := BindConsumer(ctx, js, DefaultAckWait)
			if err == nil || !strings.Contains(err.Error(), "nats consumer rm SIGNALS notifier") {
				t.Fatalf("mismatched durable bound: %v", err)
			}
			info, err := mustConsumer(t, js).Info(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if info.Config.MaxAckPending != cfg.MaxAckPending || info.Config.AckWait != cfg.AckWait {
				t.Fatalf("the refused durable was changed: %+v", info.Config)
			}
		})
	}
}

// TestNotifierReplay replays unexpired events: the notifier stops, an
// operator recreates its durable from an earlier start sequence and
// rewinds the offset to match, and the restarted notifier binds that
// durable, creates no new delivery and counts the replayed events the
// revision guard stopped.
func TestNotifierReplay(t *testing.T) {
	f := newFixture(t)
	js := natsFixture(t)
	f.rule(t, f.user(t), "5", "5")
	seqs := publish(t, js, markerEvent(t, 1),
		upsertEvent(t, "1", testEpisode, 1, "1", 0), upsertEvent(t, "1", testEpisode, 2, "6", 0),
		upsertEvent(t, "1", testEpisode, 3, "7", 0), upsertEvent(t, "1", testEpisode, 4, "8", 0))
	last := seqs[len(seqs)-1]

	first := runNotifier(t, f)
	waitFor(t, 30*time.Second, "first run consumed the stream", func() bool { return f.offset(t) == last })
	first.stop()
	if d := f.deliveries(t); len(d) != 1 {
		t.Fatalf("deliveries after the first run: %+v", d)
	}

	recreated := recreateDurable(t, js, seqs[1])
	if _, err := f.db.Exec(t.Context(), `UPDATE arb.notify_consumer_offset SET stream_seq = $1`, int64(seqs[1]-1)); err != nil {
		t.Fatal(err)
	}
	second := runNotifier(t, f)
	waitFor(t, 30*time.Second, "second run consumed the replay", func() bool { return second.n.stats.Committed.Load() == 4 })
	second.stop()
	if d := f.deliveries(t); len(d) != 1 {
		t.Fatalf("the replay created deliveries: %+v", d)
	}
	if got := second.n.stats.ReplayGuarded.Load(); got == 0 {
		t.Fatal("replay_guarded did not grow: the replayed events never reached the guard")
	}
	info, err := mustConsumer(t, js).Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if info.Config.DeliverPolicy != jetstream.DeliverByStartSequencePolicy || !info.Created.Equal(recreated) {
		t.Fatal("the restarted notifier re-created the durable")
	}
}

// TestNotifierFailover stops (SIGSTOP) the leading notifier process while
// events flow: the standby leads within 8 s and its consumer sequence
// advances within AckWait + 8 s; resumed, the old leader commits nothing.
func TestNotifierFailover(t *testing.T) {
	f := newFixture(t)
	js := natsFixture(t)
	if testing.Short() {
		t.Skip("process failover test")
	}
	seq := publish(t, js, markerEvent(t, 1))[0]
	a := startChild(t, f, "a")
	waitFor(t, 10*time.Second, "a leads", func() bool { return a.status(t).Role == "leader" })
	b := startChild(t, f, "b")
	waitFor(t, 10*time.Second, "b stands by", func() bool { return b.status(t).Role == "standby" })

	rev := int64(0)
	next := func() uint64 {
		rev++
		return publish(t, js, upsertEvent(t, "1", testEpisode, rev, "1", 0))[0]
	}
	seq = next()
	waitFor(t, 10*time.Second, "a consumed", func() bool { return f.offset(t) == seq })
	committed := a.status(t).Committed

	if err := a.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	stopped := time.Now()
	stopSeq := seq
	done := make(chan struct{})
	flowing := make(chan struct{})
	go func() {
		defer close(flowing)
		for {
			select {
			case <-done:
				return
			case <-time.After(200 * time.Millisecond):
				next()
			}
		}
	}()
	waitFor(t, 8*time.Second, "b leads after SIGSTOP", func() bool { return b.status(t).Role == "leader" })
	t.Logf("standby led %s after SIGSTOP", time.Since(stopped))
	waitFor(t, DefaultAckWait+8*time.Second-time.Since(stopped), "b's consumer sequence advances",
		func() bool { return f.offset(t) > stopSeq })
	t.Logf("consumer sequence advanced %s after SIGSTOP", time.Since(stopped))
	close(done)
	<-flowing

	if err := a.cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * time.Second)
	st := a.status(t)
	if st.Role != "standby" || st.Committed != committed {
		t.Fatalf("resumed old leader: role %s, committed %d (was %d)", st.Role, st.Committed, committed)
	}
	if b.status(t).Role != "leader" {
		t.Fatal("b lost the lead")
	}
}

// inRollback runs one statement in a transaction that is rolled back.
func inRollback(t *testing.T, db *pgxpool.Pool, stmt string) error {
	t.Helper()
	ctx := t.Context()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, stmt)
	return err
}

func (f *fixture) offset(t *testing.T) uint64 {
	t.Helper()
	var seq int64
	err := f.db.QueryRow(context.Background(), `SELECT COALESCE(max(stream_seq), 0) FROM arb.notify_consumer_offset WHERE consumer = 'notifier'`).Scan(&seq)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(seq)
}

// natsFixture gives a fresh SIGNALS stream on ARB_TEST_NATS_URL and removes
// it afterwards, so the lifecycle scenarios that follow start clean.
func natsFixture(t *testing.T) jetstream.JetStream {
	t.Helper()
	url := os.Getenv("ARB_TEST_NATS_URL")
	if url == "" {
		t.Skip("ARB_TEST_NATS_URL not set")
	}
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := js.DeleteStream(ctx, signals.StreamName); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Fatal(err)
	}
	if _, err := signals.EnsureStream(ctx, js, signals.DefaultStreamConfig()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := js.DeleteStream(context.Background(), signals.StreamName); err != nil {
			t.Error(err)
		}
		nc.Close()
	})
	return js
}

// TestConsumeHandsBack stops the shared consumer loop at many points of a
// busy stream. The next holder must go on at once: a message left delivered
// and unanswered would hold it up for AckWait. It must also go on with the
// message that follows the last one handled.
func TestConsumeHandsBack(t *testing.T) {
	js := natsFixture(t)
	c, err := js.CreateConsumer(t.Context(), signals.StreamName, signals.ConsumerConfig(ConsumerName, DefaultAckWait))
	if err != nil {
		t.Fatal(err)
	}
	events := make([]signals.Event, 2000)
	for i := range events {
		events[i] = upsertEvent(t, "1", testEpisode, int64(i+1), "9", 0)
	}
	next := publish(t, js, events...)[0]
	for round := range 40 {
		ctx, cancel := context.WithCancel(t.Context())
		start, handled := time.Now(), 0
		err := signals.Consume(ctx, c, signals.ConsumeConfig{
			Prefetch: 1, RetryMin: time.Millisecond, RetryMax: time.Millisecond, AckWait: DefaultAckWait,
			Connected: js.Conn().IsConnected,
		}, func(_ context.Context, _ signals.Event, d signals.Delivery) error {
			handled++
			if d.StreamSeq != next {
				t.Errorf("round %d got message %d, want %d", round, d.StreamSeq, next)
			}
			next = d.StreamSeq + 1
			if waited := time.Since(start); handled == 1 && waited > DefaultAckWait/4 {
				t.Errorf("round %d got its first message after %s", round, waited)
			}
			if handled == 3 {
				time.AfterFunc(time.Duration(round)*25*time.Microsecond, cancel)
			}
			return nil
		})
		cancel()
		if err != nil || t.Failed() {
			t.Fatalf("round %d: %v", round, err)
		}
	}
}

func mustConsumer(t *testing.T, js jetstream.JetStream) jetstream.Consumer {
	t.Helper()
	c, err := js.Consumer(t.Context(), signals.StreamName, ConsumerName)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// recreateDurable replaces the notifier durable with one that starts at
// startSeq, as an operator would, and returns its creation time.
func recreateDurable(t *testing.T, js jetstream.JetStream, startSeq uint64) time.Time {
	t.Helper()
	ctx := t.Context()
	if err := js.DeleteConsumer(ctx, signals.StreamName, ConsumerName); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
		t.Fatal(err)
	}
	cfg := signals.ConsumerConfig(ConsumerName, DefaultAckWait)
	cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, startSeq
	c, err := js.CreateConsumer(ctx, signals.StreamName, cfg)
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return info.Created
}

// publish sends events to the stream and returns their stream sequences.
func publish(t *testing.T, js jetstream.JetStream, events ...signals.Event) []uint64 {
	t.Helper()
	seqs := make([]uint64, len(events))
	for i, ev := range events {
		ack, err := js.Publish(context.Background(), signals.Subject(ev.Type, "BTC"), ev.Raw)
		if err != nil {
			t.Fatal(err)
		}
		seqs[i] = ack.Sequence
	}
	return seqs
}

// running is an in-process notifier.
type running struct {
	n    *Notifier
	stop func()
}

func runNotifier(t *testing.T, f *fixture) running {
	t.Helper()
	cfg := f.cfg
	cfg.Logger = slog.New(slog.NewTextHandler(testWriter{t}, nil))
	n, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		n.Close()
	}
	t.Cleanup(stop)
	return running{n: n, stop: stop}
}

// child is a notifier process.
type child struct {
	cmd  *exec.Cmd
	addr string
}

func startChild(t *testing.T, f *fixture, name string) *child {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	logFile, err := os.Create(filepath.Join(t.TempDir(), name+".log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), childEnv+"=1", "HTTP_ADDR="+addr,
		"POSTGRES_DSN="+f.cfg.PostgresDSN, "NATS_URL="+f.cfg.NATSURL)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := &child{cmd: cmd, addr: addr}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGCONT)
		_ = cmd.Process.Signal(syscall.SIGTERM)
		exited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(exited) }()
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
		if t.Failed() {
			if out, err := os.ReadFile(logFile.Name()); err == nil {
				t.Logf("notifier %s log:\n%s", name, out)
			}
		}
		logFile.Close()
	})
	return c
}

// status reads the child's /status; an unreachable child reads as empty.
func (c *child) status(t *testing.T) status {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+c.addr+"/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return status{}
	}
	defer resp.Body.Close()
	var s status
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return status{}
	}
	return s
}
