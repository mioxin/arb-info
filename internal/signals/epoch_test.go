package signals

import (
	"encoding/json"
	"testing"

	"github.com/mioxin/arb-info/internal/engine"
)

func TestParseEpochAcceptsOnlyCanonicalDecimals(t *testing.T) {
	for in, want := range map[string]int64{
		"1": 1, "1734567890123": 1734567890123, "999999999999999": 999999999999999,
		"": 0, "0": 0, "01": 0, "-1": 0, "1e3": 0, "1000000000000000": 0,
		"9f86d081884c7d65": 0, " 1": 0,
	} {
		if got := ParseEpoch(in); got != want {
			t.Errorf("ParseEpoch(%q) = %d, want %d", in, got, want)
		}
	}
	if got := EpisodeEpoch("42.synthetic_BTC.p.100-x"); got != 42 {
		t.Errorf("EpisodeEpoch = %d, want 42", got)
	}
	if got := EpisodeEpoch("9f86d081.synthetic_BTC.p.100-x"); got != 0 {
		t.Errorf("legacy EpisodeEpoch = %d, want 0", got)
	}
}

func TestFenceEpochTable(t *testing.T) {
	cases := []struct {
		name   string
		stored int64
		has    bool
		epoch  int64
		marker bool
		want   Fence
	}{
		{"marker without stored epoch", 0, false, 5, true, FenceRaise},
		{"marker at the stored epoch", 5, true, 5, true, FenceRaise},
		{"higher marker", 5, true, 6, true, FenceRaise},
		{"lower marker", 5, true, 4, true, FenceDrop},
		{"mutation without stored epoch", 0, false, 5, false, FenceDrop},
		{"mutation at the stored epoch", 5, true, 5, false, FenceApply},
		{"lower mutation", 5, true, 4, false, FenceDrop},
		{"higher mutation without its marker", 5, true, 6, false, FenceDrop},
		{"legacy mutation", 5, true, 0, false, FenceDrop},
	}
	for _, c := range cases {
		if got := FenceEpoch(c.stored, c.has, c.epoch, c.marker); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func TestCloseWithdrawalIsAValidWithdrawal(t *testing.T) {
	raw := CloseWithdrawal("4.synthetic_BTC.p.100-x", 7, 2000, 3000, "9")
	ev, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	w := ev.Withdrawal
	if w == nil || ev.Epoch != "9" || ev.Revision != 7 || w.WithdrawnAtMS != 2000 || w.ExpiresAtMS != 3000 || w.Reason != engine.ReasonMarketUnavailable {
		t.Fatalf("decoded %+v %+v", ev, w)
	}
}

func TestMarkerRoundTrip(t *testing.T) {
	subject, id, data, err := NewMarker("synthetic_BTC", 42, 1000).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if subject != TypeEpoch+".synthetic_BTC" || id != "epoch/synthetic_BTC/42/1000" {
		t.Fatalf("subject %s id %s", subject, id)
	}
	ev, err := Decode(data)
	if err != nil || ev.Marker == nil || ev.Marker.Partition != "synthetic_BTC" || ParseEpoch(ev.Epoch) != 42 || ev.Marker.AtMS != 1000 {
		t.Fatalf("decoded %+v, %v", ev, err)
	}
	for name, m := range map[string]Marker{
		"no partition": NewMarker("", 42, 1000),
		"zero time":    NewMarker("p", 42, 0),
		"wrong type":   {Type: TypeUpsert, Partition: "p", Epoch: "1", AtMS: 1},
	} {
		if _, _, _, err := m.Encode(); err == nil {
			t.Errorf("%s: encoded", name)
		}
	}
	for name, raw := range map[string]string{
		"legacy epoch": `{"type":"signal.epoch.v1","partition":"p","epoch":"abc","at_ms":1}`,
		"no at_ms":     `{"type":"signal.epoch.v1","partition":"p","epoch":"1"}`,
	} {
		if _, err := Decode(json.RawMessage(raw)); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
}
