// Package auth provides session-based authentication with bcrypt password validation,
package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

type Session struct {
	User      string    `json:"user"`
	Role      string    `json:"role"`
	Source    string    `json:"src,omitempty"` // "env", "db", "oauth", or ""
	CSRFToken string    `json:"csrf"`
	CreatedAt time.Time `json:"createdAt"`
	// SessionID uniquely identifies this session so it can be revoked
	// server-side (logout) without invalidating every other session.
	SessionID string `json:"sid"`
}

const sessionCookie = "oci_helper_session"
const sessionTTL = 24 * time.Hour

type Service struct {
	username      string
	passwordHash  []byte
	sessionKey    []byte
	mfaSecret     string
	mfaEnabled    bool
	secureCookies bool

	// revoked holds the SessionIDs that have been logged out, mapped to the
	// time they were revoked. Entries are pruned after sessionTTL.
	revokedMu sync.Mutex
	revoked   map[string]time.Time
	stopCh    chan struct{}

	// totpUsed records the last accepted TOTP time step per identity so a code
	// cannot be replayed within its 30s validity window (we accept ±1 step).
	totpMu   sync.Mutex
	totpUsed map[string]int64

	// Optional persistence and trust hooks wired by the HTTP server.
	persistMu   sync.RWMutex
	revokeFn    func(sid string, revokedAt int64) error
	isRevokedFn func(sid string) (bool, error)
	pruneFn     func(beforeUnix int64) error
	validateFn  func(sess *Session) bool
	trustedFn   func(r *http.Request) bool
}

// SetPersistence attaches persistent session revocation and dynamic validation
// callbacks (e.g. checking user existence and per-user/global min_iat timestamps).
func (s *Service) SetPersistence(revoke func(sid string, revokedAt int64) error, isRevoked func(sid string) (bool, error), prune func(beforeUnix int64) error, validate func(sess *Session) bool) {
	s.persistMu.Lock()
	s.revokeFn = revoke
	s.isRevokedFn = isRevoked
	s.pruneFn = prune
	s.validateFn = validate
	s.persistMu.Unlock()
}

// SetTrustedProxyFunc configures when X-Forwarded-Proto may be trusted for Secure cookies.
func (s *Service) SetTrustedProxyFunc(fn func(r *http.Request) bool) {
	s.persistMu.Lock()
	s.trustedFn = fn
	s.persistMu.Unlock()
}

func (s *Service) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	s.persistMu.RLock()
	fn := s.trustedFn
	s.persistMu.RUnlock()
	if fn == nil || !fn(r) {
		return false
	}
	return r.Header.Get("X-Forwarded-Proto") == "https"
}

// New creates an auth service. sessionKey may be nil, in which case a random
// per-process key is generated (sessions then do not survive a restart).
func New(username, password, mfaSecret string, mfaEnabled bool, secureCookies bool, sessionKey []byte) *Service {
	s := &Service{
		username:      username,
		mfaSecret:     mfaSecret,
		mfaEnabled:    mfaEnabled,
		secureCookies: secureCookies,
	}
	if password != "" {
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			panic("auth: bcrypt.GenerateFromPassword failed: " + err.Error())
		}
		s.passwordHash = hash
	}
	if len(sessionKey) == 32 {
		s.sessionKey = append([]byte(nil), sessionKey...)
	} else {
		sk := make([]byte, 32)
		if _, err := rand.Read(sk); err != nil {
			panic("auth: crypto/rand.Read failed for session key: " + err.Error())
		}
		s.sessionKey = sk
	}
	s.revoked = make(map[string]time.Time)
	s.totpUsed = make(map[string]int64)
	s.stopCh = make(chan struct{})
	go s.cleanupRevoked()
	return s
}

// cleanupRevoked periodically drops revoked-session entries older than the
// session TTL — after that the session would be expired anyway.
func (s *Service) cleanupRevoked() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			cutoff := time.Now().Add(-sessionTTL)
			s.revokedMu.Lock()
			for id, at := range s.revoked {
				if at.Before(cutoff) {
					delete(s.revoked, id)
				}
			}
			s.revokedMu.Unlock()

			s.persistMu.RLock()
			pruneFn := s.pruneFn
			s.persistMu.RUnlock()
			if pruneFn != nil {
				_ = pruneFn(cutoff.Unix())
			}

			// TOTP replay entries are only useful while the step is inside the
			// ±1-step window; prune anything older than ~10 minutes.
			minStep := time.Now().Unix()/30 - 20
			s.totpMu.Lock()
			for id, step := range s.totpUsed {
				if step < minStep {
					delete(s.totpUsed, id)
				}
			}
			s.totpMu.Unlock()
		case <-s.stopCh:
			return
		}
	}
}

// Close stops the background revocation-cleanup goroutine.
func (s *Service) Close() {
	if s.stopCh != nil {
		close(s.stopCh)
	}
}

func (s *Service) ValidatePassword(pw string) bool {
	if len(s.passwordHash) == 0 {
		return false
	}
	return bcrypt.CompareHashAndPassword(s.passwordHash, []byte(pw)) == nil
}

func (s *Service) Login(w http.ResponseWriter, r *http.Request) bool {
	user, _, ok := s.ValidateCredentials(r)
	if !ok {
		return false
	}
	s.SetLoginCookie(w, r, user, "admin")
	return true
}

// ValidateCredentials validates the BasicAuth header against the configured
// username and password. Does NOT set a cookie. Returns (username, true) on
// success, or ("", false) — the caller is responsible for writing the HTTP
// error response.
func (s *Service) ValidateCredentials(r *http.Request) (string, string, bool) {
	user, pass, ok := r.BasicAuth()
	if !ok {
		return "", "", false
	}
	if subtle.ConstantTimeCompare([]byte(user), []byte(s.username)) != 1 || !s.ValidatePassword(pass) {
		return "", "", false
	}
	return user, pass, true
}

// SetLoginCookie creates a signed session and writes it as a cookie.
// Use after credentials (and optionally MFA) have been validated.
func (s *Service) SetLoginCookie(w http.ResponseWriter, r *http.Request, user, role string) {
	s.SetLoginCookieWithSource(w, r, user, role, "")
}

// SetLoginCookieWithSource records the authentication source ("env", "db",
// "oauth") inside the signed session so server-side validation can reject
// deleted DB users without breaking allowlisted OAuth or env-admin sessions.
func (s *Service) SetLoginCookieWithSource(w http.ResponseWriter, r *http.Request, user, role, source string) {
	sess := Session{User: user, Role: role, Source: source, CSRFToken: randomToken(), CreatedAt: time.Now(), SessionID: randomToken()}
	data, err := json.Marshal(sess)
	if err != nil {
		http.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}
	signed := sign(data, s.sessionKey)
	encrypted, err := encryptSigned([]byte(signed), s.sessionKey)
	if err != nil {
		http.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}
	cookie := &http.Cookie{
		Name:     sessionCookie,
		Value:    base64.RawURLEncoding.EncodeToString(encrypted),
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookies && s.isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	}
	http.SetCookie(w, cookie)
}

// CreateSession generates a signed session cookie value for the given user and role.
func (s *Service) CreateSession(user, role string) string {
	if role == "" {
		role = "user"
	}
	sess := Session{User: user, Role: role, CSRFToken: randomToken(), CreatedAt: time.Now(), SessionID: randomToken()}
	data, err := json.Marshal(sess)
	if err != nil {
		return ""
	}
	signed := sign(data, s.sessionKey)
	encrypted, err := encryptSigned([]byte(signed), s.sessionKey)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(encrypted)
}

func (s *Service) Logout(w http.ResponseWriter, r *http.Request) {
	// Revoke only the caller's session. A global version bump would log out
	// every other user (including the admin), which any session holder could
	// abuse as a denial-of-service.
	if sess := s.GetSession(r); sess != nil && sess.SessionID != "" {
		now := time.Now()
		s.revokedMu.Lock()
		s.revoked[sess.SessionID] = now
		s.revokedMu.Unlock()
		s.persistMu.RLock()
		revokeFn := s.revokeFn
		s.persistMu.RUnlock()
		if revokeFn != nil {
			_ = revokeFn(sess.SessionID, now.Unix())
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookies && s.isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

// GetSession extracts and validates the session from the request cookie.
// Returns nil if no valid session exists.
func (s *Service) GetSession(r *http.Request) *Session {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	encrypted, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil {
		return nil
	}
	signed, err := decryptSigned(encrypted, s.sessionKey)
	if err != nil {
		return nil
	}
	data, err := unsign(string(signed), s.sessionKey)
	if err != nil {
		return nil
	}
	var sess Session
	if err := json.Unmarshal(data, &sess); err != nil {
		return nil
	}
	// Sessions without an ID predate per-session revocation and are rejected
	// so they cannot bypass it. The signing key is regenerated on restart, so
	// this only forces a re-login once after upgrading.
	if sess.SessionID == "" {
		return nil
	}
	if time.Since(sess.CreatedAt) >= sessionTTL {
		return nil
	}
	s.revokedMu.Lock()
	_, isRevoked := s.revoked[sess.SessionID]
	s.revokedMu.Unlock()
	if isRevoked {
		return nil
	}
	s.persistMu.RLock()
	isRevokedFn := s.isRevokedFn
	validateFn := s.validateFn
	s.persistMu.RUnlock()
	if isRevokedFn != nil {
		revoked, err := isRevokedFn(sess.SessionID)
		if err != nil || revoked {
			return nil
		}
	}
	if validateFn != nil && !validateFn(&sess) {
		return nil
	}
	return &sess
}

func (s *Service) Authenticate(w http.ResponseWriter, r *http.Request) bool {
	sess := s.GetSession(r)
	if sess == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

func sign(data []byte, key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	sig := mac.Sum(nil)
	return base64.RawURLEncoding.EncodeToString(data) + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func unsign(token string, key []byte) ([]byte, error) {
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid token")
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	expected := mac.Sum(nil)
	if !hmac.Equal(sig, expected) {
		return nil, fmt.Errorf("invalid signature")
	}
	return data, nil
}

// encryptSigned encrypts plaintext with AES-256-GCM using key.
// Returns salt(16) + nonce(12) + ciphertext||tag.
//
// The 16-byte prepended salt is a format artifact retained for wire compatibility.
// It is generated from crypto/rand but NOT used in key derivation — the key
// (generated via crypto/rand at server startup) is used directly, not derived
// from a password. Removing the salt would change the wire format and invalidate
// all existing session cookies. See decryptSigned for the corresponding skip.
func encryptSigned(plaintext, key []byte) ([]byte, error) {
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(salt)+len(nonce)+len(plaintext)+16)
	out = append(out, salt...)
	out = append(out, nonce...)
	return gcm.Seal(out, nonce, plaintext, nil), nil
}

// decryptSigned decrypts data produced by encryptSigned.
// Skips the first 16 bytes (unused KDF-format salt, kept for wire compatibility).
func decryptSigned(data, key []byte) ([]byte, error) {
	if len(data) < 28 {
		return nil, fmt.Errorf("too short")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonceSize := gcm.NonceSize()
	nonce := data[16 : 16+nonceSize]
	ciphertext := data[16+nonceSize:]
	return gcm.Open(nil, nonce, ciphertext, nil)
}

// randomToken generates a 32-byte crypto/rand token, base64-encoded.
func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("auth: crypto/rand.Read failed for random token: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// GenerateMFA creates a new TOTP secret (base32)
func GenerateMFA() string {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		panic("auth: crypto/rand.Read failed for MFA secret: " + err.Error())
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
}

// ValidatePasswordHash verifies a bcrypt hash from the users table. An empty
// hash never matches, so users created without a password cannot log in.
func ValidatePasswordHash(hash, password string) bool {
	if hash == "" || password == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// ValidateTOTP verifies a code and rejects replay of an already-used time
// step for the same identity. identity should be stable per user ("global"
// for the shared MFA secret).
func (s *Service) ValidateTOTP(identity, secret, code string) bool {
	step, ok := validateTOTPStep(secret, code)
	if !ok {
		return false
	}
	s.totpMu.Lock()
	defer s.totpMu.Unlock()
	if last, used := s.totpUsed[identity]; used && step <= last {
		return false
	}
	s.totpUsed[identity] = step
	return true
}

// ValidateTOTP verifies a TOTP code against a secret (stateless).
// Prefer Service.ValidateTOTP for login flows, which also blocks replay.
func ValidateTOTP(secret string, code string) bool {
	_, ok := validateTOTPStep(secret, code)
	return ok
}

// validateTOTPStep returns the time step that matched the code.
func validateTOTPStep(secret string, code string) (int64, bool) {
	if len(code) != 6 {
		return 0, false
	}
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secret))
	if err != nil {
		return 0, false
	}
	// check current and adjacent time steps (30s window, ±1 step)
	now := time.Now().Unix()
	expectedCode := []byte(code)
	for _, step := range []int64{now / 30, now/30 - 1, now/30 + 1} {
		generated := totpAt(key, step)
		if subtle.ConstantTimeCompare([]byte(generated), expectedCode) == 1 {
			return step, true
		}
	}
	return 0, false
}

func totpAt(key []byte, step int64) string {
	mac := hmac.New(sha1.New, key)
	binary.Write(mac, binary.BigEndian, step)
	hash := mac.Sum(nil)
	offset := hash[len(hash)-1] & 0xf
	binary := int32(hash[offset]&0x7f)<<24 | int32(hash[offset+1])<<16 | int32(hash[offset+2])<<8 | int32(hash[offset+3])
	return fmt.Sprintf("%06d", binary%1000000)
}

// TOTPURI generates an otpauth:// URI for QR code setup
func TOTPURI(secret, label, issuer string) string {
	p := url.Values{}
	p.Set("secret", secret)
	p.Set("issuer", issuer)
	p.Set("algorithm", "SHA1")
	p.Set("digits", "6")
	p.Set("period", "30")
	return fmt.Sprintf("otpauth://totp/%s:%s?%s", url.PathEscape(issuer), url.PathEscape(label), p.Encode())
}
