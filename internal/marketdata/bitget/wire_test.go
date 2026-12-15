package bitget

import (
	"strings"
	"testing"
)

const goodUpdate = `{"arg":{"instType":"spot","topic":"books","symbol":"BTCUSDT"},"action":"update","data":[{"a":[["101","2"]],"b":[],"pseq":1304314508780744705,"seq":"1304314508780744707","maxDepth":"50","ts":"1100"}],"ts":1101,"receivedAtMs":1105}`

// TestSequenceAbove2Pow53StaysExact decodes seq values a float64 would
// round, as a JSON number and as a string.
func TestSequenceAbove2Pow53StaysExact(t *testing.T) {
	ev, err := DecodeLine([]byte(goodUpdate))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Pseq != 1304314508780744705 || ev.Seq != 1304314508780744707 || ev.Symbol != "BTCUSDT" || ev.EventMS != 1100 {
		t.Fatalf("decoded %+v", ev)
	}
}

func TestDecodeLineRejectsMalformedPushes(t *testing.T) {
	for name, mutate := range map[string][2]string{
		"wrong topic":        {`"topic":"books"`, `"topic":"books5"`},
		"futures instType":   {`"instType":"spot"`, `"instType":"usdt-futures"`},
		"four-field entry":   {`["101","2"]`, `["101","2","0","1"]`},
		"fractional seq":     {`"seq":"1304314508780744707"`, `"seq":"1.5"`},
		"float pseq":         {`"pseq":1304314508780744705`, `"pseq":1.304314508780744705e18`},
		"seq overflow":       {`"seq":"1304314508780744707"`, `"seq":"18446744073709551616"`},
		"padded seq":         {`"seq":"1304314508780744707"`, `"seq":"01304314508780744707"`},
		"missing receivedAt": {`,"receivedAtMs":1105`, ``},
		"exponent size":      {`["101","2"]`, `["101","2e0"]`},
	} {
		line := strings.Replace(goodUpdate, mutate[0], mutate[1], 1)
		if line == goodUpdate {
			t.Fatalf("%s: mutation did not apply", name)
		}
		if _, err := DecodeLine([]byte(line)); err == nil {
			t.Errorf("%s: accepted %s", name, line)
		}
	}
}
