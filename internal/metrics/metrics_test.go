package metrics

import "testing"

func TestDelay(t *testing.T) {
	for _, tc := range []struct {
		name         string
		fromMS, toMS int64
		want         float64
	}{
		{"later", 1_000, 2_500, 1.5},
		{"same time", 1_000, 1_000, 0},
		{"clock behind", 2_500, 1_000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Delay(tc.fromMS, tc.toMS); got != tc.want {
				t.Errorf("Delay(%d, %d) = %v, want %v", tc.fromMS, tc.toMS, got, tc.want)
			}
		})
	}
}
