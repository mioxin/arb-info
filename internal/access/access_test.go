package access

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

var cheap = Argon2Params{Memory: 64, Time: 1, Threads: 1}

func TestPasswordRoundTrip(t *testing.T) {
	h := HashPassword("correct horse battery", cheap)
	if !strings.HasPrefix(h, "$argon2id$v=19$m=64,t=1,p=1$") {
		t.Fatalf("hash %q lacks its parameters", h)
	}
	if h == HashPassword("correct horse battery", cheap) {
		t.Fatal("two hashes of one password share a salt")
	}
	ok, stale, err := VerifyPassword("correct horse battery", h, cheap)
	if err != nil || !ok || stale {
		t.Fatalf("verify = %v, %v, %v", ok, stale, err)
	}
	if ok, _, _ := VerifyPassword("wrong horse battery", h, cheap); ok {
		t.Fatal("a wrong password verified")
	}
	// Raised parameters keep old hashes valid and mark them for rehashing.
	ok, stale, err = VerifyPassword("correct horse battery", h, Argon2Params{Memory: 128, Time: 1, Threads: 1})
	if err != nil || !ok || !stale {
		t.Fatalf("verify with new parameters = %v, %v, %v", ok, stale, err)
	}
	for _, bad := range []string{"", "$argon2i$v=19$m=64,t=1,p=1$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA",
		"$argon2id$v=19$m=0,t=1,p=1$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA", "$argon2id$v=19$m=64,t=1,p=1$!$x"} {
		if _, _, err := VerifyPassword("x", bad, cheap); err == nil {
			t.Errorf("malformed hash %q accepted", bad)
		}
	}
}

func TestSecrets(t *testing.T) {
	tok, h := newSecret(KeyPrefix)
	if !strings.HasPrefix(tok, KeyPrefix) || len(h) != 32 {
		t.Fatalf("token %q hash %d bytes", tok, len(h))
	}
	got, ok := secretHash(KeyPrefix, tok)
	if !ok || string(got) != string(h) {
		t.Fatal("a fresh token does not verify")
	}
	other, _ := newSecret(KeyPrefix)
	if other == tok {
		t.Fatal("two tokens are equal")
	}
	for _, bad := range []string{"", tok[len(KeyPrefix):], SessionPrefix + tok[len(KeyPrefix):], tok + "A", tok[:len(tok)-1] + "*"} {
		if _, ok := secretHash(KeyPrefix, bad); ok {
			t.Errorf("token %q accepted", bad)
		}
	}
}

func TestClientIP(t *testing.T) {
	c, err := NewClientIP("10.0.0.0/8, 127.0.0.1/32")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		peer, xff, want string
	}{
		{"203.0.113.5:1000", "198.51.100.1", "203.0.113.5"},                   // untrusted peer: XFF ignored
		{"10.1.2.3:1000", "", "10.1.2.3"},                                     // trusted peer, no XFF
		{"10.1.2.3:1000", "198.51.100.1", "198.51.100.1"},                     // one proxy
		{"127.0.0.1:1000", "1.1.1.1, 198.51.100.1, 10.9.9.9", "198.51.100.1"}, // spoofed head ignored
		{"10.1.2.3:1000", "10.0.0.1, 10.0.0.2", "10.1.2.3"},                   // all trusted
		{"10.1.2.3:1000", "garbage", "10.1.2.3"},
		{"[2001:db8:1:2:3:4:5:6]:1000", "", "2001:db8:1:2::/64"}, // malformed chain
	}
	for _, tc := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.peer
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		if got := c.Of(r); got != tc.want {
			t.Errorf("peer %s xff %q: got %s, want %s", tc.peer, tc.xff, got, tc.want)
		}
	}
	if _, err := NewClientIP("10.0.0.0/33"); err == nil {
		t.Error("invalid CIDR accepted")
	}
}

func TestLimiterCountsOnlyFailures(t *testing.T) {
	now := time.Unix(0, 0)
	l := NewLimiter(90*time.Second, 3)
	l.now = func() time.Time { return now }
	if blocked, _ := l.Blocked("u|ip"); blocked {
		t.Fatal("an unseen key is blocked")
	}
	for range 3 {
		l.Spend("u|ip")
	}
	blocked, wait := l.Blocked("u|ip")
	if !blocked || wait <= 0 || wait > 90*time.Second {
		t.Fatalf("after the failures: blocked=%v wait=%v", blocked, wait)
	}
	if blocked, _ := l.Blocked("u|other-ip"); blocked {
		t.Fatal("another client of the same user is blocked")
	}
	now = now.Add(90 * time.Second)
	if blocked, _ := l.Blocked("u|ip"); blocked {
		t.Fatal("still blocked after the refill")
	}
	l.Spend("u|ip")
	l.Reset("u|ip")
	if _, ok := l.buckets["u|ip"]; ok {
		t.Fatal("reset kept the bucket")
	}
}

func TestLimiter(t *testing.T) {
	now := time.Unix(0, 0)
	l := NewLimiter(12*time.Second, 5)
	l.now = func() time.Time { return now }
	for i := range 5 {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatalf("request %d refused inside the burst", i+1)
		}
	}
	ok, wait := l.Allow("a")
	if ok || wait <= 0 || wait > 12*time.Second {
		t.Fatalf("6th request: ok=%v wait=%v", ok, wait)
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("keys share a bucket")
	}
	now = now.Add(12 * time.Second)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("no token after the refill interval")
	}

	small := NewLimiter(time.Second, 1)
	small.max = 3
	small.now = func() time.Time { return now }
	for _, k := range []string{"1", "2", "3", "4"} {
		small.Allow(k)
		now = now.Add(time.Millisecond)
	}
	if len(small.buckets) > 3 {
		t.Fatalf("limiter holds %d buckets over its cap", len(small.buckets))
	}
	if _, ok := small.buckets["1"]; ok {
		t.Fatal("the oldest bucket was not evicted")
	}
}

type fakeCheck struct {
	mu    sync.Mutex
	valid map[pgtype.UUID]bool
	err   error
}

func (f *fakeCheck) check(_ context.Context, sessions, keys []pgtype.UUID) (map[pgtype.UUID]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	out := map[pgtype.UUID]bool{}
	for _, id := range append(sessions, keys...) {
		if f.valid[id] {
			out[id] = true
		}
	}
	return out, nil
}

func uuid(b byte) pgtype.UUID { return pgtype.UUID{Bytes: [16]byte{b}, Valid: true} }

func TestStreamsRevokeAndFailClosed(t *testing.T) {
	now := time.Unix(100, 0)
	f := &fakeCheck{valid: map[pgtype.UUID]bool{uuid(1): true, uuid(2): true}}
	s := newStreams(f.check, StreamsConfig{MaxPerUser: 2, Now: func() time.Time { return now }})

	open := func(cred pgtype.UUID, kind Kind) (context.Context, func()) {
		ctx, cancel := context.WithCancelCause(context.Background())
		release, ok := s.Track(Principal{Kind: kind, UserID: cred, Credential: cred}, cancel)
		if !ok {
			t.Fatal("stream refused")
		}
		return ctx, release
	}
	a, _ := open(uuid(1), KindKey)
	b, _ := open(uuid(2), KindSession)
	_, releaseB2 := open(uuid(2), KindSession)
	if _, ok := s.Track(Principal{Kind: KindSession, UserID: uuid(2), Credential: uuid(3)}, func(error) {}); ok {
		t.Fatal("a third stream of one account was admitted")
	}
	releaseB2()
	releaseB2() // idempotent
	if _, ok := s.Track(Principal{Kind: KindSession, UserID: uuid(2), Credential: uuid(3)}, func(error) {}); !ok {
		t.Fatal("a released slot was not reusable")
	}

	// Revocation closes the stream at the next sweep with 4401.
	f.valid[uuid(1)] = false
	now = now.Add(time.Second)
	s.Sweep(context.Background())
	var closed *StreamClosed
	if !errors.As(context.Cause(a), &closed) || closed.Code != CloseRevoked {
		t.Fatalf("revoked stream cause = %v", context.Cause(a))
	}
	if b.Err() != nil {
		t.Fatal("a valid stream was closed")
	}

	// One failed sweep is tolerated; the second closes with 1011.
	f.err = errors.New("database down")
	now = now.Add(time.Second)
	s.Sweep(context.Background())
	if b.Err() != nil {
		t.Fatal("one failed sweep closed a stream")
	}
	now = now.Add(2 * time.Second)
	s.Sweep(context.Background())
	if !errors.As(context.Cause(b), &closed) || closed.Code != CloseUnverifiable {
		t.Fatalf("unverifiable stream cause = %v", context.Cause(b))
	}
}

// BenchmarkArgon2Default measures one password hash at the production
// parameters; qa-access records the result as the measured login cost.
func BenchmarkArgon2Default(b *testing.B) {
	for b.Loop() {
		HashPassword("correct horse battery staple", DefaultArgon2)
	}
}
