package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGeneratedPasswordPersistsAcrossLoads guards the restart regression:
// without OCI_PASSWORD the generated password must be reused from the file
// next to the DB instead of being regenerated on every start.
func TestGeneratedPasswordPersistsAcrossLoads(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OCI_DB_PATH", filepath.Join(dir, "oci.db"))
	t.Setenv("OCI_PASSWORD", "")

	first := Load()
	if first.Password == "" {
		t.Fatal("generated password is empty")
	}

	pwFile := filepath.Join(dir, ".admin_password")
	data, err := os.ReadFile(pwFile)
	if err != nil {
		t.Fatalf("read password file: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != first.Password {
		t.Fatalf("password file = %q, want %q", got, first.Password)
	}
	if info, err := os.Stat(pwFile); err == nil && info.Mode().Perm() != 0600 {
		t.Fatalf("password file mode = %o, want 0600", info.Mode().Perm())
	}

	second := Load()
	if second.Password != first.Password {
		t.Fatalf("password changed across loads: %q -> %q", first.Password, second.Password)
	}
}

// TestExplicitPasswordWinsOverFile ensures OCI_PASSWORD is still authoritative.
func TestExplicitPasswordWinsOverFile(t *testing.T) {
	dir := t.TempDir()
	pwFile := filepath.Join(dir, ".admin_password")
	if err := os.WriteFile(pwFile, []byte("from-file\n"), 0600); err != nil {
		t.Fatalf("seed password file: %v", err)
	}
	t.Setenv("OCI_DB_PATH", filepath.Join(dir, "oci.db"))
	t.Setenv("OCI_PASSWORD", "explicit")

	c := Load()
	if c.Password != "explicit" {
		t.Fatalf("password = %q, want explicit", c.Password)
	}
}
