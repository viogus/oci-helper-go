package db

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"strings"
)

// secretPrefix tags values encrypted by encryptSecret. Legacy plaintext rows
// (written before at-rest encryption existed) have no prefix and are returned
// verbatim by decryptSecret, so upgrades are seamless.
const secretPrefix = "enc1:"

// SetSecretKey installs the AES-256 key used to encrypt sensitive columns at
// rest. A wrong-length key is ignored; without a key, encryption stays disabled
// (tests and deployments without a key keep storing plaintext).
func (s *Store) SetSecretKey(key []byte) {
	if len(key) != 32 {
		return
	}
	if s.secret == nil {
		s.secret = &secretState{}
	}
	s.secret.mu.Lock()
	s.secret.key = append([]byte(nil), key...)
	s.secret.mu.Unlock()
}

// secretKeyCopy returns a defensive copy so cipher setup cannot race with a
// restore/rotation calling SetSecretKey.
func (s *Store) secretKeyCopy() []byte {
	if s == nil || s.secret == nil {
		return nil
	}
	s.secret.mu.RLock()
	defer s.secret.mu.RUnlock()
	if len(s.secret.key) == 0 {
		return nil
	}
	return append([]byte(nil), s.secret.key...)
}

// HasEncryptedPrefix reports whether stored still carries the enc1: prefix
// (indicating it has not been decrypted).
func HasEncryptedPrefix(v string) bool {
	return strings.HasPrefix(v, secretPrefix)
}

// encryptSecret encrypts plain with AES-256-GCM, returning a tagged base64
// string. Empty input and a missing key pass through unchanged. Refuses to
// double-encrypt values that already carry secretPrefix.
func (s *Store) encryptSecret(plain string) (string, error) {
	key := s.secretKeyCopy()
	if plain == "" || len(key) == 0 {
		return plain, nil
	}
	if strings.HasPrefix(plain, secretPrefix) {
		return "", fmt.Errorf("refusing to double-encrypt already encrypted secret")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("secret cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("secret gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("secret nonce: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return secretPrefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// IsSensitiveConfigKey reports whether a config table entry contains a secret
// that should be encrypted at rest. ssh_key_encryption_key is intentionally
// excluded because it is the key-encryption key itself.
func IsSensitiveConfigKey(key string) bool {
	switch key {
	case "telegram_token",
		"telegram_webhook_secret",
		"cloudflare_token",
		"siliconflow_key",
		"google_client_secret",
		"dingtalk_webhook",
		"mfa_secret":
		return true
	}
	return strings.HasPrefix(key, "tenant_ndtalk_") || strings.HasPrefix(key, "tenant_proxy_")
}

func (s *Store) encryptConfigValue(key, value string) (string, error) {
	if !IsSensitiveConfigKey(key) {
		return value, nil
	}
	return s.encryptSecret(value)
}

func (s *Store) decryptConfigValue(key, stored string) string {
	if !IsSensitiveConfigKey(key) {
		return stored
	}
	return s.decryptSecret(stored)
}

// decryptSecret reverses encryptSecret. Values without the tag, or that fail
// to decrypt, are returned unchanged so legacy plaintext remains readable.
func (s *Store) decryptSecret(stored string) string {
	key := s.secretKeyCopy()
	if stored == "" || len(key) == 0 || !strings.HasPrefix(stored, secretPrefix) {
		return stored
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(stored, secretPrefix))
	if err != nil {
		log.Printf("[db] warning: decryptSecret base64 decode failed: %v", err)
		return stored
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		log.Printf("[db] warning: decryptSecret cipher init failed: %v", err)
		return stored
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		log.Printf("[db] warning: decryptSecret gcm init failed: %v", err)
		return stored
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		log.Printf("[db] warning: decryptSecret ciphertext too short")
		return stored
	}
	plain, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		log.Printf("[db] warning: decryptSecret open failed (wrong key or corrupt ciphertext)")
		return stored
	}
	return string(plain)
}
