package handler

import "testing"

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
