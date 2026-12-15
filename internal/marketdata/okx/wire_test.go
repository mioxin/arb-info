package okx

import (
	"strings"
	"testing"
)

const goodUpdate = `{"arg":{"channel":"books","instId":"BTC-USDT"},"action":"update","data":[{"asks":[["100.5","1","0","2"]],"bids":[],"ts":"1100","checksum":0,"prevSeqId":10,"seqId":15}],"receivedAtMs":1105}`

func TestDecodeLineAcceptsTheDocumentedShape(t *testing.T) {
	ev, err := DecodeLine([]byte(goodUpdate))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != KindUpdate || ev.InstID != "BTC-USDT" || ev.PrevSeq != 10 || ev.Seq != 15 || ev.EventMS != 1100 || len(ev.Asks) != 1 || ev.Asks[0].Quantity != "1" {
		t.Fatalf("decoded %+v", ev)
	}
}

func TestDecodeLineRejectsMalformedPushes(t *testing.T) {
	for name, mutate := range map[string][2]string{
		"wrong channel":      {`"channel":"books"`, `"channel":"books5"`},
		"two-field entry":    {`["100.5","1","0","2"]`, `["100.5","1"]`},
		"exponent price":     {`"100.5"`, `"1.005e2"`},
		"non-canonical ts":   {`"ts":"1100"`, `"ts":"01100"`},
		"fractional seq":     {`"seqId":15`, `"seqId":15.5`},
		"negative seq":       {`"seqId":15`, `"seqId":-3`},
		"unknown action":     {`"action":"update"`, `"action":"partial"`},
		"missing receivedAt": {`,"receivedAtMs":1105`, ``},
		"two data entries":   {`"seqId":15}]`, `"seqId":15},{"asks":[],"bids":[],"ts":"1","prevSeqId":1,"seqId":2}]`},
		"repeated price":     {`[["100.5","1","0","2"]]`, `[["100.5","1","0","2"],["100.50","2","0","1"]]`},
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

func TestSnapshotRequiresPrevSeqIDMinusOne(t *testing.T) {
	b := New(testConfig())
	line := strings.NewReplacer(`"action":"update"`, `"action":"snapshot"`, `"bids":[]`, `"bids":[["100","1","0","1"]]`).Replace(goodUpdate)
	ev, err := DecodeLine([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Apply(ev); err == nil || b.Version() != 0 {
		t.Fatalf("snapshot with prevSeqId 10 applied: %v", err)
	}
}

// TestSeqIDAboveJSONSafeRangeStaysExact: seqId travels on as a string, so
// the decoder's int64 is its only bound.
func TestSeqIDAboveJSONSafeRangeStaysExact(t *testing.T) {
	line := strings.NewReplacer(`"prevSeqId":10`, `"prevSeqId":1700000000000000001`, `"seqId":15`, `"seqId":1700000000000000003`).Replace(goodUpdate)
	ev, err := DecodeLine([]byte(line))
	if err != nil || ev.PrevSeq != 1700000000000000001 || ev.Seq != 1700000000000000003 {
		t.Fatalf("decoded %+v, %v", ev, err)
	}
}
