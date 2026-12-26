package handler

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type rateLimitEntry struct {
	count int
	start time.Time
}

type loginRateLimiter struct {
	mu              sync.Mutex
	entries         map[string]*rateLimitEntry
	blockedIPs      map[string]time.Time
	window          time.Duration
	blockTTL        time.Duration
	maxHits         int
	cleanupInterval time.Duration
	stopCh          chan struct{}
}

func newLoginRateLimiter() *loginRateLimiter {
	rl := &loginRateLimiter{
		entries:         make(map[string]*rateLimitEntry),
		blockedIPs:      make(map[string]time.Time),
		window:          15 * time.Minute,
		blockTTL:        24 * time.Hour,
		maxHits:         5,
		cleanupInterval: 5 * time.Minute,
		stopCh:          make(chan struct{}),
	}
	go rl.cleanupLoop()
	return rl
}

const maxLimiterEntries = 10000

func (rl *loginRateLimiter) allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	entry, ok := rl.entries[ip]
	if !ok || now.Sub(entry.start) > rl.window {
		if !ok && len(rl.entries) >= maxLimiterEntries {
			for k, e := range rl.entries {
				if now.Sub(e.start) > rl.window {
					delete(rl.entries, k)
				}
			}
			if len(rl.entries) >= maxLimiterEntries {
				var oldestK string
				var oldestT time.Time
				for k, e := range rl.entries {
					if oldestK == "" || e.start.Before(oldestT) {
						oldestK, oldestT = k, e.start
					}
				}
				delete(rl.entries, oldestK)
			}
		}
		rl.entries[ip] = &rateLimitEntry{count: 1, start: now}
		return true
	}
	entry.count++
	if entry.count >= rl.maxHits {
		if _, exists := rl.blockedIPs[ip]; !exists && len(rl.blockedIPs) >= maxLimiterEntries {
			for k, t := range rl.blockedIPs {
				if now.Sub(t) > rl.blockTTL {
					delete(rl.blockedIPs, k)
				}
			}
			if len(rl.blockedIPs) >= maxLimiterEntries {
				var oldestK string
				var oldestT time.Time
				for k, t := range rl.blockedIPs {
					if oldestK == "" || t.Before(oldestT) {
						oldestK, oldestT = k, t
					}
				}
				delete(rl.blockedIPs, oldestK)
			}
		}
		rl.blockedIPs[ip] = now
		return false
	}
	return true
}

func (rl *loginRateLimiter) reset(ip string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	delete(rl.entries, ip)
}

func (rl *loginRateLimiter) isBlocked(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	// Check persistent blacklist first.
	if _, blocked := rl.blockedIPs[ip]; blocked {
		return true
	}
	// Check time-window rate limit.
	entry, ok := rl.entries[ip]
	if ok && time.Since(entry.start) <= rl.window && entry.count >= rl.maxHits {
		return true
	}
	return false
}

func (rl *loginRateLimiter) clearBlockedIP(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if ip == "" {
		// Clear both the persistent block list and the failure counters;
		// otherwise isBlocked still reports true until the 15-minute window
		// expires because entries[ip].count >= maxHits.
		rl.blockedIPs = make(map[string]time.Time)
		rl.entries = make(map[string]*rateLimitEntry)
		return true
	}
	_, exists := rl.blockedIPs[ip]
	delete(rl.blockedIPs, ip)
	delete(rl.entries, ip)
	return exists
}

func (rl *loginRateLimiter) cleanupLoop() {
	ticker := time.NewTicker(rl.cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			rl.mu.Lock()
			now := time.Now()
			for ip, entry := range rl.entries {
				if now.Sub(entry.start) > rl.window {
					delete(rl.entries, ip)
				}
			}
			for ip, blockedAt := range rl.blockedIPs {
				if now.Sub(blockedAt) > rl.blockTTL {
					delete(rl.blockedIPs, ip)
				}
			}
			rl.mu.Unlock()
		case <-rl.stopCh:
			return
		}
	}
}

func (rl *loginRateLimiter) stop() {
	close(rl.stopCh)
}

func extractIP(r *http.Request) string {
	// Trust forwarded headers only when the immediate peer is a trusted proxy.
	// Walk X-Forwarded-For from right to left, skipping trusted proxy hops so
	// multi-proxy deployments resolve the real client IP without trusting
	// spoofed left-side entries.
	if isTrustedProxy(r.RemoteAddr) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			var fallback string
			for i := len(parts) - 1; i >= 0; i-- {
				ip := strings.TrimSpace(parts[i])
				if net.ParseIP(ip) == nil {
					break
				}
				if fallback == "" {
					fallback = ip
				}
				if !isTrustedProxy(ip) {
					return ip
				}
			}
			if fallback != "" {
				return fallback
			}
		}
		if xri := r.Header.Get("X-Real-IP"); xri != "" {
			if ip := strings.TrimSpace(xri); net.ParseIP(ip) != nil {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// windowLimiter is a process-wide fixed-window counter (e.g. max N geo
// lookups per minute) shared by all callers.
type windowLimiter struct {
	mu     sync.Mutex
	window time.Duration
	max    int
	start  time.Time
	count  int
}

func newWindowLimiter(max int, window time.Duration) *windowLimiter {
	return &windowLimiter{max: max, window: window}
}

func (l *windowLimiter) allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.start.IsZero() || now.Sub(l.start) >= l.window {
		l.start = now
		l.count = 1
		return true
	}
	if l.count >= l.max {
		return false
	}
	l.count++
	return true
}

// keyedWindowLimiter is a per-key fixed-window counter for unauthenticated
// endpoints (e.g. /api/ip-info keyed by caller IP).
type keyedWindowLimiter struct {
	mu      sync.Mutex
	entries map[string]*rateLimitEntry
	window  time.Duration
	max     int
	lastGC  time.Time
}

func newKeyedWindowLimiter(max int, window time.Duration) *keyedWindowLimiter {
	return &keyedWindowLimiter{
		entries: make(map[string]*rateLimitEntry),
		window:  window,
		max:     max,
	}
}

func (l *keyedWindowLimiter) allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.lastGC) > l.window {
		for k, e := range l.entries {
			if now.Sub(e.start) > l.window {
				delete(l.entries, k)
			}
		}
		l.lastGC = now
	}
	e, ok := l.entries[key]
	if !ok || now.Sub(e.start) > l.window {
		if !ok && len(l.entries) >= maxLimiterEntries {
			for k, ent := range l.entries {
				if now.Sub(ent.start) > l.window {
					delete(l.entries, k)
				}
			}
			if len(l.entries) >= maxLimiterEntries {
				var oldestK string
				var oldestT time.Time
				for k, ent := range l.entries {
					if oldestK == "" || ent.start.Before(oldestT) {
						oldestK, oldestT = k, ent.start
					}
				}
				delete(l.entries, oldestK)
			}
		}
		l.entries[key] = &rateLimitEntry{count: 1, start: now}
		return true
	}
	if e.count >= l.max {
		return false
	}
	e.count++
	return true
}
