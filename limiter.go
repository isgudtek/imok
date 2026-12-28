package main

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ipLimiter is a token-bucket rate limiter keyed by an arbitrary string
// (tunnel host + visitor IP). It keeps memory bounded: when the table grows
// past maxLimiterKeys, buckets idle for more than limiterIdle are removed.
type ipLimiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

const (
	maxLimiterKeys = 10000
	limiterIdle    = 10 * time.Minute
)

func newIPLimiter() *ipLimiter {
	return &ipLimiter{buckets: map[string]*tokenBucket{}}
}

// allow takes one token from the bucket for key. It returns false when the
// bucket is empty. rps <= 0 or burst <= 0 means no limit.
func (l *ipLimiter) allow(key string, rps float64, burst int) bool {
	if rps <= 0 || burst <= 0 {
		return true
	}
	if burst < 1 {
		burst = 1
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buckets) > maxLimiterKeys {
		for k, b := range l.buckets {
			if now.Sub(b.last) > limiterIdle {
				delete(l.buckets, k)
			}
		}
	}
	b := l.buckets[key]
	if b == nil {
		b = &tokenBucket{tokens: float64(burst), last: now}
		l.buckets[key] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * rps
	if b.tokens > float64(burst) {
		b.tokens = float64(burst)
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// countLimiter is a fixed-window counter per key, for example anonymous
// sandbox creations per IP per hour. Memory stays bounded: expired entries
// are pruned when the table grows past maxCountKeys.
type countLimiter struct {
	mu     sync.Mutex
	counts map[string]*countEntry
}

type countEntry struct {
	n     int
	reset time.Time
}

const maxCountKeys = 10000

func newCountLimiter() *countLimiter {
	return &countLimiter{counts: map[string]*countEntry{}}
}

// allow counts one use for key inside the fixed window. limit <= 0 means no
// limit. It returns the number of uses left after this one, and whether the
// use is allowed.
func (l *countLimiter) allow(key string, limit int, window time.Duration) (int, bool) {
	if limit <= 0 || window <= 0 {
		return 0, true
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.counts) > maxCountKeys {
		for k, e := range l.counts {
			if now.After(e.reset) {
				delete(l.counts, k)
			}
		}
	}
	e := l.counts[key]
	if e == nil || !now.Before(e.reset) {
		e = &countEntry{reset: now.Add(window)}
		l.counts[key] = e
	}
	if e.n >= limit {
		return 0, false
	}
	e.n++
	return limit - e.n, true
}

// clientIP returns the visitor IP for rate limiting and audit. Order:
//  1. CF-Connecting-IP: set by Cloudflare to the real visitor when the host is
//     proxied (the public botarena.fun setup is proxied, so XFF is only the
//     Cloudflare edge IP).
//  2. First X-Forwarded-For entry: the visitor behind Caddy with no proxy in
//     front (Caddy replaces XFF unless trusted_proxies is set).
//  3. RemoteAddr: direct connections.
//
// Note: a visitor who reaches the origin without Cloudflare can spoof
// CF-Connecting-IP. Keep the orange cloud on, or add Caddy trusted_proxies.
func clientIP(r *http.Request) string {
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" && net.ParseIP(cf) != nil {
		return cf
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first := strings.TrimSpace(strings.Split(xff, ",")[0])
		if net.ParseIP(first) != nil {
			return first
		}
	}
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return ip
	}
	return r.RemoteAddr
}
