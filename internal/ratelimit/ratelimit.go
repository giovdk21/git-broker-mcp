// Package ratelimit provides a per-key sliding-window rate limiter shared by
// the MCP endpoint and the data plane, plus the client-IP helper used for
// rate-limit keying.
package ratelimit

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// MaxKeys is the hard cap on tracked keys: once more distinct keys appear,
// idle keys are dropped and then the keys idle longest are evicted, so memory
// and mutex hold time stay bounded no matter how many source IPs show up.
const MaxKeys = 1024

// Limiter is a per-key sliding-window rate limiter: each key may make at
// most max requests within any window-length period.
type Limiter struct {
	mu     sync.Mutex
	window time.Duration
	max    int
	hits   map[string][]time.Time
}

// New builds a Limiter with the given window and per-key maximum.
func New(window time.Duration, max int) *Limiter {
	return &Limiter{window: window, max: max, hits: map[string][]time.Time{}}
}

// Allow records a request for key at now and reports whether it is within
// the key's budget. Requests over the budget are refused and not recorded.
func (l *Limiter) Allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-l.window)
	h := l.hits[key]
	kept := h[:0]
	for _, t := range h {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.max {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	if len(l.hits) > MaxKeys {
		// Hard cap on the key space. Drop idle keys first, then the keys
		// idle longest. Evicting a live key resets its window — with more
		// than MaxKeys concurrently active keys the per-key limit is
		// meaningless anyway; the cap exists to bound the broker's own
		// memory and mutex hold time.
		for k, v := range l.hits {
			if len(v) == 0 || !v[len(v)-1].After(cutoff) {
				delete(l.hits, k)
			}
		}
		for len(l.hits) > MaxKeys {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for k, v := range l.hits {
				if len(v) == 0 {
					delete(l.hits, k)
					continue
				}
				if last := v[len(v)-1]; first || last.Before(oldestTime) {
					oldestKey, oldestTime, first = k, last, false
				}
			}
			if first {
				break
			}
			delete(l.hits, oldestKey)
		}
	}
	return true
}

// ClientIP returns the request's remote IP (without port) for rate-limit
// keying. Falls back to the raw RemoteAddr when it cannot be split.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
