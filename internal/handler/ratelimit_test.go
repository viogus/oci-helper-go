package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClearBlockedIPResetsFailureWindow(t *testing.T) {
	rl := newLoginRateLimiter()
	defer rl.stop()

	const ip = "203.0.113.9"
	for i := 0; i < rl.maxHits; i++ {
		rl.allow(ip)
	}
	if !rl.isBlocked(ip) {
		t.Fatal("IP not blocked after max failures")
	}

	rl.clearBlockedIP(ip)
	if rl.isBlocked(ip) {
		t.Fatal("clearBlockedIP left the failure counter in place")
	}

	// Clearing "all" must reset counters too, not only the blocked map.
	for i := 0; i < rl.maxHits; i++ {
		rl.allow(ip)
	}
	rl.clearBlockedIP("")
	if rl.isBlocked(ip) {
		t.Fatal("clear-all left the failure counter in place")
	}
}

func TestExtractIPUsesRightmostForwardedFor(t *testing.T) {
	trustedProxyNets = nil // default: loopback/private peers are trusted
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.7")
	if got := extractIP(r); got != "203.0.113.7" {
		t.Fatalf("extractIP = %q, want rightmost valid address", got)
	}

	// A malformed right-most entry must not fall back to a client-controlled
	// earlier value.
	r.Header.Set("X-Forwarded-For", "1.2.3.4, not-an-ip")
	if got := extractIP(r); got != "127.0.0.1" {
		t.Fatalf("extractIP = %q, want peer address", got)
	}
}
