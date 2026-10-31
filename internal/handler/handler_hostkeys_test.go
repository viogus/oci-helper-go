package handler

import (
	"net/http"
	"testing"

	gossh "golang.org/x/crypto/ssh"
)

func TestHostKeyResetByInstanceAndAll(t *testing.T) {
	_, _, ts, cleanup := setupTestServer(t)
	defer cleanup()

	pub, _, err := ed25519Generate()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	key, _, _, _, err := gossh.ParseAuthorizedKey(pub)
	if err != nil {
		t.Fatalf("parse key: %v", err)
	}

	knownHostKeysMu.Lock()
	knownHostKeys = map[string]gossh.PublicKey{
		"ocid1.instance.a|203.0.113.1": key,
		"ocid1.instance.b|203.0.113.2": key,
	}
	knownHostKeysMu.Unlock()

	resp := authedReq(t, ts, http.MethodPost, "/api/admin/hostkeys/reset", `{"instance_id":"ocid1.instance.a"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reset instance: %d", resp.StatusCode)
	}
	m := jsonMap(t, resp)
	if m["cleared"] != float64(1) {
		t.Fatalf("cleared = %v, want 1", m["cleared"])
	}
	knownHostKeysMu.Lock()
	remaining := len(knownHostKeys)
	knownHostKeysMu.Unlock()
	if remaining != 1 {
		t.Fatalf("remaining keys = %d, want 1", remaining)
	}

	resp = authedReq(t, ts, http.MethodPost, "/api/admin/hostkeys/reset", `{}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reset all: %d", resp.StatusCode)
	}
	knownHostKeysMu.Lock()
	remaining = len(knownHostKeys)
	knownHostKeysMu.Unlock()
	if remaining != 0 {
		t.Fatalf("remaining keys after clear-all = %d, want 0", remaining)
	}
}
