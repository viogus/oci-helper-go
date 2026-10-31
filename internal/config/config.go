// Package config loads the application configuration from environment variables.
package config

import (
	"crypto/rand"
	"encoding/base64"
	"log"
	"os"
	"path/filepath"
	"strings"
)

type Config struct {
	Port             string
	Username         string
	Password         string
	MFA              bool
	MFASecret        string
	GoogleOAuth      GoogleOAuthConfig
	DBPath           string
	KeysDir          string
	LogLevel         string
	LogFile          string
	SecureCookies    bool
	DebugPort        string
	SSHEncryptionKey string // base64-encoded 32-byte AES-256 key from OCI_SSH_KEY_ENCRYPTION_KEY
	SessionKey       []byte // 32-byte session encryption key from OCI_SESSION_KEY (optional)
	// TrustedProxies is a list of CIDRs/IPs (OCI_TRUSTED_PROXIES, comma
	// separated) whose X-Forwarded-For / X-Real-IP headers are trusted for
	// client-IP extraction. Empty means the built-in default (loopback and
	// private ranges only).
	TrustedProxies []string
}

type GoogleOAuthConfig struct {
	Enabled      bool
	ClientID     string
	ClientSecret string
	RedirectURL  string
}

func Load() *Config {
	c := &Config{
		Port:     envOr("PORT", "8818"),
		Username: envOr("OCI_USERNAME", "admin"),
		Password: envOr("OCI_PASSWORD", ""),
		DBPath:   envOr("OCI_DB_PATH", "/app/oci-helper/oci-helper.db"),
		KeysDir:  envOr("OCI_KEYS_DIR", "/app/oci-helper/keys"),
		LogLevel: envOr("OCI_LOG_LEVEL", "info"),
		LogFile:  envOr("OCI_LOG_FILE", "/app/oci-helper/oci-helper.log"),
		// Secure cookies by default: the flag only takes effect behind TLS /
		// trusted HTTPS proxy (auth.go checks r.TLS / X-Forwarded-Proto), so
		// plain-HTTP deployments are unaffected while HTTPS deployments get
		// the Secure attribute automatically.
		SecureCookies: envOr("OCI_SECURE_COOKIES", "true") != "false",
		DebugPort:     envOr("OCI_DEBUG_PORT", ""),
	}

	if c.Password == "" {
		pwFile := filepath.Join(filepath.Dir(c.DBPath), ".admin_password")
		pw := ""
		// Reuse a previously generated password so restarts do not silently
		// invalidate the operator's saved credentials. The file lives next to
		// the DB (usually a persistent volume).
		if data, err := os.ReadFile(pwFile); err == nil {
			pw = strings.TrimSpace(string(data))
		}
		if pw != "" {
			c.Password = pw
			log.Printf("[oci-helper] OCI_PASSWORD not set; using password from %s", pwFile)
		} else {
			pw = randStr(16)
			c.Password = pw
			// Write full password to a file with restricted permissions for admin retrieval.
			// Only log the first 4 characters — never the full password.
			pwDir := filepath.Dir(pwFile)
			if err := os.MkdirAll(pwDir, 0700); err != nil {
				log.Printf("warn: cannot create data dir %s: %v", pwDir, err)
			}
			if err := os.WriteFile(pwFile, []byte(pw+"\n"), 0600); err != nil {
				log.Printf("warn: cannot write admin password file: %v", err)
			} else {
				log.Printf("[oci-helper] OCI_PASSWORD not set; generated password written to %s (first 4 chars: %s...)", pwFile, pw[:4])
			}
		}
	}

	if v := os.Getenv("OCI_MFA"); strings.ToLower(v) == "true" {
		c.MFA = true
		c.MFASecret = os.Getenv("OCI_MFA_SECRET")
	}

	if v := os.Getenv("OCI_SSH_KEY_ENCRYPTION_KEY"); v != "" {
		c.SSHEncryptionKey = v
	}

	if v := os.Getenv("OCI_SESSION_KEY"); v != "" {
		if decoded, err := base64.StdEncoding.DecodeString(v); err == nil && len(decoded) == 32 {
			c.SessionKey = decoded
		} else {
			log.Printf("warn: OCI_SESSION_KEY invalid (need 32 base64-decoded bytes); using random per-process key")
		}
	}

	if v := os.Getenv("OCI_TRUSTED_PROXIES"); v != "" {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				c.TrustedProxies = append(c.TrustedProxies, p)
			}
		}
	}

	if v := os.Getenv("GOOGLE_CLIENT_ID"); v != "" {
		c.GoogleOAuth = GoogleOAuthConfig{
			Enabled:      true,
			ClientID:     v,
			ClientSecret: os.Getenv("GOOGLE_CLIENT_SECRET"),
			RedirectURL:  os.Getenv("GOOGLE_REDIRECT_URL"),
		}
	}

	return c
}

func envOr(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}

func randStr(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		log.Fatal("config: crypto/rand.Read failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
