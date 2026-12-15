package signals

import "testing"

func TestDeliveryPartition(t *testing.T) {
	tests := []struct {
		name    string
		subject string
		want    string
		wantErr bool
	}{
		{name: "upsert", subject: "signal.upsert.v1.synthetic_BTC", want: "synthetic_BTC"},
		{name: "withdraw", subject: "signal.withdraw.v1.p-1", want: "p-1"},
		{name: "epoch marker", subject: "signal.epoch.v1.p", want: "p"},
		{name: "no partition", subject: "signal.upsert.v1.", wantErr: true},
		{name: "bare type", subject: "signal.upsert.v1", wantErr: true},
		{name: "extra token", subject: "signal.epoch.v1.p.q", wantErr: true},
		{name: "foreign subject", subject: "book.state.v1.p", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Delivery{Subject: tt.subject}.Partition()
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("Partition(%q) = %q, %v; want %q, error %v", tt.subject, got, err, tt.want, tt.wantErr)
			}
		})
	}
}
