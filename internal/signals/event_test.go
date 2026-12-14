package signals

import (
	"testing"

	"github.com/mioxin/arb-info/internal/engine"
)

func TestPartitionNeverProducesSubjectSyntax(t *testing.T) {
	for in, want := range map[string]string{
		"synthetic:BTC": "synthetic_BTC",
		"a.b*c>d e":     "a_b_c_d_e",
		"ok-1_2":        "ok-1_2",
	} {
		if got, err := Partition(in); err != nil || got != want {
			t.Errorf("Partition(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := Partition(""); err == nil {
		t.Error("empty asset id accepted")
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	for _, m := range []engine.Mutation{
		engine.Upsert{Type: TypeUpsert, Epoch: "e", Signal: engine.Signal{EpisodeID: "ep", Revision: 3, Assumptions: []string{}}},
		engine.Withdrawal{Type: TypeWithdraw, Epoch: "e", EpisodeID: "ep", Revision: 4, Reason: "no_opportunity"},
	} {
		data, typ, id, rev, err := Encode(m)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := Decode(data)
		if err != nil {
			t.Fatalf("decode %s: %v", data, err)
		}
		if ev.Type != typ || ev.EpisodeID != id || ev.Revision != rev || ev.Epoch != "e" || string(ev.Raw) != string(data) {
			t.Fatalf("round trip %+v", ev)
		}
		if ev.Key() != MsgID(id, rev) {
			t.Fatalf("key %s", ev.Key())
		}
	}
}

// Unknown fields stay accepted (v1 producers may add optional fields);
// trailing values, unknown types and missing identity are rejected.
func TestDecodeRejectsUnknownOrIncompleteEvents(t *testing.T) {
	for _, raw := range []string{
		`not json`,
		`{"type":"signal.other.v1"}`,
		`{"type":"signal.upsert.v1","epoch":"e","signal":{"episode_id":"","revision":1}}`,
		`{"type":"signal.withdraw.v1","epoch":"e","episode_id":"ep","revision":0}`,
		`{"type":"signal.withdraw.v1","epoch":"e","episode_id":"ep","revision":1} {}`,
	} {
		if _, err := Decode([]byte(raw)); err == nil {
			t.Errorf("Decode(%s) accepted", raw)
		}
	}
}
