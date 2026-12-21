package notify

import (
	"testing"
	"time"
)

func TestLimitsPerChat(t *testing.T) {
	l := newLimits()
	now := time.Now()
	if !l.acquire(1, false, now) {
		t.Fatal("a fresh chat is not ready")
	}
	if l.acquire(1, false, now.Add(2*time.Second)) {
		t.Fatal("a chat with a send in flight was acquired again")
	}
	l.release(1)
	if l.acquire(1, false, now.Add(500*time.Millisecond)) {
		t.Fatal("a private chat sent twice within a second")
	}
	if !l.acquire(1, false, now.Add(time.Second)) {
		t.Fatal("a private chat not ready after a second")
	}
	l.release(1)
	if !l.acquire(2, true, now) {
		t.Fatal("the channel is not ready")
	}
	l.release(2)
	if l.acquire(2, true, now.Add(2*time.Second)) || !l.acquire(2, true, now.Add(3*time.Second)) {
		t.Fatal("the channel limit is not 20 messages per minute")
	}
}

// A 429 pauses its chat; the third within ten seconds pauses every chat
// for the largest retry_after.
func TestLimitsPause(t *testing.T) {
	l := newLimits()
	now := time.Now()
	for i, seconds := range []int{2, 7, 3} {
		chat := int64(i)
		if !l.acquire(chat, false, now) {
			t.Fatalf("chat %d not ready", chat)
		}
		l.pause(chat, time.Duration(seconds)*time.Second, now)
		l.release(chat)
		if l.acquire(chat, false, now.Add(time.Second)) {
			t.Fatalf("chat %d ignored its retry_after", chat)
		}
	}
	if !l.paused(now.Add(6*time.Second)) || l.acquire(10, false, now.Add(6*time.Second)) {
		t.Fatal("three 429s did not pause every chat for the largest retry_after")
	}
	if l.paused(now.Add(7*time.Second)) || !l.acquire(10, false, now.Add(7*time.Second)) {
		t.Fatal("the global pause outlived the largest retry_after")
	}
}

// The chat map stays bounded: idle chats make room, busy ones never do.
func TestLimitsEviction(t *testing.T) {
	l := newLimits()
	now := time.Now()
	for chat := range int64(maxChats) {
		if !l.acquire(chat, false, now) {
			t.Fatalf("chat %d not ready", chat)
		}
	}
	if l.acquire(maxChats, false, now.Add(chatIdle)) {
		t.Fatal("a chat added while every chat has a send in flight")
	}
	for chat := range int64(maxChats) {
		l.release(chat)
	}
	if l.acquire(maxChats, false, now.Add(time.Second)) {
		t.Fatal("a chat added while every chat was used recently")
	}
	if !l.acquire(maxChats, false, now.Add(chatIdle)) || len(l.chats) != 1 {
		t.Fatalf("idle chats not evicted: %d chats", len(l.chats))
	}
}

// The global limiter allows 25 messages per second.
func TestLimitsGlobal(t *testing.T) {
	l := newLimits()
	now := time.Now()
	if d := l.reserveGlobal(now); d != 0 {
		t.Fatalf("first token waits %s", d)
	}
	if d := l.reserveGlobal(now); d != time.Second/globalPerSecond {
		t.Fatalf("second token waits %s, want %s", d, time.Second/globalPerSecond)
	}
}
