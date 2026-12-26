package handler

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/viogus/oci-helper-go/internal/auth"
	"github.com/viogus/oci-helper-go/internal/db"
	"golang.org/x/crypto/bcrypt"
)

// requireAdmin checks the session role and writes a 403 error if not admin.
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	sess := s.auth.GetSession(r)
	if sess == nil || sess.Role != "admin" {
		jsonErrStatus(w, "admin access required", http.StatusForbidden)
		return false
	}
	return true
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := s.store.ListUsers()
		if err != nil {
			s.apiErr(w, r, "list users: ", err)
			return
		}
		if list == nil {
			list = []db.User{}
		}
		jsonOK(w, map[string]interface{}{"data": list})

	case http.MethodPost:
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Email    string `json:"email"`
			Role     string `json:"role"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		if req.Username == "" || req.Password == "" {
			jsonErr(w, "username and password required")
			return
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
		if err != nil {
			s.apiErr(w, r, "hash password: ", err)
			return
		}
		if req.Role == "" {
			req.Role = "user"
		}
		if req.Role != "admin" && req.Role != "user" {
			jsonErr(w, "role must be admin or user")
			return
		}
		u := &db.User{
			Username:     req.Username,
			PasswordHash: string(hash),
			Role:         req.Role,
			Email:        req.Email,
		}
		if err := s.store.CreateUser(u); err != nil {
			s.apiErr(w, r, "create user: ", err)
			return
		}
		s.audit(0, "user:create", req.Username, r)
		jsonOK(w, map[string]interface{}{
			"id":       u.ID,
			"username": u.Username,
			"role":     u.Role,
			"email":    u.Email,
		})

	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleUserByID(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	idStr := strings.TrimPrefix(r.URL.Path, "/api/users/")
	idStr = strings.TrimSuffix(idStr, "/")
	parts := strings.SplitN(idStr, "/", 2)
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		jsonErr(w, "invalid user id")
		return
	}

	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch r.Method {
	case http.MethodDelete:
		if action == "mfa" || action == "mfa-device" {
			// Intentional admin break-glass recovery for lost authenticator devices:
			// force re-authentication and record the acting admin in audit log.
			target, _ := s.store.GetUserByID(id)
			if err := s.store.UpdateUserMFA(id, "", false); err != nil {
				s.apiErr(w, r, "clear mfa: ", err)
				return
			}
			if target != nil {
				s.setConfig("user_session_min_iat_"+target.Username, strconv.FormatInt(time.Now().UnixNano(), 10))
			}
			actingUser := ""
			if sess := s.auth.GetSession(r); sess != nil {
				actingUser = sess.User
			}
			s.audit(0, "user:mfa:clear", "target="+strconv.FormatInt(id, 10)+" by="+actingUser, r)
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}
		if action == "reset-password" {
			var req struct {
				Password string `json:"password"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				s.apiErr(w, r, "invalid body: ", err)
				return
			}
			if req.Password == "" {
				jsonErr(w, "password required")
				return
			}
			u, err := s.store.GetUserByID(id)
			if err != nil || u == nil {
				jsonErr(w, "user not found")
				return
			}
			hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
			if err != nil {
				s.apiErr(w, r, "hash: ", err)
				return
			}
			if err := s.store.UpdateUserPassword(id, string(hash)); err != nil {
				s.apiErr(w, r, "update password: ", err)
				return
			}
			s.setConfig("user_session_min_iat_"+u.Username, strconv.FormatInt(time.Now().UnixNano(), 10))
			s.audit(0, "user:password:reset", strconv.FormatInt(id, 10), r)
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}
		if action == "" {
			target, _ := s.store.GetUserByID(id)
			deleted, err := s.store.DeleteUserIfNotLastAdmin(id)
			if err != nil {
				s.apiErr(w, r, "delete user: ", err)
				return
			}
			if !deleted {
				// Distinguish "not found" (kept idempotent) from the last-admin
				// guard so the UI can show a useful message.
				if target != nil && target.Role == "admin" {
					jsonErr(w, "cannot delete the last admin user")
					return
				}
			} else if target != nil {
				s.setConfig("user_session_min_iat_"+target.Username, strconv.FormatInt(time.Now().UnixNano(), 10))
			}
			s.audit(0, "user:delete", strconv.FormatInt(id, 10), r)
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}
		jsonErr(w, "unknown action: "+action)

	case http.MethodPost:
		switch action {
		case "mfa/setup":
			u, err := s.store.GetUserByID(id)
			if err != nil || u == nil {
				jsonErr(w, "user not found")
				return
			}
			if u.MFAEnabled && u.MFASecret != "" {
				if !s.mfaLimiter.allow(extractIP(r) + "|user:" + strconv.FormatInt(id, 10)) {
					jsonErrStatus(w, "too many MFA attempts, try again later", http.StatusTooManyRequests)
					return
				}
				var req struct {
					Code string `json:"code"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				if !s.auth.ValidateTOTP("user:"+u.Username, u.MFASecret, req.Code) {
					jsonErr(w, "valid current TOTP code required to reset MFA")
					return
				}
			}
			secret := auth.GenerateMFA()
			if err := s.store.UpdateUserMFA(id, secret, false); err != nil {
				s.apiErr(w, r, "save mfa secret: ", err)
				return
			}
			uri := auth.TOTPURI(secret, u.Username, "oci-helper")
			s.audit(0, "user:mfa:setup", u.Username, r)
			jsonOK(w, map[string]string{"secret": secret, "uri": uri})
			return

		case "mfa/verify":
			if !s.mfaLimiter.allow(extractIP(r) + "|user:" + strconv.FormatInt(id, 10)) {
				jsonErrStatus(w, "too many MFA attempts, try again later", http.StatusTooManyRequests)
				return
			}
			var req struct {
				Code string `json:"code"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				s.apiErr(w, r, "invalid body: ", err)
				return
			}
			u, err := s.store.GetUserByID(id)
			if err != nil || u == nil {
				jsonErr(w, "user not found")
				return
			}
			if u.MFASecret == "" {
				jsonErr(w, "MFA not set up, call mfa/setup first")
				return
			}
			if !s.auth.ValidateTOTP("user:"+u.Username, u.MFASecret, req.Code) {
				jsonErr(w, "invalid code")
				return
			}
			if err := s.store.UpdateUserMFA(id, u.MFASecret, true); err != nil {
				s.apiErr(w, r, "enable mfa: ", err)
				return
			}
			s.audit(0, "user:mfa:enabled", u.Username, r)
			jsonOK(w, map[string]string{"status": "ok"})
			return

		case "mfa/disable":
			if !s.mfaLimiter.allow(extractIP(r) + "|user:" + strconv.FormatInt(id, 10)) {
				jsonErrStatus(w, "too many MFA attempts, try again later", http.StatusTooManyRequests)
				return
			}
			var req struct {
				Code string `json:"code"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				s.apiErr(w, r, "invalid body: ", err)
				return
			}
			u, err := s.store.GetUserByID(id)
			if err != nil || u == nil {
				jsonErr(w, "user not found")
				return
			}
			if u.MFASecret == "" || !s.auth.ValidateTOTP("user:"+u.Username, u.MFASecret, req.Code) {
				jsonErr(w, "valid TOTP code required to disable MFA")
				return
			}
			if err := s.store.UpdateUserMFA(id, "", false); err != nil {
				s.apiErr(w, r, "disable mfa: ", err)
				return
			}
			s.audit(0, "user:mfa:disabled", u.Username, r)
			jsonOK(w, map[string]string{"status": "ok"})
			return

		default:
			jsonErr(w, "unknown action: "+action)
		}

	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}
