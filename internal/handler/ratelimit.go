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

func (rl *loginRateLimiter) allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	entry, ok := rl.entries[ip]
	if !ok || now.Sub(entry.start) > rl.window {
		rl.entries[ip] = &rateLimitEntry{count: 1, start: now}
		return true
	}
	entry.count++
	if entry.count >= rl.maxHits {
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
	// Check X-Forwarded-For from trusted proxies first. Use the right-most
	// valid address: with one reverse proxy in front, earlier entries are
	// client-controlled and must not be trusted (otherwise a caller can spoof
	// the first value and bypass login/IP rate limits).
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" && isTrustedProxy(r.RemoteAddr) {
		parts := strings.Split(xff, ",")
		if ip := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(ip) != nil {
			return ip
		}
	}
	// Fall back to X-Real-IP from trusted proxies.
	if xri := r.Header.Get("X-Real-IP"); xri != "" && isTrustedProxy(r.RemoteAddr) {
		if ip := strings.TrimSpace(xri); net.ParseIP(ip) != nil {
			return ip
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
		l.entries[key] = &rateLimitEntry{count: 1, start: now}
		return true
	}
	if e.count >= l.max {
		return false
	}
	e.count++
	return true
}
