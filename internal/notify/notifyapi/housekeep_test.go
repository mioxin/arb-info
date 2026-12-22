package notifyapi

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mioxin/arb-info/internal/access"
)

// deletedRule creates a personal rule deleted the given time ago.
func (f *fixture) deletedRule(t *testing.T, owner pgtype.UUID, ago string) string {
	t.Helper()
	var id string
	if err := f.app.QueryRow(t.Context(), `INSERT INTO arb.notify_rules
		(owner_user_id, target, preset_version, requested_quote, metric, threshold, deleted_at)
		VALUES ($1, 'bot', 'demo-preset-1', '100', 'return_pct', 1, now() - $2::text::interval) RETURNING rule_id::text`, owner, ago).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) ruleExists(t *testing.T, id string) bool {
	t.Helper()
	return f.count(t, `SELECT count(*) FROM arb.notify_rules WHERE rule_id = $1`, id) == 1
}

// token stores a binding token issued the given time ago with a 10-minute
// life.
func (f *fixture) token(t *testing.T, owner pgtype.UUID, name, ago string, consumed bool) {
	t.Helper()
	f.asApp(t, `INSERT INTO arb.telegram_binding_tokens (token_hash, user_id, created_at, expires_at, consumed_at)
		SELECT $1, $2, at, at + interval '10 minutes', CASE WHEN $4 THEN at + interval '1 minute' END
		FROM (SELECT now() - $3::text::interval AS at) AS issued`, []byte(name), owner, ago, consumed)
}

func (f *fixture) tokenExists(t *testing.T, name string) bool {
	t.Helper()
	return f.count(t, `SELECT count(*) FROM arb.telegram_binding_tokens WHERE token_hash = $1`, []byte(name)) == 1
}

func TestHousekeep(t *testing.T) {
	f := newFixture(t)
	m := f.member(t, access.GrantBot)
	f.token(t, m.id, "live", "0 minutes", false)
	f.token(t, m.id, "expired today", "23 hours", false)
	f.token(t, m.id, "expired", "25 hours", false)
	f.token(t, m.id, "consumed", "1 day 5 minutes", true) // consumed over a day ago, expired since
	live := f.createRule(t, m).RuleID
	recent, old, delivered := f.deletedRule(t, m.id, "29 days"), f.deletedRule(t, m.id, "31 days"), f.deletedRule(t, m.id, "31 days")
	f.deliver(t, delivered, m.id, 1)
	if err := f.api.Housekeep(t.Context()); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"live": true, "expired today": true, "expired": false, "consumed": false} {
		if f.tokenExists(t, name) != want {
			t.Errorf("token %q kept: %v, want %v", name, !want, want)
		}
	}
	for id, want := range map[string]bool{live: true, recent: true, delivered: true, old: false} {
		if f.ruleExists(t, id) != want {
			t.Errorf("rule %s kept: %v, want %v (live %s, recent %s, delivered %s, old %s)", id, !want, want, live, recent, delivered, old)
		}
	}
	// Once the notifier has purged the deliveries the rule goes too.
	f.asNotifier(t, `DELETE FROM arb.notify_deliveries`)
	if err := f.api.Housekeep(t.Context()); err != nil || f.ruleExists(t, delivered) {
		t.Fatalf("rule without deliveries kept, %v", err)
	}
}

// TestHousekeepBesideADeliveryInsert: a rule a delivery is being inserted
// for is skipped, the other rules are purged, and the next runs succeed.
func TestHousekeepBesideADeliveryInsert(t *testing.T) {
	f := newFixture(t)
	m := f.member(t, access.GrantBot)
	busy, idle := f.deletedRule(t, m.id, "31 days"), f.deletedRule(t, m.id, "31 days")
	tx, err := f.notifier.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), `INSERT INTO arb.notify_deliveries (rule_id, rule_version, route_key, episode_id, arming_revision,
		payload_revision, target, user_id, payload, calculated_at_ms, expires_at_ms, min_remaining_ms)
		VALUES ($1, 1, 'r', 'e', 1, 1, 'bot', $2, '{}', 0, 0, 0)`, busy, m.id); err != nil {
		t.Fatal(err)
	}
	if err := f.api.Housekeep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !f.ruleExists(t, busy) || f.ruleExists(t, idle) {
		t.Fatal("the busy rule was purged or the idle one kept")
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.api.Housekeep(t.Context()); err != nil || !f.ruleExists(t, busy) {
		t.Fatalf("after the insert committed: %v", err)
	}
}

// TestHousekeepFailuresAreIndependent blocks the token purge until it
// times out: the rules are purged all the same.
func TestHousekeepFailuresAreIndependent(t *testing.T) {
	f := newFixture(t)
	m := f.member(t, access.GrantBot)
	f.token(t, m.id, "locked", "2 days", false)
	old := f.deletedRule(t, m.id, "31 days")
	tx, err := f.notifier.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM arb.telegram_binding_tokens FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	if err := f.api.Housekeep(t.Context()); err == nil || !strings.Contains(err.Error(), "binding tokens") || strings.Contains(err.Error(), "deleted rules") {
		t.Fatalf("error %v, want the binding token purge only", err)
	}
	if f.ruleExists(t, old) {
		t.Fatal("the failed token purge stopped the rule purge")
	}
}
