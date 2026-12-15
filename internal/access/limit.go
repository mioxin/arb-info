package access

import (
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// ClientIP finds the caller's address behind trusted proxies: when the
// direct peer is trusted, the rightmost X-Forwarded-For hop that is not
// trusted; otherwise the direct peer. Untrusted peers cannot spoof it.
// Hops may carry a port (`1.2.3.4:5678`, `[2001:db8::1]:5678`), as some
// proxies write them; the port is dropped.
type ClientIP struct {
	trusted []netip.Prefix
	logger  *slog.Logger
	warned  *atomic.Int64 // unix seconds of the last malformed-chain warning
}

// NewClientIP parses a comma-separated CIDR list. logger receives at most
// one warning a minute about malformed X-Forwarded-For chains from a
// trusted proxy: they fall back to the proxy's own address, so every
// client behind it would share one rate-limit bucket.
func NewClientIP(cidrs string, logger *slog.Logger) (ClientIP, error) {
	if logger == nil {
		logger = slog.Default()
	}
	c := ClientIP{logger: logger, warned: new(atomic.Int64)}
	for f := range strings.SplitSeq(cidrs, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		p, err := netip.ParsePrefix(f)
		if err != nil {
			return ClientIP{}, err
		}
		c.trusted = append(c.trusted, p.Masked())
	}
	return c, nil
}

func (c ClientIP) isTrusted(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range c.trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Of returns the client of r for rate limiting: its address, or its /64
// network for IPv6, where one client usually holds the whole network.
func (c ClientIP) Of(r *http.Request) string {
	a := c.addr(r)
	if p, err := netip.ParseAddr(a); err == nil && p.Is6() && !p.Is4In6() {
		return netip.PrefixFrom(p, 64).Masked().String()
	}
	return a
}

func (c ClientIP) addr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !c.isTrusted(peer) {
		return host
	}
	values := r.Header.Values("X-Forwarded-For")
	if len(values) == 0 {
		return host // the proxy's own request, such as a health check
	}
	hops := strings.Split(strings.Join(values, ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		a, ok := parseHop(strings.TrimSpace(hops[i]))
		if !ok {
			c.warnMalformed(hops[i])
			return host // a malformed chain is not trusted
		}
		if !c.isTrusted(a) {
			return a.Unmap().String()
		}
	}
	return host
}

// parseHop reads one X-Forwarded-For hop: an address, optionally with a port.
func parseHop(s string) (netip.Addr, bool) {
	if a, err := netip.ParseAddr(s); err == nil {
		return a, true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr(), true
	}
	return netip.Addr{}, false
}

func (c ClientIP) warnMalformed(hop string) {
	if c.warned == nil {
		return
	}
	now := time.Now().Unix()
	last := c.warned.Load()
	if now-last < 60 || !c.warned.CompareAndSwap(last, now) {
		return
	}
	if len(hop) > 64 {
		hop = hop[:64]
	}
	c.logger.Warn("malformed X-Forwarded-For hop from a trusted proxy; using the proxy address for rate limits",
		"hop", hop)
}

// Limiter is a set of token buckets keyed by client or user, in memory and
// per replica. The map is bounded: idle buckets are evicted, and when it is
// full the oldest bucket gives way.
type Limiter struct {
	mu      sync.Mutex
	every   rate.Limit
	burst   int
	max     int
	buckets map[string]*bucket
	now     func() time.Time
}

type bucket struct {
	lim  *rate.Limiter
	seen time.Time
}

// NewLimiter allows burst events per key and then one more every interval.
func NewLimiter(every time.Duration, burst int) *Limiter {
	return &Limiter{
		every: rate.Every(every), burst: burst, max: 10_000,
		buckets: make(map[string]*bucket), now: time.Now,
	}
}

// Allow takes one token for key; when none is left it returns the wait
// before the next one.
func (l *Limiter) Allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	r := l.bucket(key, now).lim.ReserveN(now, 1)
	if d := r.DelayFrom(now); d > 0 {
		r.CancelAt(now)
		return false, d
	}
	return true, 0
}

// Blocked reports, without taking a token, whether key has none left and
// how long until it has. Paired with Spend it counts only failures.
func (l *Limiter) Blocked(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		return false, 0
	}
	now := l.now()
	if b.lim.TokensAt(now) >= 1 {
		return false, 0
	}
	r := b.lim.ReserveN(now, 1)
	d := r.DelayFrom(now)
	r.CancelAt(now)
	return true, d
}

// Spend takes one token for key, whether or not one is left.
func (l *Limiter) Spend(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b := l.bucket(key, now)
	b.lim.ReserveN(now, 1)
}

// Reset forgets key.
func (l *Limiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, key)
}

func (l *Limiter) bucket(key string, now time.Time) *bucket {
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.max {
			l.evict(now)
		}
		b = &bucket{lim: rate.NewLimiter(l.every, l.burst)}
		l.buckets[key] = b
	}
	b.seen = now
	return b
}

// evict drops buckets idle long enough to be full again, or else the
// least recently used one.
func (l *Limiter) evict(now time.Time) {
	refill := time.Duration(float64(l.burst) / float64(l.every) * float64(time.Second))
	var oldest string
	for k, b := range l.buckets {
		if now.Sub(b.seen) > refill {
			delete(l.buckets, k)
			continue
		}
		if oldest == "" || b.seen.Before(l.buckets[oldest].seen) {
			oldest = k
		}
	}
	if len(l.buckets) >= l.max && oldest != "" {
		delete(l.buckets, oldest)
	}
}
