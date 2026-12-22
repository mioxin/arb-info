package notify

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Telegram rate limits the sender keeps (docs/decisions/notifier.md,
// "Rate limiting").
const (
	globalPerSecond = 25
	// privateInterval is one message per second to a private chat.
	privateInterval = time.Second
	// channelInterval is 20 messages per minute to the channel.
	channelInterval = 3 * time.Second
	// maxChats caps the per-chat limiter map; idle chats are evicted.
	maxChats = 10_000
	// chatIdle is how long an unused chat keeps its limiter. It exceeds
	// every interval, so an evicted limiter would have been full anyway.
	chatIdle = time.Minute
	// Three or more 429 answers within floodWindow pause every chat for
	// the largest retry_after among them.
	floodWindow = 10 * time.Second
	floodCount  = 3
)

// limits holds the sender's rate limiters and its per-chat in-flight set.
// All methods take the time explicitly, so a fake clock drives them.
type limits struct {
	mu          sync.Mutex
	global      *rate.Limiter
	globalPause time.Time
	chats       map[int64]*chatLimit
	floods      []flood
}

type chatLimit struct {
	limiter     *rate.Limiter
	inFlight    bool
	pausedUntil time.Time
	lastUsed    time.Time
}

type flood struct {
	at         time.Time
	retryAfter time.Duration
}

func newLimits() *limits {
	return &limits{global: rate.NewLimiter(globalPerSecond, 1), chats: make(map[int64]*chatLimit)}
}

// acquire takes the chat for one send when it is ready at now: no send in
// flight, no 429 pause, and a token available without waiting. A chat
// that is not ready is skipped (its reservation cancelled), never waited
// for, so it cannot hold up other chats. On success the chat is in
// flight until release.
func (l *limits) acquire(chat int64, channel bool, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.globalPause) {
		return false
	}
	c := l.chats[chat]
	if c == nil {
		if len(l.chats) >= maxChats && !l.evictIdle(now) {
			return false
		}
		interval := privateInterval
		if channel {
			interval = channelInterval
		}
		c = &chatLimit{limiter: rate.NewLimiter(rate.Every(interval), 1)}
		l.chats[chat] = c
	}
	if c.inFlight || now.Before(c.pausedUntil) {
		return false
	}
	r := c.limiter.ReserveN(now, 1)
	if r.DelayFrom(now) > 0 {
		r.CancelAt(now)
		return false
	}
	c.inFlight, c.lastUsed = true, now
	return true
}

// evictIdle drops every idle chat and reports whether there is room.
func (l *limits) evictIdle(now time.Time) bool {
	for id, c := range l.chats {
		if !c.inFlight && !now.Before(c.pausedUntil) && now.Sub(c.lastUsed) >= chatIdle {
			delete(l.chats, id)
		}
	}
	return len(l.chats) < maxChats
}

// release ends the chat's send.
func (l *limits) release(chat int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if c := l.chats[chat]; c != nil {
		c.inFlight = false
	}
}

// reserveGlobal takes a token of the global limiter and returns how long
// the caller must wait before sending.
func (l *limits) reserveGlobal(now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.global.ReserveN(now, 1).DelayFrom(now)
}

// paused reports whether every chat is paused at now.
func (l *limits) paused(now time.Time) bool {
	return l.globalPauseLeft(now) > 0
}

// globalPauseLeft is how long every chat stays paused after now.
func (l *limits) globalPauseLeft(now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return max(l.globalPause.Sub(now), 0)
}

// pause holds the chat until retryAfter has passed (a 429 answer). The
// third 429 within floodWindow pauses every chat for the largest
// retry_after seen in the window.
func (l *limits) pause(chat int64, retryAfter time.Duration, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if c := l.chats[chat]; c != nil && now.Add(retryAfter).After(c.pausedUntil) {
		c.pausedUntil = now.Add(retryAfter)
	}
	recent := l.floods[:0]
	largest := retryAfter
	for _, f := range l.floods {
		if now.Sub(f.at) < floodWindow {
			recent = append(recent, f)
			largest = max(largest, f.retryAfter)
		}
	}
	l.floods = append(recent, flood{at: now, retryAfter: retryAfter})
	if len(l.floods) >= floodCount && now.Add(largest).After(l.globalPause) {
		l.globalPause = now.Add(largest)
	}
}
