package ratelimit

import (
	"fmt"
	"testing"
	"time"
)

// TestSlidingWindow checks the per-key sliding-window behavior: up to max
// requests per window per key, refusals beyond it, independent keys, and
// readmission once the window slides past.
func TestSlidingWindow(t *testing.T) {
	lim := New(time.Minute, 3)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if !lim.Allow("alice", now) {
			t.Fatalf("request %d rejected early", i)
		}
	}
	if lim.Allow("alice", now) {
		t.Error("4th request within the window accepted")
	}
	// A different key is unaffected.
	if !lim.Allow("bob", now) {
		t.Error("bob limited by alice's usage")
	}
	// After the window slides, alice is allowed again.
	if !lim.Allow("alice", now.Add(time.Minute+time.Second)) {
		t.Error("alice still limited after the window")
	}
}

// TestKeyCap checks the hard cap on tracked keys: with more than MaxKeys
// distinct active keys, the map stays bounded and the keys idle longest are
// evicted first, so memory and lock hold time cannot grow without bound.
func TestKeyCap(t *testing.T) {
	l := New(time.Hour, 1000000) // long window, huge per-key budget: nothing goes idle
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	for i := 0; i < MaxKeys+50; i++ {
		l.Allow(fmt.Sprintf("key-%d", i), now.Add(time.Duration(i)*time.Second))
	}

	l.mu.Lock()
	n := len(l.hits)
	_, oldestThere := l.hits["key-0"]
	_, boundaryThere := l.hits["key-50"]
	_, newestThere := l.hits[fmt.Sprintf("key-%d", MaxKeys+49)]
	l.mu.Unlock()

	if n != MaxKeys {
		t.Fatalf("tracked keys = %d, want exactly %d", n, MaxKeys)
	}
	if oldestThere {
		t.Error("oldest key key-0 still tracked after cap eviction")
	}
	if !boundaryThere {
		t.Error("key-50 evicted, want oldest-first eviction to stop at the cap")
	}
	if !newestThere {
		t.Error("newest key evicted, want oldest-first eviction")
	}
}
