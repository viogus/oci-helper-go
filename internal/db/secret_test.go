package db

import (
	"strings"
	"testing"
)

func testKey() []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(i + 1)
	}
	return k
}

func TestSecretEncryptionRoundTrip(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	// Without a key, values pass through unchanged.
	if enc, err := store.encryptSecret("plain"); err != nil || enc != "plain" {
		t.Fatalf("no-key encrypt = (%q, %v), want (plain, nil)", enc, err)
	}

	store.SetSecretKey(testKey())

	enc, err := store.encryptSecret("S3cret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if enc == "S3cret" || !strings.HasPrefix(enc, "enc1:") {
		t.Fatalf("value not encrypted: %q", enc)
	}
	if got := store.decryptSecret(enc); got != "S3cret" {
		t.Fatalf("round trip = %q, want S3cret", got)
	}

	// Legacy plaintext (no tag) is returned verbatim.
	if got := store.decryptSecret("legacyplain"); got != "legacyplain" {
		t.Fatalf("legacy decrypt = %q, want legacyplain", got)
	}

	// A different key cannot decrypt; the raw value is returned (no panic).
	other := testKey()
	other[0] ^= 0xff
	store.SetSecretKey(other)
	if got := store.decryptSecret(enc); got != enc {
		t.Fatalf("wrong-key decrypt = %q, want raw ciphertext", got)
	}
}

func TestCreateTaskPasswordEncryptedAtRest(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	store.SetSecretKey(testKey())

	ten := &Tenant{Name: "t", Region: "r", UserOCID: "u", TenancyOCID: "ten", Fingerprint: "fp"}
	if err := store.CreateTenant(ten); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	list, _ := store.ListTenants()
	if len(list) == 0 {
		t.Fatal("no tenant after create")
	}

	task := &CreateTask{TenantID: list[0].ID, RootPassword: "RootPw123", IntervalSeconds: 60, CreateNumbers: 1}
	if err := store.CreateCreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	got, err := store.GetCreateTask(task.ID)
	if err != nil || got == nil {
		t.Fatalf("get task: %v", err)
	}
	if got.RootPassword != "RootPw123" {
		t.Fatalf("decrypted password = %q, want RootPw123", got.RootPassword)
	}

	var raw string
	if err := store.DB().QueryRow(`SELECT root_password FROM create_tasks WHERE id=?`, task.ID).Scan(&raw); err != nil {
		t.Fatalf("raw select: %v", err)
	}
	if raw == "RootPw123" || !strings.HasPrefix(raw, "enc1:") {
		t.Fatalf("password stored unencrypted: %q", raw)
	}
}

func TestCfCfgEncryptedAtRestAndLegacyPlaintext(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	// Seed a legacy plaintext row before installing the secret key.
	if err := store.CreateCfCfg(&CfCfg{Name: "legacy", Token: "plain-tok", APIKey: "plain-key", ZoneID: "z1", Enabled: true}); err != nil {
		t.Fatalf("create legacy cfg: %v", err)
	}

	store.SetSecretKey(testKey())

	if err := store.CreateCfCfg(&CfCfg{Name: "enc", Token: "secret-tok", APIKey: "secret-key", ZoneID: "z2", Enabled: true}); err != nil {
		t.Fatalf("create enc cfg: %v", err)
	}

	var rawTok, rawKey string
	if err := store.DB().QueryRow(`SELECT token, api_key FROM cf_configs WHERE name='enc'`).Scan(&rawTok, &rawKey); err != nil {
		t.Fatalf("raw select: %v", err)
	}
	if !strings.HasPrefix(rawTok, "enc1:") || !strings.HasPrefix(rawKey, "enc1:") {
		t.Fatalf("cf_configs secrets stored unencrypted: token=%q api_key=%q", rawTok, rawKey)
	}

	list, err := store.ListCfCfgs()
	if err != nil || len(list) != 2 {
		t.Fatalf("list cfgs: err=%v len=%d", err, len(list))
	}
	gotByName := map[string]CfCfg{}
	for _, c := range list {
		gotByName[c.Name] = c
	}
	if gotByName["legacy"].Token != "plain-tok" || gotByName["legacy"].APIKey != "plain-key" {
		t.Fatalf("legacy cfg mismatch: %+v", gotByName["legacy"])
	}
	if gotByName["enc"].Token != "secret-tok" || gotByName["enc"].APIKey != "secret-key" {
		t.Fatalf("enc cfg decrypt mismatch: %+v", gotByName["enc"])
	}
	gotOne, err := store.GetCfCfg(gotByName["enc"].ID)
	if err != nil || gotOne == nil || gotOne.Token != "secret-tok" || gotOne.APIKey != "secret-key" {
		t.Fatalf("GetCfCfg decrypt mismatch: err=%v got=%+v", err, gotOne)
	}
}

func TestDeleteTenantCascadeCleansAllTenantRows(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	if err := store.CreateTenant(&Tenant{Name: "t1", Region: "r", UserOCID: "u", TenancyOCID: "ten", Fingerprint: "fp"}); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	tenants, _ := store.ListTenants()
	tid := tenants[0].ID

	instID := "1:ocid1.inst.t1"
	if err := store.UpsertInstance(&Instance{ID: instID, TenantID: tid, OCID: "ocid1.inst.t1", Name: "vm"}); err != nil {
		t.Fatalf("upsert instance: %v", err)
	}
	if err := store.CreateInstanceDNSBinding(&InstanceDNSBinding{InstanceID: instID, TenantID: tid, Name: "vm.example.com", ZoneID: "z1", TTL: 120, Enabled: true}); err != nil {
		t.Fatalf("create binding: %v", err)
	}
	if err := store.CreateCreateTask(&CreateTask{TenantID: tid, IntervalSeconds: 60, CreateNumbers: 1}); err != nil {
		t.Fatalf("create recurring task: %v", err)
	}
	if err := store.CreateTask(&Task{TenantID: tid, Type: "sync", Status: "pending", Payload: "{}"}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := store.CreateIpData(&IpData{TenantID: tid, CIDR: "10.0.0.0/24", Label: "pool", Type: "pool"}); err != nil {
		t.Fatalf("create ip_data: %v", err)
	}
	if err := store.CreateSSHKey(&SSHKey{TenantID: tid, Name: "k1", PublicKey: "ssh-ed25519 AAA"}); err != nil {
		t.Fatalf("create ssh_key: %v", err)
	}
	if err := store.CreateInstancePlan(&InstancePlan{TenantID: tid, Name: "p1", Shape: "s"}); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	if err := store.CreateStockAlert(&StockAlert{TenantID: tid, Region: "r", Shape: "s", Enabled: true}); err != nil {
		t.Fatalf("create stock alert: %v", err)
	}
	// Audit log must survive tenant deletion.
	if err := store.AddAudit(&AuditLog{TenantID: tid, Action: "tenant:create", Detail: "t1"}); err != nil {
		t.Fatalf("add audit: %v", err)
	}

	if err := store.DeleteTenantCascade(tid); err != nil {
		t.Fatalf("DeleteTenantCascade: %v", err)
	}

	for _, tbl := range []string{
		"instance_dns_bindings",
		"instances",
		"create_tasks",
		"tasks",
		"ip_data",
		"ssh_keys",
		"instance_plans",
		"stock_alerts",
	} {
		var n int
		if err := store.DB().QueryRow(`SELECT COUNT(*) FROM `+tbl+` WHERE tenant_id=?`, tid).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if n != 0 {
			t.Fatalf("%s still has %d rows after DeleteTenantCascade", tbl, n)
		}
	}
	var auditCount int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE tenant_id=?`, tid).Scan(&auditCount); err != nil {
		t.Fatalf("count audit_logs: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("audit_logs count = %d, want 1 (kept as trail)", auditCount)
	}
}
