package handler

import (
	"net/http"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/viogus/oci-helper-go/internal/db"
)

func TestHandleUsers_List(t *testing.T) {
	_, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	seedUser(t, store, "alice", "pass1", "admin")
	seedUser(t, store, "bob", "pass2", "user")

	resp := authedReq(t, ts, http.MethodGet, "/api/users", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/users: %d, want 200", resp.StatusCode)
	}

	m := jsonMap(t, resp)
	data, ok := m["data"].([]interface{})
	if !ok {
		t.Fatalf("data is not array: %T", m["data"])
	}
	if len(data) < 2 {
		t.Fatalf("got %d users, want >= 2", len(data))
	}
}

func TestHandleUsers_Create(t *testing.T) {
	_, _, ts, cleanup := setupTestServer(t)
	defer cleanup()

	body := `{"username":"charlie","password":"secret","role":"user","email":"c@test.com"}`
	resp := authedReq(t, ts, http.MethodPost, "/api/users", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/users: %d, want 200", resp.StatusCode)
	}

	m := jsonMap(t, resp)
	if m["username"] != "charlie" {
		t.Fatalf("username = %v, want charlie", m["username"])
	}
	if m["role"] != "user" {
		t.Fatalf("role = %v, want user", m["role"])
	}
}

func TestHandleUsers_Create_MissingUsername(t *testing.T) {
	_, _, ts, cleanup := setupTestServer(t)
	defer cleanup()

	resp := authedReq(t, ts, http.MethodPost, "/api/users", `{"password":"x"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /api/users (missing username): %d, want 400", resp.StatusCode)
	}
	m := jsonMap(t, resp)
	if m["error"] != "username and password required" {
		t.Fatalf("error = %v, want 'username and password required'", m["error"])
	}
}

func TestHandleUsers_Create_Duplicate(t *testing.T) {
	_, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	seedUser(t, store, "charlie", "x", "user")

	resp := authedReq(t, ts, http.MethodPost, "/api/users", `{"username":"charlie","password":"y"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /api/users (duplicate): %d, want 400", resp.StatusCode)
	}
	m := jsonMap(t, resp)
	if m["error"] == nil {
		t.Fatal("expected error for duplicate username, got none")
	}
}

func TestHandleUserByID_Delete(t *testing.T) {
	_, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	u := seedUser(t, store, "deleteme", "x", "user")

	resp := authedReq(t, ts, http.MethodDelete, "/api/users/"+itoa(u.ID), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/users/%d: %d, want 200", u.ID, resp.StatusCode)
	}

	list, _ := store.ListUsers()
	for _, user := range list {
		if user.ID == u.ID {
			t.Fatal("user still exists after delete")
		}
	}
}

func TestHandleUserByID_ResetPassword(t *testing.T) {
	_, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	u := seedUser(t, store, "resetme", "oldpass", "user")

	resp := authedReq(t, ts, http.MethodDelete, "/api/users/"+itoa(u.ID)+"/reset-password", `{"password":"newpass"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reset password: %d, want 200", resp.StatusCode)
	}
	m := jsonMap(t, resp)
	if m["status"] != "ok" {
		t.Fatalf("status = %v, want ok", m["status"])
	}
}

func TestHandleUserByID_ClearMFA(t *testing.T) {
	_, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	u := seedUser(t, store, "mfauser", "x", "user")
	if err := store.UpdateUserMFA(u.ID, "secret", true); err != nil {
		t.Fatalf("enable mfa: %v", err)
	}

	resp := authedReq(t, ts, http.MethodDelete, "/api/users/"+itoa(u.ID)+"/mfa", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear mfa: %d, want 200", resp.StatusCode)
	}
	m := jsonMap(t, resp)
	if m["status"] != "ok" {
		t.Fatalf("status = %v, want ok", m["status"])
	}
}

func TestHandleUserByID_InvalidID(t *testing.T) {
	_, _, ts, cleanup := setupTestServer(t)
	defer cleanup()

	// Deleting a non-existent user ID succeeds silently (0 rows affected).
	resp := authedReq(t, ts, http.MethodDelete, "/api/users/99999", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE invalid user: %d, want 200", resp.StatusCode)
	}
}

func TestHandleUsers_DeleteLastAdmin(t *testing.T) {
	_, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	// Create only one admin user
	admin := seedUser(t, store, "onlyadmin", "pass", "admin")

	// Try to delete the only admin — should be rejected
	resp := authedReq(t, ts, http.MethodDelete, "/api/users/"+itoa(admin.ID), "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("DELETE last admin: %d, want 400", resp.StatusCode)
	}

	m := jsonMap(t, resp)
	if m["error"] == nil {
		t.Fatal("expected error for deleting last admin")
	}

	// Verify admin still exists
	list, _ := store.ListUsers()
	found := false
	for _, u := range list {
		if u.ID == admin.ID {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("last admin was deleted but should not have been")
	}

	// Now add a second admin and verify the first can be deleted
	seedUser(t, store, "admin2", "pass", "admin")
	resp2 := authedReq(t, ts, http.MethodDelete, "/api/users/"+itoa(admin.ID), "")
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("DELETE admin when another exists: %d, want 200", resp2.StatusCode)
	}
}

// TestDBUserLoginUsesDatabaseRole ensures users created through /api/users can
// actually authenticate with their password and get their DB role (previously
// only the bootstrap OCI_USERNAME/OCI_PASSWORD could log in).
func TestDBUserLoginUsesDatabaseRole(t *testing.T) {
	_, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	hash, err := bcrypt.GenerateFromPassword([]byte("s3cret"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if err := store.CreateUser(&db.User{Username: "bob", PasswordHash: string(hash), Role: "user"}); err != nil {
		t.Fatalf("create user: %v", err)
	}

	login := func(pass string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/login", nil)
		req.SetBasicAuth("bob", pass)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("login: %v", err)
		}
		return resp
	}

	if resp := login("wrong"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d, want 401", resp.StatusCode)
	}
	resp := login("s3cret")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid DB password: %d, want 200", resp.StatusCode)
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "oci_helper_session" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("login did not set session cookie")
	}

	// A "user" role must not reach admin-only endpoints.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/users", nil)
	req.AddCookie(cookie)
	adminResp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /api/users: %v", err)
	}
	if adminResp.StatusCode != http.StatusForbidden {
		t.Fatalf("user role on admin endpoint: %d, want 403", adminResp.StatusCode)
	}

	// Promote to admin and confirm the same password now yields admin access.
	u, _ := store.GetUserByUsername("bob")
	if err := store.UpdateUserRole(u.ID, "admin"); err != nil {
		t.Fatalf("update role: %v", err)
	}
	resp = login("s3cret")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-login: %d, want 200", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "oci_helper_session" {
			cookie = c
		}
	}
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/api/users", nil)
	req.AddCookie(cookie)
	adminResp, err = ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /api/users as admin: %v", err)
	}
	if adminResp.StatusCode != http.StatusOK {
		t.Fatalf("admin role on admin endpoint: %d, want 200", adminResp.StatusCode)
	}
}

func TestDeleteLastAdminRejected(t *testing.T) {
	_, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	a := seedUser(t, store, "admin-a", "x", "admin")
	resp := authedReq(t, ts, http.MethodDelete, "/api/users/"+itoa(a.ID), "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("delete last admin: %d, want 400", resp.StatusCode)
	}

	b := seedUser(t, store, "admin-b", "x", "admin")
	resp = authedReq(t, ts, http.MethodDelete, "/api/users/"+itoa(a.ID), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete one of two admins: %d, want 200", resp.StatusCode)
	}
	_ = b
}
