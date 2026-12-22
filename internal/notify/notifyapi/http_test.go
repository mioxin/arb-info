package notifyapi

import (
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestIDPage(t *testing.T) {
	for _, tt := range []struct {
		query string
		after int64
		limit int
		ok    bool
	}{
		{"", 0, 50, true},
		{"limit=&after=", 0, 50, true},
		{"limit=100&after=42", 42, 100, true},
		{"limit=1", 0, 1, true},
		{"limit=0", 0, 0, false},
		{"limit=101", 0, 0, false},
		{"limit=x", 0, 0, false},
		{"limit=1&limit=2", 0, 0, false},
		{"after=1&after=2", 0, 0, false},
		{"after=0", 0, 0, false},
		{"after=-1", 0, 0, false},
		{"after=%2B1", 0, 0, false},
		{"after=01", 0, 0, false},
		{"after=9223372036854775808", 0, 0, false},
		{"after=1;DROP", 0, 0, false},
	} {
		t.Run(tt.query, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.URL.RawQuery = tt.query
			if tt.query == "after=1;DROP" {
				r.URL.RawQuery = url.Values{"after": {"1;DROP"}}.Encode()
			}
			after, limit, err := idPage(r)
			if (err == nil) != tt.ok {
				t.Fatalf("error %v, want ok %v", err, tt.ok)
			}
			if err == nil && (after.Int64 != tt.after || after.Valid != (tt.after != 0) || limit != tt.limit) {
				t.Fatalf("after %+v limit %d, want %d and %d", after, limit, tt.after, tt.limit)
			}
		})
	}
}

func TestPageOf(t *testing.T) {
	double := func(n int) int { return 2 * n }
	for _, tt := range []struct {
		rows, limit, want int
		next              string
	}{{0, 2, 0, ""}, {2, 2, 2, ""}, {3, 2, 2, "1"}} {
		rows := make([]int, tt.rows)
		for i := range rows {
			rows[i] = i
		}
		out, next := pageOf(rows, tt.limit, double, strconv.Itoa)
		if out == nil || len(out) != tt.want || (next == nil) != (tt.next == "") || (next != nil && *next != tt.next) {
			t.Errorf("%d rows, limit %d: %v, next %v", tt.rows, tt.limit, out, next)
		}
	}
}

func TestRuleToken(t *testing.T) {
	var id pgtype.UUID
	if err := id.Scan("0b0e7f2c-6c0d-4b46-9a4e-1f3d5b7a9c11"); err != nil {
		t.Fatal(err)
	}
	at := pgtype.Timestamptz{Time: time.UnixMicro(1_800_000_000_123_456), Valid: true}
	token := ruleToken(at, id)
	gotAt, gotID, err := parseRuleToken(token)
	if err != nil || !gotAt.Time.Equal(at.Time) || gotID != id {
		t.Fatalf("%s: %v %v %v", token, gotAt, gotID, err)
	}
	for _, bad := range []string{
		"x", ".", "1", token + "x", "0" + token, "-" + token, token[:len(token)-1],
		"1800000000123456.0B0E7F2C-6C0D-4B46-9A4E-1F3D5B7A9C11", "1800000000123456.0b0e7f2c6c0d4b469a4e1f3d5b7a9c11",
	} {
		if _, _, err := parseRuleToken(bad); err == nil {
			t.Errorf("token %q accepted", bad)
		}
	}
}
