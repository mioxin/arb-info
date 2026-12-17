package rules

import (
	"testing"
	"time"

	"github.com/cockroachdb/apd/v3"
)

func mustRule(t testing.TB, metric, threshold, rearm string) Rule {
	t.Helper()
	r, err := NewRule([16]byte{1}, 3, "fees-v1", "1000", nil, nil, metric, threshold, rearm, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func signal(net, ret string) Signal {
	return Signal{
		PresetVersion: "fees-v1", RequestedQuote: "1000", AssetID: "BTC",
		BuyVenue: "binance", SellVenue: "okx", NetProfitQuote: net, ReturnPct: ret,
	}
}

func TestNewRule(t *testing.T) {
	cases := []struct {
		name, metric, threshold, rearm string
		ok                             bool
	}{
		{"net profit", "net_profit_quote", "5", "4.5", true},
		{"return", "return_pct", "0.25", "0.25", true},
		{"unknown metric", "gross", "5", "5", false},
		{"bad threshold", "return_pct", "five", "5", false},
		{"bad rearm", "return_pct", "5", "", false},
		{"rearm above threshold", "return_pct", "5", "5.01", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := NewRule([16]byte{1}, 1, "p", "q", nil, nil, c.metric, c.threshold, c.rearm, time.Minute)
			if (err == nil) != c.ok {
				t.Fatalf("NewRule error = %v, want ok=%v", err, c.ok)
			}
		})
	}
}

func TestRuleMatches(t *testing.T) {
	base := mustRule(t, "net_profit_quote", "1", "1")
	cases := []struct {
		name           string
		assets, venues []string
		mutate         func(*Signal)
		want           bool
	}{
		{"all assets and venues", nil, nil, nil, true},
		{"other preset", nil, nil, func(s *Signal) { s.PresetVersion = "fees-v2" }, false},
		{"other size", nil, nil, func(s *Signal) { s.RequestedQuote = "500" }, false},
		{"listed asset", []string{"ETH", "BTC"}, nil, nil, true},
		{"unlisted asset", []string{"ETH"}, nil, nil, false},
		{"both venues listed", nil, []string{"okx", "binance", "bybit"}, nil, true},
		{"sell venue unlisted", nil, []string{"binance", "bybit"}, nil, false},
		{"buy venue unlisted", nil, []string{"okx"}, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := base
			r.Assets, r.Venues = c.assets, c.venues
			s := signal("2", "0.1")
			if c.mutate != nil {
				c.mutate(&s)
			}
			if got := r.Matches(s); got != c.want {
				t.Fatalf("Matches = %v, want %v", got, c.want)
			}
		})
	}
}

func TestRuleUpsert(t *testing.T) {
	r := mustRule(t, "net_profit_quote", "5", "4")
	armed := &State{RuleVersion: 3, RouteKey: "BTC|binance|okx", Partition: "BTC", OwnerEpoch: 7, LastRevision: 10, Above: true}
	disarmed := &State{RuleVersion: 3, RouteKey: "BTC|binance|okx", Partition: "BTC", OwnerEpoch: 7, LastRevision: 12}
	cases := []struct {
		name     string
		prev     *State
		net      string
		revision int64
		want     Step
	}{
		{"below threshold, no state", nil, "4.99", 1, Step{State: State{RuleVersion: 3, RouteKey: "BTC|binance|okx", Partition: "BTC", OwnerEpoch: 7}}},
		{"arm at the threshold", nil, "5", 1, Step{
			State: State{RuleVersion: 3, RouteKey: "BTC|binance|okx", Partition: "BTC", OwnerEpoch: 7, LastRevision: 1, Above: true},
			Write: true, Arm: true,
		}},
		{"armed stays armed", armed, "9", 11, Step{State: *armed, Refresh: true}},
		{"between re-arm level and threshold stays armed", armed, "4", 11, Step{State: *armed, Refresh: true}},
		{"re-arm below the level", armed, "3.99", 11, Step{
			State: State{RuleVersion: 3, RouteKey: "BTC|binance|okx", Partition: "BTC", OwnerEpoch: 7, LastRevision: 11},
			Write: true, Rearm: true,
		}},
		{"re-armed crosses again", disarmed, "6", 13, Step{
			State: State{RuleVersion: 3, RouteKey: "BTC|binance|okx", Partition: "BTC", OwnerEpoch: 7, LastRevision: 13, Above: true},
			Write: true, Arm: true,
		}},
		{"replayed arming revision", armed, "9", 10, Step{State: *armed, Guarded: true}},
		{"replayed older revision", disarmed, "9", 3, Step{State: *disarmed, Guarded: true}},
		{"older rule version: the threshold position is reset", &State{RuleVersion: 2, RouteKey: "BTC|binance|okx", Partition: "BTC", OwnerEpoch: 7, LastRevision: 50, Above: true}, "6", 51, Step{
			State: State{RuleVersion: 3, RouteKey: "BTC|binance|okx", Partition: "BTC", OwnerEpoch: 7, LastRevision: 51, Above: true},
			Write: true, Arm: true,
		}},
		{"older rule version: a below-threshold upsert writes nothing", &State{RuleVersion: 2, RouteKey: "BTC|binance|okx", Partition: "BTC", OwnerEpoch: 7, LastRevision: 50, Above: true}, "1", 51, Step{
			State: State{RuleVersion: 3, RouteKey: "BTC|binance|okx", Partition: "BTC", OwnerEpoch: 7, LastRevision: 50},
		}},
		// An edited rule and a rewound durable: the replayed, unexpired
		// upsert is at or below the stored revision and never alerts.
		{"older rule version: replayed revision is guarded", &State{RuleVersion: 2, LastRevision: 50, Above: true}, "9", 40, Step{
			State: State{RuleVersion: 2, LastRevision: 50, Above: true}, Guarded: true,
		}},
		// An edited rule and a withdrawn episode: the episode stays closed.
		{"older rule version: closed episode stays closed", &State{RuleVersion: 2, LastRevision: 50, Closed: true}, "9", 60, Step{
			State: State{RuleVersion: 2, LastRevision: 50, Closed: true},
		}},
		{"closed episode never re-arms", &State{RuleVersion: 3, LastRevision: 5, Closed: true}, "9", 6, Step{State: State{RuleVersion: 3, LastRevision: 5, Closed: true}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := r.Upsert(c.prev, signal(c.net, "0"), c.revision, "BTC", 7)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("Upsert =\n %+v\nwant\n %+v", got, c.want)
			}
		})
	}
}

// TestRuleUpsertMetrics checks the field mapping: net_profit_quote reads
// the signal's net profit, return_pct its return_on_purchase_cost_pct.
func TestRuleUpsertMetrics(t *testing.T) {
	cases := []struct {
		name, metric string
		want         bool
	}{
		{"net profit above, return below", "net_profit_quote", true},
		{"return reads its own field", "return_pct", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := mustRule(t, c.metric, "1", "1")
			step, err := r.Upsert(nil, signal("2", "0.5"), 1, "BTC", 1)
			if err != nil {
				t.Fatal(err)
			}
			if step.Arm != c.want {
				t.Fatalf("Arm = %v, want %v", step.Arm, c.want)
			}
		})
	}
}

// TestRuleUpsertSequence walks one episode through arming, a crossing
// consumed without an alert (the caller suppressed it), re-arming and a
// replay of the whole sequence.
func TestRuleUpsertSequence(t *testing.T) {
	r := mustRule(t, "return_pct", "0.30", "0.20")
	values := []string{"0.10", "0.35", "0.40", "0.25", "0.19", "0.31", "0.50"}
	wantArm := []bool{false, true, false, false, false, true, false}
	var st *State
	run := func(replay bool) {
		for i, v := range values {
			step, err := r.Upsert(st, signal("0", v), int64(i+1), "BTC", 1)
			if err != nil {
				t.Fatal(err)
			}
			if replay {
				if step.Arm || step.Write || !step.Guarded && i+1 <= int(st.LastRevision) {
					t.Fatalf("replayed revision %d changed the state: %+v", i+1, step)
				}
				continue
			}
			if step.Arm != wantArm[i] {
				t.Fatalf("revision %d: Arm = %v, want %v", i+1, step.Arm, wantArm[i])
			}
			if step.Write {
				s := step.State
				st = &s
			}
		}
	}
	run(false)
	run(true)
	if !st.Above || st.LastRevision != 6 {
		t.Fatalf("final state %+v", *st)
	}
}

func TestRuleUpsertInvalidValue(t *testing.T) {
	r := mustRule(t, "net_profit_quote", "1", "1")
	if _, err := r.Upsert(nil, signal("1e", "0"), 1, "BTC", 1); err == nil {
		t.Fatal("an undecodable engine value was evaluated")
	}
}

func TestMinRemaining(t *testing.T) {
	for maxAge, want := range map[int64]int64{2000: 500, 5000: 1000, 60000: 1000, 0: 0, -5: 0} {
		if got := MinRemaining(maxAge); got != want {
			t.Errorf("MinRemaining(%d) = %d, want %d", maxAge, got, want)
		}
	}
}

// FuzzRuleUpsert checks the arming decision against an independent decimal
// comparison for arbitrary engine strings and thresholds.
func FuzzRuleUpsert(f *testing.F) {
	for _, s := range [][2]string{{"5", "5"}, {"4.999999999999", "5"}, {"-0", "0"}, {"1E+3", "999.9"}, {"0.1", "1e-1"}, {"NaN", "1"}, {"", "1"}} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, value, threshold string) {
		r, err := NewRule([16]byte{1}, 1, "p", "q", nil, nil, "net_profit_quote", threshold, threshold, time.Minute)
		if err != nil {
			return
		}
		s := Signal{PresetVersion: "p", RequestedQuote: "q", NetProfitQuote: value}
		step, err := r.Upsert(nil, s, 1, "BTC", 1)
		v, _, perr := apd.NewFromString(value)
		if (err != nil) != (perr != nil) {
			t.Fatalf("Upsert error %v, parse error %v", err, perr)
		}
		if err != nil {
			return
		}
		if want := v.Cmp(&r.Threshold) >= 0; step.Arm != want || step.Write != want {
			t.Fatalf("value %q threshold %q: step %+v, want arm %v", value, threshold, step, want)
		}
	})
}
