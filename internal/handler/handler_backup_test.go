package handler

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/viogus/oci-helper-go/internal/db"
)

func TestBackupRestoreIncludesAllTables(t *testing.T) {
	_, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	tid := seedTenant(t, store)
	_ = store.CreateUser(&db.User{Username: "admin", PasswordHash: "hash", Role: "admin", Email: "a@b.c"})
	_ = store.CreateCfCfg(&db.CfCfg{Name: "cf1", Token: "tok", ZoneID: "zone"})
	_ = store.CreateIpData(&db.IpData{TenantID: tid, CIDR: "1.2.3.4/32", Label: "x", Type: "pool", Enabled: true})
	_ = store.CreateSSHKey(&db.SSHKey{Name: "k", PublicKey: "pub", Fingerprint: "fp"})
	_ = store.CreateInstancePlan(&db.InstancePlan{Name: "p", TenantID: tid, Shape: "s", BootVolumeSizeGB: 50, OCPUs: 1, MemoryGB: 1})
	_ = store.CreateStockAlert(&db.StockAlert{TenantID: tid, Region: "us", Shape: "s"})
	_ = store.CreateTask(&db.Task{TenantID: tid, Type: "batch_start", Status: "completed", Payload: "{}"})

	resp := authedReq(t, ts, http.MethodPost, "/api/backup", `{"password":"secret"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("backup: %d, want 200", resp.StatusCode)
	}
	m := jsonMap(t, resp)
	data, _ := m["data"].(string)
	if data == "" {
		t.Fatal("backup data empty")
	}

	resp = authedReq(t, ts, http.MethodPost, "/api/restore", `{"password":"secret","data":"`+data+`"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("restore: %d, want 200", resp.StatusCode)
	}

	users, _ := store.ListUsers()
	if len(users) != 1 {
		t.Fatalf("expected 1 user after restore, got %d", len(users))
	}
	cfgs, _ := store.ListCfCfgs()
	if len(cfgs) != 1 {
		t.Fatalf("expected 1 cf config after restore, got %d", len(cfgs))
	}
	ipData, _ := store.ListIpData(0, "")
	if len(ipData) != 1 {
		t.Fatalf("expected 1 ip data after restore, got %d", len(ipData))
	}
	plans, _ := store.ListInstancePlans(0)
	if len(plans) != 1 {
		t.Fatalf("expected 1 plan after restore, got %d", len(plans))
	}
	tasks, _ := store.ListTasks()
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task after restore, got %d", len(tasks))
	}
}

func TestBackupRestorePreservesIDsAndDecryptsSecrets(t *testing.T) {
	srv, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	tid := seedTenant(t, store)
	cfg1 := &db.CfCfg{Name: "cf-one", Token: "tok-1", APIKey: "key-1", ZoneID: "z1", Enabled: true}
	cfg2 := &db.CfCfg{Name: "cf-two", Token: "tok-2", APIKey: "key-2", ZoneID: "z2", Enabled: true}
	if err := store.CreateCfCfg(cfg1); err != nil {
		t.Fatalf("create cfg1: %v", err)
	}
	if err := store.CreateCfCfg(cfg2); err != nil {
		t.Fatalf("create cfg2: %v", err)
	}
	if err := store.CreateCreateTask(&db.CreateTask{
		TenantID: tid, Region: "us-ashburn-1", OCPUs: 1, MemoryGB: 1, Disk: 50,
		Architecture: "AMD", IntervalSeconds: 60, CreateNumbers: 1,
		OperationSystem: "Ubuntu", RootPassword: "secret-root-password",
	}); err != nil {
		t.Fatalf("create recurring task: %v", err)
	}
	encKey, err := srv.getSSHEncryptionKey()
	if err != nil {
		t.Fatalf("ssh enc key: %v", err)
	}
	encPriv, err := encryptSSHPrivateKey(encKey, []byte("PRIVATE-KEY-CONTENT"))
	if err != nil {
		t.Fatalf("encrypt priv: %v", err)
	}
	if err := store.CreateSSHKey(&db.SSHKey{
		Name: "k-priv", PublicKey: "ssh-ed25519 AAA", PrivateKey: encPriv, Fingerprint: "fp",
	}); err != nil {
		t.Fatalf("create ssh key: %v", err)
	}
	parentTask := &db.Task{TenantID: tid, Type: "batch_create_multi", Status: "running", Payload: "{}"}
	if err := store.CreateTask(parentTask); err != nil {
		t.Fatalf("create parent task: %v", err)
	}
	childTask := &db.Task{TenantID: tid, ParentTaskID: parentTask.ID, Type: "batch_create", Status: "pending", Payload: "{}"}
	if err := store.CreateTask(childTask); err != nil {
		t.Fatalf("create child task: %v", err)
	}

	resp := authedReq(t, ts, http.MethodPost, "/api/backup", `{"password":"secret"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("backup: %d, want 200", resp.StatusCode)
	}
	data, _ := jsonMap(t, resp)["data"].(string)

	// Mint a session BEFORE restore; it must be invalidated immediately afterward.
	preRestoreCookie := srv.auth.CreateSession("admin", "admin")
	preCheck := authedReqNoLogin(t, ts, http.MethodGet, "/api/config", "", preRestoreCookie)
	preCheck.Body.Close()
	if preCheck.StatusCode != http.StatusOK {
		t.Fatalf("pre-restore session check: %d, want 200", preCheck.StatusCode)
	}

	resp = authedReq(t, ts, http.MethodPost, "/api/restore", `{"password":"secret","data":"`+data+`"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("restore: %d, want 200", resp.StatusCode)
	}

	postCheck := authedReqNoLogin(t, ts, http.MethodGet, "/api/config", "", preRestoreCookie)
	postCheck.Body.Close()
	if postCheck.StatusCode != http.StatusUnauthorized {
		t.Fatalf("pre-restore session after restore: %d, want 401", postCheck.StatusCode)
	}

	// Verify cf_configs IDs and decrypted secrets survived restore.
	got1, err := store.GetCfCfg(cfg1.ID)
	if err != nil || got1 == nil || got1.Token != "tok-1" || got1.APIKey != "key-1" {
		t.Fatalf("cf1 mismatch after restore: err=%v got=%+v", err, got1)
	}
	got2, err := store.GetCfCfg(cfg2.ID)
	if err != nil || got2 == nil || got2.Token != "tok-2" || got2.APIKey != "key-2" {
		t.Fatalf("cf2 mismatch after restore: err=%v got=%+v", err, got2)
	}

	// Verify recurring create task password decrypts cleanly.
	ctasks, err := store.ListCreateTasks(0)
	if err != nil || len(ctasks) != 1 || ctasks[0].RootPassword != "secret-root-password" {
		t.Fatalf("create_tasks mismatch after restore: err=%v list=%+v", err, ctasks)
	}

	// Verify SSH private key survived restore and decrypts cleanly.
	skeys, err := store.ListSSHKeysWithPrivate()
	if err != nil || len(skeys) != 1 {
		t.Fatalf("ssh_keys mismatch after restore: err=%v len=%d", err, len(skeys))
	}
	gotKey, _ := srv.getSSHEncryptionKey()
	decPriv, err := decryptSSHPrivateKey(gotKey, skeys[0].PrivateKey)
	if err != nil || string(decPriv) != "PRIVATE-KEY-CONTENT" {
		t.Fatalf("ssh private key mismatch after restore: err=%v got=%q", err, decPriv)
	}

	// Verify parent_task_id link survived restore.
	gotChild, err := store.GetTaskByID(childTask.ID)
	if err != nil || gotChild == nil || gotChild.ParentTaskID != parentTask.ID {
		t.Fatalf("task ID/parent mismatch after restore: err=%v got=%+v wantParent=%d", err, gotChild, parentTask.ID)
	}
}

func TestBackupRestoreEnvKeyOverrideUpdatesDBKey(t *testing.T) {
	srv, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	// Seed a secret under the server's initial DB key.
	_ = store.CreateCfCfg(&db.CfCfg{Name: "cf-env", Token: "env-tok-123", ZoneID: "z1", Enabled: true})
	resp := authedReq(t, ts, http.MethodPost, "/api/backup", `{"password":"secret"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("backup: %d, want 200", resp.StatusCode)
	}
	data, _ := jsonMap(t, resp)["data"].(string)

	// Override with a fresh env key before restoring.
	envKey := make([]byte, 32)
	if _, err := rand.Read(envKey); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	envKeyB64 := base64.StdEncoding.EncodeToString(envKey)
	srv.cfg.SSHEncryptionKey = envKeyB64

	resp = authedReq(t, ts, http.MethodPost, "/api/restore", `{"password":"secret","data":"`+data+`"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("restore: %d, want 200", resp.StatusCode)
	}

	// DB config must now match envKey so removing the env var stays decryptable.
	storedKey, err := store.GetConfig("ssh_key_encryption_key")
	if err != nil || storedKey != envKeyB64 {
		t.Fatalf("DB ssh_key_encryption_key = %q (err=%v), want env key %q", storedKey, err, envKeyB64)
	}
	srv.cfg.SSHEncryptionKey = ""
	srv.resetSSHEncryptionKey()
	reloaded, err := srv.getSSHEncryptionKey()
	if err != nil {
		t.Fatalf("reload key from DB: %v", err)
	}
	store.SetSecretKey(reloaded)
	cfgs, err := store.ListCfCfgs()
	if err != nil || len(cfgs) != 1 || cfgs[0].Token != "env-tok-123" {
		t.Fatalf("cf secret undecryptable after removing env override: err=%v cfgs=%+v", err, cfgs)
	}
}

func TestBackupAbortsOnUndecryptableSecretOrSSHKey(t *testing.T) {
	srv, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	// 1. Corrupt encrypted config value.
	rawDB := store.DB()
	if _, err := rawDB.Exec(`INSERT INTO config (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, "cloudflare_token", "enc1:corrupt!!!"); err != nil {
		t.Fatalf("insert corrupt config: %v", err)
	}
	resp := authedReq(t, ts, http.MethodPost, "/api/backup", `{"password":"secret"}`)
	m := jsonMap(t, resp)
	if _, hasErr := m["error"]; !hasErr {
		t.Fatalf("expected backup to abort on undecryptable config secret, got %v", m)
	}

	// Clear corrupt config, then seed corrupt SSH private key.
	_, _ = rawDB.Exec(`DELETE FROM config WHERE key='cloudflare_token'`)
	_ = store.CreateSSHKey(&db.SSHKey{Name: "bad", PublicKey: "pub", PrivateKey: "not-valid-cipher", Fingerprint: "fp"})
	_ = srv
	resp = authedReq(t, ts, http.MethodPost, "/api/backup", `{"password":"secret"}`)
	m = jsonMap(t, resp)
	if _, hasErr := m["error"]; !hasErr {
		t.Fatalf("expected backup to abort on undecryptable ssh key, got %v", m)
	}
}

func TestRestoreLegacyV1BadSSHKeyErrors(t *testing.T) {
	srv, store, _, cleanup := setupTestServer(t)
	defer cleanup()

	tid := seedTenant(t, store)
	keyB := make([]byte, 32)
	_, _ = rand.Read(keyB)
	envKey := make([]byte, 32)
	_, _ = rand.Read(envKey)
	srv.cfg.SSHEncryptionKey = base64.StdEncoding.EncodeToString(envKey)

	payload := backupData{
		Version: 0, // legacy v1
		Tenants: []dbTenant{{ID: tid, Name: "keep-me", Region: "us-ashburn-1"}},
		Config:  []dbConfig{{Key: "ssh_key_encryption_key", Value: base64.StdEncoding.EncodeToString(keyB)}},
		SSHKeys: []db.SSHKey{{Name: "k", PublicKey: "pub", PrivateKey: "corrupt-ciphertext", Fingerprint: "fp", TenantID: tid}},
	}
	plain, _ := json.Marshal(payload)
	enc, err := encrypt(plain, "pw")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if _, _, err := srv.restoreData("pw", base64.RawURLEncoding.EncodeToString(enc)); err == nil {
		t.Fatal("expected legacy v1 restore with mismatched key & corrupt SSH key to error")
	}
	// Existing tenant must still exist (transaction rolled back cleanly).
	tenants, err := store.ListTenants()
	if err != nil || len(tenants) != 1 {
		t.Fatalf("expected existing tenant preserved after rollback, err=%v len=%d", err, len(tenants))
	}
}

func TestRestoreDuplicateSSHKeyConfigRewritten(t *testing.T) {
	srv, store, _, cleanup := setupTestServer(t)
	defer cleanup()

	staleKey := make([]byte, 32)
	_, _ = rand.Read(staleKey)
	envKey := make([]byte, 32)
	_, _ = rand.Read(envKey)
	envKeyB64 := base64.StdEncoding.EncodeToString(envKey)
	staleKeyB64 := base64.StdEncoding.EncodeToString(staleKey)
	srv.cfg.SSHEncryptionKey = envKeyB64

	payload := backupData{
		Version: 2,
		Config: []dbConfig{
			{Key: "ssh_key_encryption_key", Value: staleKeyB64},
			{Key: "ssh_key_encryption_key", Value: staleKeyB64},
			{Key: "mfa_enabled", Value: "true"},
			{Key: "mfa_enabled", Value: "true"},
		},
		CfCfgs: []db.CfCfg{{Name: "cf-dup", Token: "tok-dup", ZoneID: "z1", Enabled: true}},
	}
	plain, _ := json.Marshal(payload)
	enc, err := encrypt(plain, "pw")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if _, _, err := srv.restoreData("pw", base64.RawURLEncoding.EncodeToString(enc)); err != nil {
		t.Fatalf("restore: %v", err)
	}
	gotKey, err := store.GetConfig("ssh_key_encryption_key")
	if err != nil || gotKey != envKeyB64 {
		t.Fatalf("duplicate ssh_key_encryption_key bypassed sync: got %q (err=%v), want %q", gotKey, err, envKeyB64)
	}
	gotMFA, _ := store.GetConfig("mfa_enabled")
	if gotMFA != "false" {
		t.Fatalf("duplicate mfa_enabled without secret = %q, want false", gotMFA)
	}
	srv.cfg.SSHEncryptionKey = ""
	srv.resetSSHEncryptionKey()
	reloaded, err := srv.getSSHEncryptionKey()
	if err != nil {
		t.Fatalf("reload key: %v", err)
	}
	store.SetSecretKey(reloaded)
	cfgs, err := store.ListCfCfgs()
	if err != nil || len(cfgs) != 1 || cfgs[0].Token != "tok-dup" {
		t.Fatalf("secret failed to decrypt after duplicate-key restore: err=%v cfgs=%+v", err, cfgs)
	}
}
