package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/viogus/oci-helper-go/internal/auth"
	"github.com/viogus/oci-helper-go/internal/db"
)

// TestOAuthEmailAllowed covers the Google OAuth fail-closed allowlist.
func TestOAuthEmailAllowed(t *testing.T) {
	cases := []struct {
		name      string
		allowlist string
		email     string
		want      bool
	}{
		{"empty allowlist denies", "", "victim@gmail.com", false},
		{"blank allowlist denies", "  ,, ", "victim@gmail.com", false},
		{"exact match", "me@example.com", "me@example.com", true},
		{"case-insensitive", "Me@Example.com", "me@example.com", true},
		{"whitespace tolerant", " a@x.com , me@example.com ", "me@example.com", true},
		{"non-listed denies", "other@example.com", "victim@gmail.com", false},
		{"empty email denies", "me@example.com", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := oauthEmailAllowed(tc.allowlist, tc.email); got != tc.want {
				t.Fatalf("oauthEmailAllowed(%q, %q) = %v, want %v", tc.allowlist, tc.email, got, tc.want)
			}
		})
	}
}

// TestNonAdminDeniedSensitiveEndpoints verifies that a session with role
// "user" cannot reach admin-only sensitive endpoints.
func TestNonAdminDeniedSensitiveEndpoints(t *testing.T) {
	srv, _, ts, cleanup := setupTestServer(t)
	defer cleanup()

	cookie := srv.auth.CreateSession("bob", "user")

	endpoints := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/backup", `{"password":"x"}`},
		{http.MethodPost, "/api/restore", `{"password":"x","data":"x"}`},
		{http.MethodGet, "/api/keys", ""},
		{http.MethodGet, "/api/ssh/keys", ""},
		{http.MethodGet, "/api/admin/blacklist", ""},
		{http.MethodPost, "/api/admin/blacklist/clear", `{"ip":""}`},
		{http.MethodPost, "/api/mfa/setup", ""},
		{http.MethodPost, "/api/mfa/verify", `{"code":"000000"}`},
		{http.MethodPost, "/api/tenants", `{}`},
		{http.MethodPost, "/api/tenants/upload", ""},
		{http.MethodGet, "/api/admin/hostkeys", ""},
		{http.MethodPost, "/api/admin/hostkeys/reset", `{}`},
		{http.MethodPost, "/api/cloudflare/cfgs", `{"name":"x"}`},
		{http.MethodPost, "/api/cloudflare/bindings", `{"instanceId":"1:x","name":"a.example.com","zoneId":"z1"}`},
		{http.MethodPost, "/api/cloudflare/oci-sync", `{"tenant_id":1,"zone_id":"z1","action":"update"}`},
		{http.MethodPost, "/api/cloudflare/auto-sync/trigger", ""},
		{http.MethodPost, "/api/cloudflare/update-ip", `{"zoneId":"z1","name":"a","newIp":"1.2.3.4"}`},
		{http.MethodPost, "/api/instances/1:ocid", `{"action":"terminate","tenantId":1}`},
		{http.MethodPost, "/api/instances/1:ocid", `{"action":"stopChangeIp","tenantId":1}`},
		{http.MethodPost, "/api/instances/1:ocid", `{"action":"start","tenantId":1}`},
		{http.MethodPost, "/api/instances/1:ocid", `{"action":"stop","tenantId":1}`},
		{http.MethodPost, "/api/instances/1:ocid", `{"action":"reboot","tenantId":1}`},
		{http.MethodPost, "/api/instances/1:ocid", `{"action":"softstop","tenantId":1}`},
		{http.MethodPost, "/api/instances/1:ocid", `{"action":"softreset","tenantId":1}`},
		{http.MethodPost, "/api/ai/chat", `{"message":"hi"}`},
		{http.MethodDelete, "/api/ai/chat/cache", ""},
		{http.MethodGet, "/api/cloudflare/zones", ""},
		{http.MethodGet, "/api/cloudflare/cfgs", ""},
		{http.MethodGet, "/api/cloudflare/bindings", ""},
		{http.MethodGet, "/api/cloudflare/auto-sync/status", ""},
		{http.MethodGet, "/api/tenants/1/users", ""},
		{http.MethodPost, "/api/instances/check-alive", `{"tenant_id":1,"instance_ids":["1:x"]}`},
		{http.MethodPost, "/api/instances/check-alive-batch", `{"tenant_id":1}`},
		{http.MethodGet, "/api/update/check", ""},
		{http.MethodGet, "/api/audit", ""},
		{http.MethodGet, "/api/logs", ""},
		{http.MethodGet, "/api/logs/ws", ""},
		{http.MethodPost, "/api/notify/test", ""},
		{http.MethodPost, "/api/dingtalk/notify", `{"content":"hi"}`},
		{http.MethodPost, "/api/dingtalk/test", ""},
		{http.MethodPost, "/api/captcha/send", `{"recipient":"telegram"}`},
		{http.MethodGet, "/api/shell/ws", ""},
		{http.MethodGet, "/api/instances/vnc/proxy", ""},
		{http.MethodPost, "/api/instances/change-ip", `{"tenant_id":1,"instance_id":"1:ocid","change_cf_dns":true}`},
		{http.MethodPost, "/api/mem-tasks/change-ip", `{"action":"add","tenant_id":1,"instance_id":"1:ocid","change_cf_dns":true}`},
		{http.MethodPost, "/api/sync/1", ""},
		{http.MethodDelete, "/api/vcns/ocid1.vcn.test?tenant_id=1", ""},
		{http.MethodDelete, "/api/public-ips/ocid1.pip.test?tenant_id=1", ""},
		{http.MethodPost, "/api/boot-volumes/ocid1.bv.test/terminate", `{"tenantId":1}`},
		{http.MethodPost, "/api/security-rules", `{"action":"addIngress","tenant_id":1}`},
		{http.MethodPost, "/api/defense/enable", `{"tenant_id":1}`},
	}
	for _, ep := range endpoints {
		resp := authedReqNoLogin(t, ts, ep.method, ep.path, ep.body, cookie)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s as role=user: got %d, want 403", ep.method, ep.path, resp.StatusCode)
		}
	}
}

// TestAdminAllowedSensitiveEndpoints is the positive control: the same
// endpoints accept an admin session (they may still fail on validation, but
// must not be rejected with 403).
func TestAdminAllowedSensitiveEndpoints(t *testing.T) {
	srv, _, ts, cleanup := setupTestServer(t)
	defer cleanup()

	cookie := srv.auth.CreateSession("admin", "admin")

	for _, path := range []string{"/api/keys", "/api/ssh/keys", "/api/admin/blacklist"} {
		resp := authedReqNoLogin(t, ts, http.MethodGet, path, "", cookie)
		resp.Body.Close()
		if resp.StatusCode == http.StatusForbidden {
			t.Errorf("GET %s as admin: got 403, want non-403", path)
		}
	}
}

// TestLogoutRevokesOnlyOwnSession ensures logging out one session does not
// invalidate every other session.
func TestLogoutRevokesOnlyOwnSession(t *testing.T) {
	srv, _, ts, cleanup := setupTestServer(t)
	defer cleanup()

	c1 := srv.auth.CreateSession("admin", "admin")
	c2 := srv.auth.CreateSession("admin", "admin")

	// Sanity: both sessions work.
	for i, c := range []string{c1, c2} {
		resp := authedReqNoLogin(t, ts, http.MethodGet, "/api/config", "", c)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("session %d before logout: got %d, want 200", i+1, resp.StatusCode)
		}
	}

	// Log out session 1.
	resp := authedReqNoLogin(t, ts, http.MethodPost, "/api/logout", "", c1)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logout: got %d, want 200", resp.StatusCode)
	}

	// Session 1 must now be rejected...
	resp = authedReqNoLogin(t, ts, http.MethodGet, "/api/config", "", c1)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked session: got %d, want 401", resp.StatusCode)
	}

	// ...while session 2 stays valid.
	resp = authedReqNoLogin(t, ts, http.MethodGet, "/api/config", "", c2)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("other session after peer logout: got %d, want 200", resp.StatusCode)
	}
}

// TestCSRFRequiredOnStateChanging ensures a valid session alone is not enough;
// the CSRF token is mandatory for mutating methods.
func TestCSRFRequiredOnStateChanging(t *testing.T) {
	srv, _, ts, cleanup := setupTestServer(t)
	defer cleanup()

	cookie := srv.auth.CreateSession("admin", "admin")

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/config",
		strings.NewReader(`{"key":"k","value":"v"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "oci_helper_session", Value: cookie})
	// Deliberately no X-CSRF-Token header.
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST without CSRF token: got %d, want 403", resp.StatusCode)
	}
}

// TestBuildTrustedProxies verifies CIDR and bare-IP parsing.
func TestBuildTrustedProxies(t *testing.T) {
	nets := buildTrustedProxies([]string{"10.0.0.0/8", "192.168.1.5", "::1", "not-a-cidr", ""})
	if len(nets) != 3 {
		t.Fatalf("parsed %d networks, want 3", len(nets))
	}

	// Explicit allowlist must override the loopback/private default.
	old := trustedProxyNets
	trustedProxyNets = nets
	defer func() { trustedProxyNets = old }()

	if !isTrustedProxy("10.1.2.3:5555") {
		t.Error("10.1.2.3 should be trusted via 10.0.0.0/8")
	}
	if !isTrustedProxy("192.168.1.5:1") {
		t.Error("192.168.1.5 should be trusted")
	}
	if isTrustedProxy("203.0.113.9:1") {
		t.Error("203.0.113.9 must not be trusted")
	}
}

func TestSameOriginWS(t *testing.T) {
	cases := []struct {
		name   string
		origin string
		host   string
		want   bool
	}{
		{"empty origin allowed", "", "panel.example.com:8818", true},
		{"exact match", "https://panel.example.com:8818", "panel.example.com:8818", true},
		{"case insensitive", "https://PANEL.Example.COM", "panel.example.com", true},
		{"different port rejected", "https://panel.example.com:9999", "panel.example.com:8818", false},
		{"different host rejected", "https://evil.example.com", "panel.example.com", false},
		{"malformed origin rejected", "://bad-origin", "panel.example.com", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/api/shell/ws", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if got := sameOriginWS(req); got != tc.want {
				t.Fatalf("sameOriginWS(origin=%q, host=%q) = %v, want %v", tc.origin, tc.host, got, tc.want)
			}
		})
	}
}

func TestConfigPostRejectsDisallowedKeysAndMFARefreshesCache(t *testing.T) {
	srv, _, ts, cleanup := setupTestServer(t)
	defer cleanup()

	// Security-critical keys must not be writable via /api/config.
	for _, body := range []string{
		`{"key":"mfa_secret","value":"JBSWY3DPEHPK3PXP"}`,
		`{"key":"mfa_enabled","value":"true"}`,
		`{"key":"ssh_key_encryption_key","value":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`,
		`{"key":"global_session_min_iat","value":"0"}`,
	} {
		resp := authedReq(t, ts, http.MethodPost, "/api/config", body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /api/config %s: got %d, want 400", body, resp.StatusCode)
		}
	}

	// setConfig (used by /api/mfa/setup & verify) must still refresh mfaCache.
	srv.setConfig("mfa_secret", "JBSWY3DPEHPK3PXP")
	srv.setConfig("mfa_enabled", "true")

	srv.mfaCacheMu.RLock()
	enabled := srv.mfaCache.enabled
	secret := srv.mfaCache.secret
	srv.mfaCacheMu.RUnlock()
	if !enabled || secret != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("mfaCache not refreshed: enabled=%v secret=%q", enabled, secret)
	}
}

func TestTenantRedactionForNonAdmin(t *testing.T) {
	srv, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	tid := seedTenant(t, store)
	userCookie := srv.auth.CreateSession("bob", "user")

	resp := authedReqNoLogin(t, ts, http.MethodGet, "/api/tenants", "", userCookie)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/tenants as user: %d, want 200", resp.StatusCode)
	}
	var payload struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Data) != 1 {
		t.Fatalf("got %d tenants, want 1", len(payload.Data))
	}
	for _, field := range []string{"keyFile", "fingerprint", "userOcid"} {
		if v, _ := payload.Data[0][field].(string); v != "" {
			t.Errorf("non-admin /api/tenants leaked %s=%q", field, v)
		}
	}

	// Single-tenant GET also redacts.
	r2 := authedReqNoLogin(t, ts, http.MethodGet, "/api/tenants/"+strconv.FormatInt(tid, 10), "", userCookie)
	if r2.StatusCode == http.StatusOK {
		m := jsonMap(t, r2)
		if v, _ := m["keyFile"].(string); v != "" {
			t.Errorf("non-admin /api/tenants/{id} leaked keyFile=%q", v)
		}
	} else {
		r2.Body.Close()
	}
}

func TestValidateSessionFailsClosed(t *testing.T) {
	srv, store, _, cleanup := setupTestServer(t)
	defer cleanup()

	// Create and immediately delete a DB user — a session tagged Source="db" must be rejected.
	u := &db.User{Username: "alice", PasswordHash: "hash", Role: "user"}
	if err := store.CreateUser(u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	if !srv.validateSession(&auth.Session{User: "alice", Role: "user", Source: "db"}) {
		t.Fatal("existing db user should validate")
	}
	if _, err := store.DeleteUserIfNotLastAdmin(u.ID); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	if srv.validateSession(&auth.Session{User: "alice", Role: "user", Source: "db"}) {
		t.Fatal("deleted db user session must be rejected")
	}

	// Corrupt global_session_min_iat must fail closed.
	if err := store.SetConfig("global_session_min_iat", "not-a-number"); err != nil {
		t.Fatalf("set corrupt min_iat: %v", err)
	}
	if srv.validateSession(&auth.Session{User: "bob", Role: "user"}) {
		t.Fatal("corrupt global_session_min_iat must fail closed")
	}
}

func TestSameOriginWSSchemeCheckTrustedProxy(t *testing.T) {
	old := trustedProxyNets
	trustedProxyNets = buildTrustedProxies([]string{"127.0.0.1"})
	defer func() { trustedProxyNets = old }()

	req := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/shell/ws", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "panel.example.com"
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Origin", "http://panel.example.com")
	if sameOriginWS(req) {
		t.Fatal("http:// origin must be rejected when trusted proxy declares https")
	}
	req.Header.Set("Origin", "https://panel.example.com")
	if !sameOriginWS(req) {
		t.Fatal("https:// origin should match when trusted proxy declares https")
	}
}

func TestTenantPatchValidatesDingTalkWebhookAndIgnoresMask(t *testing.T) {
	srv, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	tid := seedTenant(t, store)
	_ = srv
	validURL := "https://oapi.dingtalk.com/robot/send?access_token=abc123def456"
	tidStr := strconv.FormatInt(tid, 10)
	path := "/api/tenants/" + tidStr

	// SSRF destination must be rejected.
	resp := authedReq(t, ts, http.MethodPatch, path, `{"notify_dingtalk":"http://169.254.169.254/latest/meta-data/"}`)
	m := jsonMap(t, resp)
	if _, hasErr := m["error"]; !hasErr {
		t.Fatalf("expected SSRF error for non-dingtalk URL, got %v", m)
	}

	// Valid URL succeeds.
	resp = authedReq(t, ts, http.MethodPatch, path, `{"notify_dingtalk":"`+validURL+`"}`)
	resp.Body.Close()
	if got, _ := store.GetConfig("tenant_ndtalk_" + tidStr); got != validURL {
		t.Fatalf("stored webhook = %q, want %q", got, validURL)
	}

	// Masked round-trip must not overwrite stored webhook.
	resp = authedReq(t, ts, http.MethodPatch, path, `{"notify_dingtalk":"ht***56"}`)
	resp.Body.Close()
	if got, _ := store.GetConfig("tenant_ndtalk_" + tidStr); got != validURL {
		t.Fatalf("masked round-trip overwrote webhook: got %q, want %q", got, validURL)
	}
}

func TestMFARateLimitReturns429(t *testing.T) {
	srv, _, ts, cleanup := setupTestServer(t)
	defer cleanup()

	srv.setConfig("mfa_secret", "JBSWY3DPEHPK3PXP")
	srv.setConfig("mfa_enabled", "true")
	cookie := srv.auth.CreateSession("admin", "admin")

	var lastStatus int
	for i := 0; i < 6; i++ {
		resp := authedReqNoLogin(t, ts, http.MethodPost, "/api/mfa/verify", `{"code":"000000"}`, cookie)
		lastStatus = resp.StatusCode
		resp.Body.Close()
	}
	if lastStatus != http.StatusTooManyRequests {
		t.Fatalf("6th MFA verify attempt: got %d, want 429", lastStatus)
	}
}

func TestNetworkStatusRejectsOverCap(t *testing.T) {
	_, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	tid := seedTenant(t, store)
	ids := make([]string, 101)
	for i := range ids {
		ids[i] = `"` + strconv.FormatInt(tid, 10) + `:ocid1.instance.oc1.iad.` + strconv.Itoa(i) + `"`
	}
	body := `{"tenant_id":` + strconv.FormatInt(tid, 10) + `,"instance_ids":[` + strings.Join(ids, ",") + `]}`
	resp := authedReq(t, ts, http.MethodPost, "/api/instances/network-status", body)
	m := jsonMap(t, resp)
	if _, hasErr := m["error"]; !hasErr {
		t.Fatalf("expected cap error for 101 instance_ids, got %v", m)
	}
}

func TestDingTalkTestRejectsTamperedWebhook(t *testing.T) {
	_, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	if err := store.SetConfig("dingtalk_webhook", "http://169.254.169.254/latest/meta-data/"); err != nil {
		t.Fatalf("set tampered webhook: %v", err)
	}
	resp := authedReq(t, ts, http.MethodPost, "/api/dingtalk/test", `{}`)
	m := jsonMap(t, resp)
	msg, _ := m["error"].(string)
	if !strings.Contains(msg, "invalid dingtalk_webhook") {
		t.Fatalf("expected invalid dingtalk_webhook rejection, got %v", m)
	}
}
