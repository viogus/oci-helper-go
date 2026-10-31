package auth

import (
	"encoding/base32"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func totpCodeForNow(t *testing.T, secret string) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secret))
	if err != nil {
		t.Fatalf("decode secret: %v", err)
	}
	return totpAt(key, time.Now().Unix()/30)
}

func TestValidateTOTPRejectsReplay(t *testing.T) {
	svc := New("admin", "pw", "", false, false, nil)
	defer svc.Close()

	secret := GenerateMFA()
	code := totpCodeForNow(t, secret)

	if !svc.ValidateTOTP("user:alice", secret, code) {
		t.Fatal("first use of a valid code was rejected")
	}
	if svc.ValidateTOTP("user:alice", secret, code) {
		t.Fatal("replayed code was accepted for the same identity")
	}
	// A different identity may still use the same code (shared global secret
	// is keyed as its own identity, user MFA as user:<name>).
	if !svc.ValidateTOTP("user:bob", secret, code) {
		t.Fatal("same code rejected for a different identity")
	}
}

func TestValidatePasswordHash(t *testing.T) {
	hashBytes, err := bcrypt.GenerateFromPassword([]byte("correct"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	hash := string(hashBytes)
	if !ValidatePasswordHash(hash, "correct") {
		t.Fatal("valid password rejected")
	}
	if ValidatePasswordHash(hash, "wrong") {
		t.Fatal("wrong password accepted")
	}
	if ValidatePasswordHash("", "anything") {
		t.Fatal("empty hash accepted")
	}
}
