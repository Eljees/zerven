package main

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ipBucket struct {
	tokens   float64
	lastSeen time.Time
}

// RateLimiter implements a pure-Go per-IP token-bucket rate limiter with automatic stale-IP eviction.
type RateLimiter struct {
	rate       float64
	burst      float64
	trustProxy bool
	mu         sync.Mutex
	buckets    map[string]*ipBucket
	stopCh     chan struct{}
}

func NewRateLimiter(ratePerSec float64, burst int, trustProxy bool) *RateLimiter {
	if ratePerSec <= 0 {
		return nil
	}
	if burst < 1 {
		burst = int(math.Ceil(ratePerSec))
		if burst < 1 {
			burst = 1
		}
	}
	rl := &RateLimiter{
		rate:       ratePerSec,
		burst:      float64(burst),
		trustProxy: trustProxy,
		buckets:    make(map[string]*ipBucket),
		stopCh:     make(chan struct{}),
	}
	go rl.cleanupLoop()
	return rl
}

func (rl *RateLimiter) Close() {
	if rl == nil {
		return
	}
	select {
	case <-rl.stopCh:
	default:
		close(rl.stopCh)
	}
}

func (rl *RateLimiter) cleanupLoop() {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-rl.stopCh:
			return
		case now := <-ticker.C:
			rl.mu.Lock()
			for ip, b := range rl.buckets {
				if now.Sub(b.lastSeen) > 3*time.Minute {
					delete(rl.buckets, ip)
				}
			}
			rl.mu.Unlock()
		}
	}
}

func (rl *RateLimiter) clientIP(r *http.Request) string {
	if rl.trustProxy {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			first := strings.TrimSpace(strings.Split(xff, ",")[0])
			if first != "" {
				return first
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
	}
	if host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr)); err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

// Allow consumes 1 token for the caller IP, returning (allowed, remainingTokens, retryAfterSeconds).
func (rl *RateLimiter) Allow(r *http.Request) (bool, int, int) {
	if rl == nil {
		return true, 0, 0
	}
	ip := rl.clientIP(r)
	now := time.Now()

	rl.mu.Lock()
	defer rl.mu.Unlock()

	b, exists := rl.buckets[ip]
	if !exists {
		b = &ipBucket{
			tokens:   rl.burst - 1,
			lastSeen: now,
		}
		rl.buckets[ip] = b
		return true, int(math.Floor(b.tokens)), 0
	}

	elapsed := now.Sub(b.lastSeen).Seconds()
	if elapsed > 0 {
		b.tokens = math.Min(rl.burst, b.tokens+elapsed*rl.rate)
	}
	b.lastSeen = now

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, int(math.Floor(b.tokens)), 0
	}

	needed := 1.0 - b.tokens
	retrySecs := int(math.Ceil(needed / rl.rate))
	if retrySecs < 1 {
		retrySecs = 1
	}
	return false, 0, retrySecs
}

func (rl *RateLimiter) WriteRateHeaders(h http.Header, remaining int) {
	if rl == nil {
		return
	}
	h.Set("X-RateLimit-Limit", strconv.Itoa(int(rl.burst)))
	h.Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
}
