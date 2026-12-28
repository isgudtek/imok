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

// clientIP returns the visitor IP for rate limiting. Behind Caddy the first
// X-Forwarded-For entry is the visitor, because Caddy replaces the header when
// no trusted proxies are configured. Direct connections use RemoteAddr.
func clientIP(r *http.Request) string {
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
