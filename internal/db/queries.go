package db

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func nullableTenantID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func escapeLike(s string) string {
	b := make([]byte, 0, len(s)+8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '%' || c == '_' || c == '\\' {
			b = append(b, '\\')
		}
		b = append(b, c)
	}
	return string(b)
}

// Tenant

func (s *Store) CreateTenant(t *Tenant) error {
	res, err := s.db.ExecContext(s.qctx(),
		`INSERT INTO tenants (name, user_ocid, tenancy_ocid, region, fingerprint, key_file)
		 VALUES (?,?,?,?,?,?)`,
		t.Name, t.UserOCID, t.TenancyOCID, t.Region, t.Fingerprint, t.KeyFile)
	if err != nil {
		return err
	}
	if id, err := res.LastInsertId(); err == nil {
		t.ID = id
	}
	return nil
}

func (s *Store) ListTenants() ([]Tenant, error) {
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, name, user_ocid, tenancy_ocid, region, fingerprint, key_file, status, coalesce(account_status,''), coalesce(home_region,''), coalesce(subscribed,''), created_at, updated_at FROM tenants ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Tenant
	for rows.Next() {
		var t Tenant
		if err := rows.Scan(&t.ID, &t.Name, &t.UserOCID, &t.TenancyOCID, &t.Region, &t.Fingerprint, &t.KeyFile, &t.Status, &t.AccountStatus, &t.HomeRegion, &t.Subscribed, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		list = append(list, t)
	}
	return list, rows.Err()
}

func (s *Store) GetTenant(id int64) (*Tenant, error) {
	var t Tenant
	err := s.db.QueryRowContext(s.qctx(), `SELECT id, name, user_ocid, tenancy_ocid, region, fingerprint, key_file, status, coalesce(account_status,''), coalesce(home_region,''), coalesce(subscribed,''), created_at, updated_at FROM tenants WHERE id=?`, id).
		Scan(&t.ID, &t.Name, &t.UserOCID, &t.TenancyOCID, &t.Region, &t.Fingerprint, &t.KeyFile, &t.Status, &t.AccountStatus, &t.HomeRegion, &t.Subscribed, &t.CreatedAt, &t.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &t, err
}

func (s *Store) DeleteTenant(id int64) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM tenants WHERE id=?`, id)
	return err
}

// UpdateTenantBasic updates the operator-editable tenant fields.
func (s *Store) UpdateTenantBasic(id int64, name, region string) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE tenants SET name=?, region=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, name, region, id)
	return err
}

func (s *Store) DeleteTenantCascade(id int64) error {
	tx, err := s.BeginTx()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()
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
		if _, err := tx.ExecContext(s.qctx(), `DELETE FROM `+tbl+` WHERE tenant_id=?`, id); err != nil {
			return fmt.Errorf("delete %s: %w", tbl, err)
		}
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM tenants WHERE id=?`, id); err != nil {
		return fmt.Errorf("delete tenant: %w", err)
	}
	// Remove per-tenant config entries (e.g. tenant_ndtalk_<id>, tenant_proxy_<id>, defense_*_<id>_<vcn>).
	tidStr := strconv.FormatInt(id, 10)
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM config WHERE key LIKE ? ESCAPE '\'`, `tenant\_%\_`+tidStr); err != nil {
		return fmt.Errorf("delete tenant config: %w", err)
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM config WHERE key LIKE ? ESCAPE '\'`, `defense\_%\_`+tidStr+`\_%`); err != nil {
		return fmt.Errorf("delete tenant defense config: %w", err)
	}
	return tx.Commit()
}

func (s *Store) UpdateTenantRegions(id int64, subscribed string) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE tenants SET subscribed=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, subscribed, id)
	return err
}

// SetTenantAccountStatus persists the result of an OCI credential aliveness
// check ("ACTIVE" / "INACTIVE").
func (s *Store) SetTenantAccountStatus(id int64, status string) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE tenants SET account_status=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, status, id)
	return err
}

// Instance

// UpdateInstanceState updates only the state and synced_at for an instance.
// Unlike UpsertInstance, it does not overwrite other columns with zero values.
func (s *Store) UpdateInstanceState(id string, state string) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE instances SET state=?, synced_at=CURRENT_TIMESTAMP WHERE id=?`, state, id)
	return err
}

// UpdateInstanceDNSIP updates the dns_last_ip column for an instance.
func (s *Store) UpdateInstanceDNSIP(id string, ip string) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE instances SET dns_last_ip=? WHERE id=?`, ip, id)
	return err
}

// UpdateInstancePublicIP updates the public_ip column for an instance.
// Used after a change-IP so the UI reflects the new address without waiting
// for the next sync.
func (s *Store) UpdateInstancePublicIP(id string, ip string) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE instances SET public_ip=? WHERE id=?`, ip, id)
	return err
}

// UpdateInstanceNetwork updates the network columns from an authoritative VNIC sync.
func (s *Store) UpdateInstanceNetwork(id, publicIP, privateIP, subnetID string) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE instances SET public_ip=?, private_ip=?, subnet_id=?, synced_at=CURRENT_TIMESTAMP WHERE id=?`,
		publicIP, privateIP, subnetID, id)
	return err
}

func (s *Store) UpsertInstance(inst *Instance) error {
	_, err := s.db.ExecContext(s.qctx(),
		`INSERT INTO instances (id, tenant_id, name, ocid, shape, ocpu, memory_gb, boot_volume_gb, public_ip, private_ip, state, availability_domain, fault_domain, image_id, subnet_id, region, dns_last_ip, synced_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'',CURRENT_TIMESTAMP)
		 ON CONFLICT(id) DO UPDATE SET
		   name=excluded.name, shape=excluded.shape, ocpu=excluded.ocpu, memory_gb=excluded.memory_gb,
		   boot_volume_gb=excluded.boot_volume_gb,
		   public_ip=CASE WHEN excluded.public_ip<>'' THEN excluded.public_ip ELSE instances.public_ip END,
		   private_ip=CASE WHEN excluded.private_ip<>'' THEN excluded.private_ip ELSE instances.private_ip END,
		   state=excluded.state, availability_domain=excluded.availability_domain, fault_domain=excluded.fault_domain,
		   image_id=excluded.image_id,
		   subnet_id=CASE WHEN excluded.subnet_id<>'' THEN excluded.subnet_id ELSE instances.subnet_id END,
		   region=excluded.region, synced_at=CURRENT_TIMESTAMP`,
		inst.ID, inst.TenantID, inst.Name, inst.OCID, inst.Shape, inst.OCPU, inst.MemoryGB, inst.BootVolumeGB, inst.PublicIP, inst.PrivateIP, inst.State, inst.AvailabilityDomain, inst.FaultDomain, inst.ImageID, inst.SubnetID, inst.Region)
	return err
}

func (s *Store) ListInstances(tenantID int64) ([]Instance, error) {
	var rows *sql.Rows
	var err error
	sel := `SELECT id, tenant_id, name, ocid, shape, ocpu, memory_gb, boot_volume_gb, public_ip, private_ip, state, availability_domain, fault_domain, image_id, subnet_id, region, coalesce(dns_last_ip,''), created_at, synced_at FROM instances`
	if tenantID != 0 {
		rows, err = s.db.QueryContext(s.qctx(), sel+` WHERE tenant_id=? ORDER BY created_at DESC`, tenantID)
	} else {
		rows, err = s.db.QueryContext(s.qctx(), sel+` ORDER BY created_at DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Instance
	for rows.Next() {
		var i Instance
		if err := rows.Scan(&i.ID, &i.TenantID, &i.Name, &i.OCID, &i.Shape, &i.OCPU, &i.MemoryGB, &i.BootVolumeGB, &i.PublicIP, &i.PrivateIP, &i.State, &i.AvailabilityDomain, &i.FaultDomain, &i.ImageID, &i.SubnetID, &i.Region, &i.DNSLastIP, &i.CreatedAt, &i.SyncedAt); err != nil {
			return nil, err
		}
		list = append(list, i)
	}
	return list, rows.Err()
}

func (s *Store) DeleteInstancesByTenant(tenantID int64) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM instances WHERE tenant_id=?`, tenantID)
	return err
}

// Instance by OCID

func (s *Store) GetInstanceByID(id string) (*Instance, error) {
	var i Instance
	err := s.db.QueryRowContext(s.qctx(), `SELECT id, tenant_id, name, ocid, shape, ocpu, memory_gb, boot_volume_gb, public_ip, private_ip, state, availability_domain, fault_domain, image_id, subnet_id, region, coalesce(dns_last_ip,''), created_at, synced_at FROM instances WHERE id=?`, id).
		Scan(&i.ID, &i.TenantID, &i.Name, &i.OCID, &i.Shape, &i.OCPU, &i.MemoryGB, &i.BootVolumeGB, &i.PublicIP, &i.PrivateIP, &i.State, &i.AvailabilityDomain, &i.FaultDomain, &i.ImageID, &i.SubnetID, &i.Region, &i.DNSLastIP, &i.CreatedAt, &i.SyncedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &i, err
}

// Task

func (s *Store) CreateTask(t *Task) error {
	res, err := s.db.ExecContext(s.qctx(), `INSERT INTO tasks (tenant_id, parent_task_id, type, status, progress, message, payload) VALUES (?,?,?,?,?,?,?)`,
		t.TenantID, t.ParentTaskID, t.Type, t.Status, t.Progress, t.Message, t.Payload)
	if err != nil {
		return err
	}
	if id, err := res.LastInsertId(); err == nil {
		t.ID = id
	}
	return nil
}

// GetTaskByID returns a single task by its primary key, or nil if not found.
func (s *Store) GetTaskByID(id int64) (*Task, error) {
	var t Task
	err := s.db.QueryRowContext(s.qctx(), `SELECT id, tenant_id, coalesce(parent_task_id,0), type, status, progress, message, payload, coalesce(result,''), created_at, started_at, finished_at FROM tasks WHERE id=?`, id).
		Scan(&t.ID, &t.TenantID, &t.ParentTaskID, &t.Type, &t.Status, &t.Progress, &t.Message, &t.Payload, &t.Result, &t.CreatedAt, &t.StartedAt, &t.FinishedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &t, err
}

// ClaimTask atomically transitions a task from "pending" to "running".
// Returns true if the task was successfully claimed, false if another
// goroutine already claimed or the task no longer exists.
func (s *Store) ClaimTask(id int64) (bool, error) {
	now := time.Now()
	res, err := s.db.ExecContext(s.qctx(), `UPDATE tasks SET status='running', started_at=? WHERE id=? AND status='pending'`, now, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) UpdateTaskStatus(id int64, status string, progress int, message string) error {
	now := time.Now()
	_, err := s.db.ExecContext(s.qctx(), `UPDATE tasks SET status=?, progress=?, message=?, started_at=CASE WHEN started_at IS NULL AND ?='running' THEN ? ELSE started_at END, finished_at=CASE WHEN ? IN ('completed','failed') THEN ? ELSE finished_at END WHERE id=?`,
		status, progress, message, status, now, status, now, id)
	return err
}

func (s *Store) ListTasks() ([]Task, error) {
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, tenant_id, coalesce(parent_task_id,0), type, status, progress, message, payload, coalesce(result,''), created_at, started_at, finished_at FROM tasks ORDER BY id DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.TenantID, &t.ParentTaskID, &t.Type, &t.Status, &t.Progress, &t.Message, &t.Payload, &t.Result, &t.CreatedAt, &t.StartedAt, &t.FinishedAt); err != nil {
			return nil, err
		}
		list = append(list, t)
	}
	return list, rows.Err()
}

// ListAllTasks returns every task ordered by id ascending (used by backup export).
func (s *Store) ListAllTasks() ([]Task, error) {
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, tenant_id, coalesce(parent_task_id,0), type, status, progress, message, payload, coalesce(result,''), created_at, started_at, finished_at FROM tasks ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.TenantID, &t.ParentTaskID, &t.Type, &t.Status, &t.Progress, &t.Message, &t.Payload, &t.Result, &t.CreatedAt, &t.StartedAt, &t.FinishedAt); err != nil {
			return nil, err
		}
		list = append(list, t)
	}
	return list, rows.Err()
}

// ListPendingTasks returns up to 50 pending tasks ordered by id.
// Worker uses this to pick up tasks without an O(n) in-Go filter.
func (s *Store) ListPendingTasks() ([]Task, error) {
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, tenant_id, coalesce(parent_task_id,0), type, status, progress, message, payload, coalesce(result,''), created_at, started_at, finished_at FROM tasks WHERE status='pending' ORDER BY id LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.TenantID, &t.ParentTaskID, &t.Type, &t.Status, &t.Progress, &t.Message, &t.Payload, &t.Result, &t.CreatedAt, &t.StartedAt, &t.FinishedAt); err != nil {
			return nil, err
		}
		list = append(list, t)
	}
	return list, rows.Err()
}

// Audit

func (s *Store) AddAudit(log *AuditLog) error {
	_, err := s.db.ExecContext(s.qctx(), `INSERT INTO audit_logs (tenant_id, action, detail, ip) VALUES (?,?,?,?)`, log.TenantID, log.Action, log.Detail, log.IP)
	return err
}

func (s *Store) ListAudit(limit int) ([]AuditLog, error) {
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, tenant_id, action, detail, ip, created_at FROM audit_logs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []AuditLog
	for rows.Next() {
		var l AuditLog
		if err := rows.Scan(&l.ID, &l.TenantID, &l.Action, &l.Detail, &l.IP, &l.CreatedAt); err != nil {
			return nil, err
		}
		list = append(list, l)
	}
	return list, rows.Err()
}

// ListAuditPaginated returns a paginated audit log with keyword search.
// The COUNT and SELECT run in separate queries without a transaction, so
// the total count may drift under concurrent writes (phantom reads).
// This is acceptable for audit logs — eventual consistency.
func (s *Store) ListAuditPaginated(keyword string, page, size int) ([]AuditLog, int64, error) {
	kw := "%" + escapeLike(keyword) + "%"
	var total int64
	if err := s.db.QueryRowContext(s.qctx(), `SELECT COUNT(*) FROM audit_logs WHERE action LIKE ? ESCAPE '\' OR detail LIKE ? ESCAPE '\'`, kw, kw).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count audit_logs: %w", err)
	}

	offset := (page - 1) * size
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, tenant_id, action, detail, ip, created_at FROM audit_logs
		WHERE action LIKE ? ESCAPE '\' OR detail LIKE ? ESCAPE '\'
		ORDER BY id DESC LIMIT ? OFFSET ?`,
		kw, kw, size, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var list []AuditLog
	for rows.Next() {
		var l AuditLog
		if err := rows.Scan(&l.ID, &l.TenantID, &l.Action, &l.Detail, &l.IP, &l.CreatedAt); err != nil {
			return nil, 0, err
		}
		list = append(list, l)
	}
	return list, total, rows.Err()
}

// ClearAllTx removes all data within a transaction (for restore)
func (s *Store) ClearAllTx(tx *sql.Tx) error {
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM create_tasks`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM login_blacklist`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM stock_alerts`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM instance_plans`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM ssh_keys`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM ip_data`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM cf_configs`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM instance_dns_bindings`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM users`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM tasks`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM audit_logs`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM instances`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM tenants`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM config`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(s.qctx(), `DELETE FROM sqlite_sequence`); err != nil && !strings.Contains(err.Error(), "no such table") {
		return err
	}
	return nil
}

// ClearAll removes all data using a transaction (for restore)
func (s *Store) ClearAll() error {
	tx, err := s.BeginTx()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()
	if err := s.ClearAllTx(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateTenantImportTx inserts a tenant within a transaction.
func (s *Store) CreateTenantImportTx(tx *sql.Tx, name, userOCID, tenancyOCID, region, fingerprint, keyFile string) error {
	_, err := tx.ExecContext(s.qctx(),
		`INSERT INTO tenants (name, user_ocid, tenancy_ocid, region, fingerprint, key_file)
		 VALUES (?,?,?,?,?,?)`,
		name, userOCID, tenancyOCID, region, fingerprint, keyFile)
	return err
}

// CreateTenantImportWithIDTx inserts a tenant with its original ID during
// restore so child rows keep valid foreign keys.
func (s *Store) CreateTenantImportWithIDTx(tx *sql.Tx, id int64, name, userOCID, tenancyOCID, region, fingerprint, keyFile, status, accountStatus, homeRegion, subscribed string) error {
	if status == "" {
		status = "active"
	}
	_, err := tx.ExecContext(s.qctx(),
		`INSERT INTO tenants (id, name, user_ocid, tenancy_ocid, region, fingerprint, key_file, status, account_status, home_region, subscribed)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		id, name, userOCID, tenancyOCID, region, fingerprint, keyFile, status, accountStatus, homeRegion, subscribed)
	return err
}

// UpsertInstanceImportTx upserts an instance within a transaction.
func (s *Store) UpsertInstanceImportTx(tx *sql.Tx, id string, tenantID int64, name, ocid, shape, state, publicIP, privateIP, region, availabilityDomain, faultDomain, imageID, subnetID, dnsLastIP string, ocpu, memoryGB float64, bootVolumeGB int64) error {
	_, err := tx.ExecContext(s.qctx(),
		`INSERT INTO instances (id, tenant_id, name, ocid, shape, ocpu, memory_gb, boot_volume_gb, public_ip, private_ip, state, availability_domain, fault_domain, image_id, subnet_id, region, dns_last_ip, synced_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,CURRENT_TIMESTAMP)
		 ON CONFLICT(id) DO UPDATE SET
		   name=excluded.name, shape=excluded.shape, ocpu=excluded.ocpu, memory_gb=excluded.memory_gb,
		   boot_volume_gb=excluded.boot_volume_gb,
		   state=excluded.state, availability_domain=excluded.availability_domain, fault_domain=excluded.fault_domain,
		   image_id=excluded.image_id, subnet_id=excluded.subnet_id,
		   public_ip=excluded.public_ip, private_ip=excluded.private_ip,
		   region=excluded.region, dns_last_ip=excluded.dns_last_ip, synced_at=CURRENT_TIMESTAMP`,
		id, tenantID, name, ocid, shape, ocpu, memoryGB, bootVolumeGB, publicIP, privateIP, state, availabilityDomain, faultDomain, imageID, subnetID, region, dnsLastIP)
	return err
}

// SetConfigTx sets a config key-value pair within a transaction.
func (s *Store) SetConfigTx(tx *sql.Tx, key, value string) error {
	stored, err := s.encryptConfigValue(key, value)
	if err != nil {
		return fmt.Errorf("encrypt config %s: %w", key, err)
	}
	_, err = tx.ExecContext(s.qctx(), `INSERT INTO config (key, value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, stored)
	return err
}

// ── Backup import helpers (all execute inside a restore transaction) ───

func (s *Store) CreateUserImportTx(tx *sql.Tx, username, passwordHash, role, mfaSecret, email string, mfaEnabled bool) error {
	encMFA, err := s.encryptSecret(mfaSecret)
	if err != nil {
		return fmt.Errorf("encrypt user mfa secret: %w", err)
	}
	_, err = tx.ExecContext(s.qctx(), `INSERT INTO users (username, password_hash, role, mfa_secret, mfa_enabled, email)
		VALUES (?,?,?,?,?,?)`, username, passwordHash, role, encMFA, mfaEnabled, email)
	return err
}

func (s *Store) CreateCfCfgImportTx(tx *sql.Tx, c *CfCfg) error {
	encTok, err := s.encryptSecret(c.Token)
	if err != nil {
		return fmt.Errorf("encrypt cf token: %w", err)
	}
	encKey, err := s.encryptSecret(c.APIKey)
	if err != nil {
		return fmt.Errorf("encrypt cf api key: %w", err)
	}
	if c.ID > 0 {
		_, err = tx.ExecContext(s.qctx(), `INSERT INTO cf_configs (id, name, token, email, api_key, zone_id, enabled)
			VALUES (?,?,?,?,?,?,?)`, c.ID, c.Name, encTok, c.Email, encKey, c.ZoneID, c.Enabled)
		return err
	}
	_, err = tx.ExecContext(s.qctx(), `INSERT INTO cf_configs (name, token, email, api_key, zone_id, enabled)
		VALUES (?,?,?,?,?,?)`, c.Name, encTok, c.Email, encKey, c.ZoneID, c.Enabled)
	return err
}

func (s *Store) CreateIpDataImportTx(tx *sql.Tx, d *IpData) error {
	_, err := tx.ExecContext(s.qctx(), `INSERT INTO ip_data (tenant_id, cidr, label, type, enabled, lat, lng, country, area, city, org, asn)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		nullableTenantID(d.TenantID), d.CIDR, d.Label, d.Type, d.Enabled, d.Lat, d.Lng, d.Country, d.Area, d.City, d.Org, d.Asn)
	return err
}

func (s *Store) CreateSSHKeyImportTx(tx *sql.Tx, k *SSHKey) error {
	_, err := tx.ExecContext(s.qctx(), `INSERT INTO ssh_keys (name, public_key, private_key, fingerprint, tenant_id)
		VALUES (?,?,?,?,?)`, k.Name, k.PublicKey, k.PrivateKey, k.Fingerprint, nullableTenantID(k.TenantID))
	return err
}

func (s *Store) CreateInstancePlanImportTx(tx *sql.Tx, p *InstancePlan) error {
	_, err := tx.ExecContext(s.qctx(), `INSERT INTO instance_plans (name, tenant_id, shape, image_id, subnet_id, availability_domain, boot_volume_size_gb, ocpus, memory_gb)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		p.Name, nullableTenantID(p.TenantID), p.Shape, p.ImageID, p.SubnetID, p.AvailabilityDomain, p.BootVolumeSizeGB, p.OCPUs, p.MemoryGB)
	return err
}

func (s *Store) CreateStockAlertImportTx(tx *sql.Tx, a *StockAlert) error {
	_, err := tx.ExecContext(s.qctx(), `INSERT INTO stock_alerts (tenant_id, region, shape, availability_domain, chat_id, enabled)
		VALUES (?,?,?,?,?,?)`, a.TenantID, a.Region, a.Shape, a.AvailabilityDomain, a.ChatID, a.Enabled)
	return err
}

func (s *Store) CreateTaskImportTx(tx *sql.Tx, t *Task) error {
	if t.ID > 0 {
		_, err := tx.ExecContext(s.qctx(), `INSERT INTO tasks (id, tenant_id, parent_task_id, type, status, progress, message, payload, result)
			VALUES (?,?,?,?,?,?,?,?,?)`, t.ID, t.TenantID, t.ParentTaskID, t.Type, t.Status, t.Progress, t.Message, t.Payload, t.Result)
		return err
	}
	_, err := tx.ExecContext(s.qctx(), `INSERT INTO tasks (tenant_id, parent_task_id, type, status, progress, message, payload, result)
		VALUES (?,?,?,?,?,?,?,?)`, t.TenantID, t.ParentTaskID, t.Type, t.Status, t.Progress, t.Message, t.Payload, t.Result)
	return err
}

// Config

func (s *Store) ListAllConfig() ([]ConfigKV, error) {
	rows, err := s.db.QueryContext(s.qctx(), `SELECT key, value FROM config ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []ConfigKV
	for rows.Next() {
		var c ConfigKV
		if err := rows.Scan(&c.Key, &c.Value); err != nil {
			return nil, err
		}
		c.Value = s.decryptConfigValue(c.Key, c.Value)
		list = append(list, c)
	}
	return list, rows.Err()
}

func (s *Store) GetConfig(key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(s.qctx(), `SELECT value FROM config WHERE key=?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return s.decryptConfigValue(key, v), nil
}

func (s *Store) SetConfig(key, value string) error {
	stored, err := s.encryptConfigValue(key, value)
	if err != nil {
		return fmt.Errorf("encrypt config %s: %w", key, err)
	}
	_, err = s.db.ExecContext(s.qctx(), `INSERT INTO config (key, value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, stored)
	return err
}

func (s *Store) ListInstancesPaginated(tenantID int64, keyword string, state string, page, size int) ([]Instance, int64, error) {
	kw := "%" + escapeLike(keyword) + "%"
	likeClause := `(name LIKE ? ESCAPE '\' OR ocid LIKE ? ESCAPE '\' OR public_ip LIKE ? ESCAPE '\')`

	var total int64
	var countQ string
	var countArgs []interface{}
	if tenantID != 0 {
		countQ = `SELECT COUNT(*) FROM instances WHERE tenant_id=? AND ` + likeClause
		countArgs = []interface{}{tenantID, kw, kw, kw}
	} else {
		countQ = `SELECT COUNT(*) FROM instances WHERE ` + likeClause
		countArgs = []interface{}{kw, kw, kw}
	}
	if state != "" {
		countQ += ` AND state=?`
		countArgs = append(countArgs, state)
	}
	if err := s.db.QueryRowContext(s.qctx(), countQ, countArgs...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count instances: %w", err)
	}

	offset := (page - 1) * size
	selBase := `SELECT id, tenant_id, name, ocid, shape, ocpu, memory_gb, boot_volume_gb,
		public_ip, private_ip, state, availability_domain, fault_domain, image_id, subnet_id,
		region, coalesce(dns_last_ip,''), created_at, synced_at FROM instances`
	var selQ string
	var selArgs []interface{}
	if tenantID != 0 {
		selQ = selBase + ` WHERE tenant_id=? AND ` + likeClause
		selArgs = []interface{}{tenantID, kw, kw, kw}
	} else {
		selQ = selBase + ` WHERE ` + likeClause
		selArgs = []interface{}{kw, kw, kw}
	}
	if state != "" {
		selQ += ` AND state=?`
		selArgs = append(selArgs, state)
	}
	selQ += ` ORDER BY created_at DESC LIMIT ? OFFSET ?`
	selArgs = append(selArgs, size, offset)
	rows, err := s.db.QueryContext(s.qctx(), selQ, selArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var list []Instance
	for rows.Next() {
		var i Instance
		if err := rows.Scan(&i.ID, &i.TenantID, &i.Name, &i.OCID, &i.Shape, &i.OCPU, &i.MemoryGB, &i.BootVolumeGB,
			&i.PublicIP, &i.PrivateIP, &i.State, &i.AvailabilityDomain, &i.FaultDomain, &i.ImageID, &i.SubnetID,
			&i.Region, &i.DNSLastIP, &i.CreatedAt, &i.SyncedAt); err != nil {
			return nil, 0, err
		}
		list = append(list, i)
	}
	return list, total, rows.Err()
}

func (s *Store) ListTenantsPaginated(keyword string, page, size int) ([]Tenant, int64, error) {
	kw := "%" + escapeLike(keyword) + "%"
	var total int64
	if err := s.db.QueryRowContext(s.qctx(), `SELECT COUNT(*) FROM tenants WHERE name LIKE ? ESCAPE '\' OR region LIKE ? ESCAPE '\'`, kw, kw).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count tenants: %w", err)
	}

	offset := (page - 1) * size
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, name, user_ocid, tenancy_ocid, region, fingerprint, key_file,
		status, coalesce(account_status,''), coalesce(home_region,''), coalesce(subscribed,''), created_at, updated_at FROM tenants
		WHERE name LIKE ? ESCAPE '\' OR region LIKE ? ESCAPE '\'
		ORDER BY id DESC LIMIT ? OFFSET ?`,
		kw, kw, size, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var list []Tenant
	for rows.Next() {
		var t Tenant
		if err := rows.Scan(&t.ID, &t.Name, &t.UserOCID, &t.TenancyOCID, &t.Region, &t.Fingerprint, &t.KeyFile,
			&t.Status, &t.AccountStatus, &t.HomeRegion, &t.Subscribed, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, 0, err
		}
		list = append(list, t)
	}
	return list, total, rows.Err()
}

func (s *Store) ListTasksPaginated(keyword string, page, size int) ([]Task, int64, error) {
	kw := "%" + escapeLike(keyword) + "%"
	var total int64
	if err := s.db.QueryRowContext(s.qctx(), `SELECT COUNT(*) FROM tasks WHERE type LIKE ? ESCAPE '\' OR message LIKE ? ESCAPE '\'`, kw, kw).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count tasks: %w", err)
	}

	offset := (page - 1) * size
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, tenant_id, coalesce(parent_task_id,0), type, status, progress, message, payload,
		coalesce(result,''), created_at, started_at, finished_at FROM tasks
		WHERE type LIKE ? ESCAPE '\' OR message LIKE ? ESCAPE '\'
		ORDER BY id DESC LIMIT ? OFFSET ?`,
		kw, kw, size, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var list []Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.TenantID, &t.ParentTaskID, &t.Type, &t.Status, &t.Progress, &t.Message,
			&t.Payload, &t.Result, &t.CreatedAt, &t.StartedAt, &t.FinishedAt); err != nil {
			return nil, 0, err
		}
		list = append(list, t)
	}
	return list, total, rows.Err()
}

func (s *Store) UpdateTaskPayload(id int64, payload string) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE tasks SET payload=? WHERE id=?`, payload, id)
	return err
}

// ListTasksByParentID returns all tasks that share a given parent_task_id.
func (s *Store) ListTasksByParentID(parentID int64) ([]Task, error) {
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, tenant_id, coalesce(parent_task_id,0), type, status, progress, message, payload, coalesce(result,''), created_at, started_at, finished_at FROM tasks WHERE parent_task_id=? ORDER BY id`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.TenantID, &t.ParentTaskID, &t.Type, &t.Status, &t.Progress, &t.Message, &t.Payload, &t.Result, &t.CreatedAt, &t.StartedAt, &t.FinishedAt); err != nil {
			return nil, err
		}
		list = append(list, t)
	}
	return list, rows.Err()
}

// ResetRunningTasks sets all "running" tasks back to "pending" so they are retried on restart.
// This implements checkpoint-resume: tasks that were interrupted by a server restart
// will be picked up again by the worker.
func (s *Store) ResetRunningTasks() (int64, error) {
	res, err := s.db.ExecContext(s.qctx(), `UPDATE tasks SET status='pending', progress=0, message='restarting after server reboot' WHERE status='running'`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ── Recurring Create Tasks ────────────────────────────────────────────

// execer is satisfied by *sql.DB and *sql.Tx.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *Store) createCreateTask(e execer, t *CreateTask) error {
	encPw, err := s.encryptSecret(t.RootPassword)
	if err != nil {
		return err
	}
	res, err := e.ExecContext(s.qctx(),
		`INSERT INTO create_tasks (tenant_id, region, ocpus, memory_gb, disk, architecture,
		 interval_seconds, create_numbers, operation_system, root_password, paused)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		t.TenantID, t.Region, t.OCPUs, t.MemoryGB, t.Disk, t.Architecture,
		t.IntervalSeconds, t.CreateNumbers, t.OperationSystem, encPw, t.Paused)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	t.ID = id
	return nil
}

func (s *Store) CreateCreateTask(t *CreateTask) error {
	return s.createCreateTask(s.db, t)
}

// CreateCreateTaskTx inserts a recurring task within an existing transaction
// (used by backup restore). The password is encrypted the same way as the
// non-transactional path.
func (s *Store) CreateCreateTaskTx(tx *sql.Tx, t *CreateTask) error {
	return s.createCreateTask(tx, t)
}

const createTaskSelect = `SELECT id, tenant_id, region, ocpus, memory_gb, disk, architecture,
	interval_seconds, create_numbers, operation_system, root_password, paused,
	last_run_at, created_at, updated_at FROM create_tasks`

func (s *Store) scanCreateTask(row interface{ Scan(...any) error }) (*CreateTask, error) {
	var t CreateTask
	if err := row.Scan(&t.ID, &t.TenantID, &t.Region, &t.OCPUs, &t.MemoryGB, &t.Disk,
		&t.Architecture, &t.IntervalSeconds, &t.CreateNumbers, &t.OperationSystem,
		&t.RootPassword, &t.Paused, &t.LastRunAt, &t.CreatedAt, &t.UpdatedAt); err != nil {
		return nil, err
	}
	t.RootPassword = s.decryptSecret(t.RootPassword)
	return &t, nil
}

func (s *Store) GetCreateTask(id int64) (*CreateTask, error) {
	t, err := s.scanCreateTask(s.db.QueryRowContext(s.qctx(), createTaskSelect+` WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return t, err
}

func (s *Store) ListCreateTasks(tenantID int64) ([]CreateTask, error) {
	var rows *sql.Rows
	var err error
	if tenantID != 0 {
		rows, err = s.db.QueryContext(s.qctx(), createTaskSelect+` WHERE tenant_id=? ORDER BY id DESC`, tenantID)
	} else {
		rows, err = s.db.QueryContext(s.qctx(), createTaskSelect+` ORDER BY id DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []CreateTask
	for rows.Next() {
		t, err := s.scanCreateTask(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *t)
	}
	return list, rows.Err()
}

func (s *Store) ListActiveCreateTasks() ([]CreateTask, error) {
	rows, err := s.db.QueryContext(s.qctx(), createTaskSelect+` WHERE paused=0 AND create_numbers>0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []CreateTask
	for rows.Next() {
		t, err := s.scanCreateTask(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *t)
	}
	return list, rows.Err()
}

func (s *Store) UpdateCreateTask(t *CreateTask) error {
	encPw, err := s.encryptSecret(t.RootPassword)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(s.qctx(),
		`UPDATE create_tasks SET tenant_id=?, region=?, ocpus=?, memory_gb=?, disk=?,
		 architecture=?, interval_seconds=?, create_numbers=?, operation_system=?,
		 root_password=?, paused=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
		t.TenantID, t.Region, t.OCPUs, t.MemoryGB, t.Disk, t.Architecture,
		t.IntervalSeconds, t.CreateNumbers, t.OperationSystem, encPw, t.Paused, t.ID)
	return err
}

func (s *Store) SetCreateTaskPaused(id int64, paused bool) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE create_tasks SET paused=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, paused, id)
	return err
}

func (s *Store) SetCreateTaskRemaining(id int64, remaining int) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE create_tasks SET create_numbers=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, remaining, id)
	return err
}

func (s *Store) SetCreateTaskLastRun(id int64) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE create_tasks SET last_run_at=CURRENT_TIMESTAMP, updated_at=CURRENT_TIMESTAMP WHERE id=?`, id)
	return err
}

func (s *Store) DeleteCreateTask(id int64) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM create_tasks WHERE id=?`, id)
	return err
}

// ── Login IP Blacklist ─────────────────────────────────────────────────

func (s *Store) IsIPBlacklisted(ip string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(s.qctx(), `SELECT 1 FROM login_blacklist WHERE ip=?`, ip).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) AddLoginBlacklist(ip, reason string) error {
	_, err := s.db.ExecContext(s.qctx(), `INSERT INTO login_blacklist (ip, reason) VALUES (?,?) ON CONFLICT(ip) DO UPDATE SET reason=excluded.reason`, ip, reason)
	return err
}

func (s *Store) RemoveLoginBlacklist(ip string) (bool, error) {
	res, err := s.db.ExecContext(s.qctx(), `DELETE FROM login_blacklist WHERE ip=?`, ip)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) ListLoginBlacklist() ([]LoginBlacklist, error) {
	rows, err := s.db.QueryContext(s.qctx(), `SELECT ip, reason, created_at FROM login_blacklist ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []LoginBlacklist
	for rows.Next() {
		var b LoginBlacklist
		if err := rows.Scan(&b.IP, &b.Reason, &b.CreatedAt); err != nil {
			return nil, err
		}
		list = append(list, b)
	}
	return list, rows.Err()
}

// ── CfCfg ──────────────────────────────────────────────────────────────

func (s *Store) ListCfCfgs() ([]CfCfg, error) {
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, name, token, email, api_key, zone_id, enabled, created_at, updated_at FROM cf_configs ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []CfCfg
	for rows.Next() {
		var c CfCfg
		if err := rows.Scan(&c.ID, &c.Name, &c.Token, &c.Email, &c.APIKey, &c.ZoneID, &c.Enabled, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		c.Token = s.decryptSecret(c.Token)
		c.APIKey = s.decryptSecret(c.APIKey)
		list = append(list, c)
	}
	return list, rows.Err()
}

func (s *Store) GetCfCfg(id int64) (*CfCfg, error) {
	var c CfCfg
	err := s.db.QueryRowContext(s.qctx(), `SELECT id, name, token, email, api_key, zone_id, enabled, created_at, updated_at FROM cf_configs WHERE id=?`, id).
		Scan(&c.ID, &c.Name, &c.Token, &c.Email, &c.APIKey, &c.ZoneID, &c.Enabled, &c.CreatedAt, &c.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Token = s.decryptSecret(c.Token)
	c.APIKey = s.decryptSecret(c.APIKey)
	return &c, nil
}

func (s *Store) CreateCfCfg(c *CfCfg) error {
	encTok, err := s.encryptSecret(c.Token)
	if err != nil {
		return fmt.Errorf("encrypt cf token: %w", err)
	}
	encKey, err := s.encryptSecret(c.APIKey)
	if err != nil {
		return fmt.Errorf("encrypt cf api key: %w", err)
	}
	res, err := s.db.ExecContext(s.qctx(), `INSERT INTO cf_configs (name, token, email, api_key, zone_id, enabled) VALUES (?,?,?,?,?,?)`,
		c.Name, encTok, c.Email, encKey, c.ZoneID, c.Enabled)
	if err != nil {
		return err
	}
	if id, err := res.LastInsertId(); err == nil {
		c.ID = id
	}
	return nil
}

func (s *Store) UpdateCfCfg(c *CfCfg) error {
	encTok, err := s.encryptSecret(c.Token)
	if err != nil {
		return fmt.Errorf("encrypt cf token: %w", err)
	}
	encKey, err := s.encryptSecret(c.APIKey)
	if err != nil {
		return fmt.Errorf("encrypt cf api key: %w", err)
	}
	_, err = s.db.ExecContext(s.qctx(), `UPDATE cf_configs SET name=?, token=?, email=?, api_key=?, zone_id=?, enabled=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
		c.Name, encTok, c.Email, encKey, c.ZoneID, c.Enabled, c.ID)
	return err
}

func (s *Store) DeleteCfCfg(id int64) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM cf_configs WHERE id=?`, id)
	return err
}

// ── InstanceDNSBinding ─────────────────────────────────────────────────

const instDNSBindingCols = `id, instance_id, tenant_id, name, cf_cfg_id, zone_id, proxied, ttl, enabled, created_at, updated_at`

func scanInstanceDNSBinding(row interface{ Scan(...any) error }) (*InstanceDNSBinding, error) {
	var b InstanceDNSBinding
	err := row.Scan(&b.ID, &b.InstanceID, &b.TenantID, &b.Name, &b.CfCfgID, &b.ZoneID, &b.Proxied, &b.TTL, &b.Enabled, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// ListInstanceDNSBindings returns bindings for an instance (or all instances
// when instanceID is empty).
func (s *Store) ListInstanceDNSBindings(instanceID string) ([]InstanceDNSBinding, error) {
	var q string
	var args []any
	if instanceID != "" {
		q = `SELECT ` + instDNSBindingCols + ` FROM instance_dns_bindings WHERE instance_id=? ORDER BY id`
		args = append(args, instanceID)
	} else {
		q = `SELECT ` + instDNSBindingCols + ` FROM instance_dns_bindings ORDER BY id`
	}
	rows, err := s.db.QueryContext(s.qctx(), q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []InstanceDNSBinding
	for rows.Next() {
		b, err := scanInstanceDNSBinding(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *b)
	}
	return list, rows.Err()
}

func (s *Store) GetInstanceDNSBinding(id int64) (*InstanceDNSBinding, error) {
	b, err := scanInstanceDNSBinding(s.db.QueryRowContext(s.qctx(), `SELECT `+instDNSBindingCols+` FROM instance_dns_bindings WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return b, err
}

func (s *Store) CreateInstanceDNSBinding(b *InstanceDNSBinding) error {
	res, err := s.db.ExecContext(s.qctx(), `INSERT INTO instance_dns_bindings (instance_id, tenant_id, name, cf_cfg_id, zone_id, proxied, ttl, enabled)
		VALUES (?,?,?,?,?,?,?,?)`,
		b.InstanceID, b.TenantID, b.Name, b.CfCfgID, b.ZoneID, b.Proxied, b.TTL, b.Enabled)
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	b.ID = id
	return nil
}

func (s *Store) UpdateInstanceDNSBinding(b *InstanceDNSBinding) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE instance_dns_bindings SET instance_id=?, tenant_id=?, name=?, cf_cfg_id=?, zone_id=?, proxied=?, ttl=?, enabled=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
		b.InstanceID, b.TenantID, b.Name, b.CfCfgID, b.ZoneID, b.Proxied, b.TTL, b.Enabled, b.ID)
	return err
}

func (s *Store) DeleteInstanceDNSBinding(id int64) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM instance_dns_bindings WHERE id=?`, id)
	return err
}

func (s *Store) DeleteInstanceDNSBindingsByInstance(instanceID string) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM instance_dns_bindings WHERE instance_id=?`, instanceID)
	return err
}

func (s *Store) CreateInstanceDNSBindingImportTx(tx *sql.Tx, b *InstanceDNSBinding) error {
	createdAt := b.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	updatedAt := b.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	_, err := tx.ExecContext(s.qctx(), `INSERT INTO instance_dns_bindings (instance_id, tenant_id, name, cf_cfg_id, zone_id, proxied, ttl, enabled, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`,
		b.InstanceID, b.TenantID, b.Name, b.CfCfgID, b.ZoneID, b.Proxied, b.TTL, b.Enabled, createdAt, updatedAt)
	return err
}

// ── IpData ─────────────────────────────────────────────────────────────

func (s *Store) ListIpData(tenantID int64, dataType string) ([]IpData, error) {
	sel := `SELECT id, COALESCE(tenant_id,0), cidr, label, type, enabled, lat, lng, country, area, city, org, asn, created_at FROM ip_data`
	var q string
	var args []interface{}
	if tenantID != 0 {
		q = sel + ` WHERE tenant_id=?`
		args = []interface{}{tenantID}
	} else {
		q = sel
	}
	if dataType != "" {
		if tenantID != 0 {
			q += ` AND type=?`
		} else {
			q += ` WHERE type=?`
		}
		args = append(args, dataType)
	}
	q += ` ORDER BY id DESC`
	rows, err := s.db.QueryContext(s.qctx(), q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []IpData
	for rows.Next() {
		var d IpData
		if err := rows.Scan(&d.ID, &d.TenantID, &d.CIDR, &d.Label, &d.Type, &d.Enabled, &d.Lat, &d.Lng, &d.Country, &d.Area, &d.City, &d.Org, &d.Asn, &d.CreatedAt); err != nil {
			return nil, err
		}
		list = append(list, d)
	}
	return list, rows.Err()
}

func (s *Store) CreateIpData(d *IpData) error {
	res, err := s.db.ExecContext(s.qctx(), `INSERT INTO ip_data (tenant_id, cidr, label, type, enabled, lat, lng, country, area, city, org, asn) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		nullableTenantID(d.TenantID), d.CIDR, d.Label, d.Type, d.Enabled, d.Lat, d.Lng, d.Country, d.Area, d.City, d.Org, d.Asn)
	if err != nil {
		return err
	}
	if id, err := res.LastInsertId(); err == nil {
		d.ID = id
	}
	return nil
}

func (s *Store) GetIpDataByID(id int64) (*IpData, error) {
	var d IpData
	err := s.db.QueryRowContext(s.qctx(),
		`SELECT id, COALESCE(tenant_id,0), cidr, label, type, enabled, lat, lng, country, area, city, org, asn, created_at FROM ip_data WHERE id=?`,
		id).Scan(&d.ID, &d.TenantID, &d.CIDR, &d.Label, &d.Type, &d.Enabled, &d.Lat, &d.Lng, &d.Country, &d.Area, &d.City, &d.Org, &d.Asn, &d.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (s *Store) UpdateIpData(d *IpData) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE ip_data SET cidr=?, label=?, type=?, enabled=?, lat=?, lng=?, country=?, area=?, city=?, org=?, asn=? WHERE id=?`,
		d.CIDR, d.Label, d.Type, d.Enabled, d.Lat, d.Lng, d.Country, d.Area, d.City, d.Org, d.Asn, d.ID)
	return err
}

func (s *Store) DeleteIpData(id int64) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM ip_data WHERE id=?`, id)
	return err
}

// ── SSH Keys ───────────────────────────────────────────────────────────

func (s *Store) ListSSHKeys(tenantID int64) ([]SSHKey, error) {
	sel := `SELECT k.id, k.name, k.public_key, k.fingerprint, COALESCE(k.tenant_id,0), COALESCE(t.name,''), k.created_at FROM ssh_keys k LEFT JOIN tenants t ON k.tenant_id=t.id`
	var rows *sql.Rows
	var err error
	if tenantID != 0 {
		rows, err = s.db.QueryContext(s.qctx(), sel+` WHERE k.tenant_id=? ORDER BY k.id DESC`, tenantID)
	} else {
		rows, err = s.db.QueryContext(s.qctx(), sel+` ORDER BY k.id DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []SSHKey
	for rows.Next() {
		var k SSHKey
		if err := rows.Scan(&k.ID, &k.Name, &k.PublicKey, &k.Fingerprint, &k.TenantID, &k.TenantName, &k.CreatedAt); err != nil {
			return nil, err
		}
		list = append(list, k)
	}
	return list, rows.Err()
}

func (s *Store) GetSSHKeyByID(id int64) (*SSHKey, error) {
	k := &SSHKey{}
	err := s.db.QueryRowContext(s.qctx(),
		`SELECT id, name, public_key, COALESCE(private_key,''), fingerprint, COALESCE(tenant_id,0), created_at FROM ssh_keys WHERE id=?`,
		id,
	).Scan(&k.ID, &k.Name, &k.PublicKey, &k.PrivateKey, &k.Fingerprint, &k.TenantID, &k.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return k, nil
}

// ListSSHKeysWithPrivate returns all SSH keys including encrypted private_key
// columns (for backup export only).
func (s *Store) ListSSHKeysWithPrivate() ([]SSHKey, error) {
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, name, public_key, COALESCE(private_key,''), fingerprint, COALESCE(tenant_id,0), created_at FROM ssh_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []SSHKey
	for rows.Next() {
		var k SSHKey
		if err := rows.Scan(&k.ID, &k.Name, &k.PublicKey, &k.PrivateKey, &k.Fingerprint, &k.TenantID, &k.CreatedAt); err != nil {
			return nil, err
		}
		list = append(list, k)
	}
	return list, rows.Err()
}

func (s *Store) CreateSSHKey(k *SSHKey) error {
	res, err := s.db.ExecContext(s.qctx(), `INSERT INTO ssh_keys (name, public_key, private_key, fingerprint, tenant_id) VALUES (?,?,?,?,?)`,
		k.Name, k.PublicKey, k.PrivateKey, k.Fingerprint, nullableTenantID(k.TenantID))
	if err != nil {
		return err
	}
	if id, err := res.LastInsertId(); err == nil {
		k.ID = id
	}
	return nil
}

func (s *Store) DeleteSSHKey(id int64) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM ssh_keys WHERE id=?`, id)
	return err
}

// ── Instance Plans ─────────────────────────────────────────────────────

func (s *Store) ListInstancePlans(tenantID int64) ([]InstancePlan, error) {
	sel := `SELECT id, name, COALESCE(tenant_id,0), shape, image_id, subnet_id, availability_domain, boot_volume_size_gb, ocpus, memory_gb, created_at FROM instance_plans`
	var rows *sql.Rows
	var err error
	if tenantID != 0 {
		rows, err = s.db.QueryContext(s.qctx(), sel+` WHERE tenant_id=? ORDER BY id DESC`, tenantID)
	} else {
		rows, err = s.db.QueryContext(s.qctx(), sel+` ORDER BY id DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []InstancePlan
	for rows.Next() {
		var p InstancePlan
		if err := rows.Scan(&p.ID, &p.Name, &p.TenantID, &p.Shape, &p.ImageID, &p.SubnetID, &p.AvailabilityDomain, &p.BootVolumeSizeGB, &p.OCPUs, &p.MemoryGB, &p.CreatedAt); err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	return list, rows.Err()
}

func (s *Store) ListInstancePlansPaginated(tenantID int64, keyword string, page, size int) ([]InstancePlan, int64, error) {
	kw := "%" + escapeLike(keyword) + "%"
	likeClause := `(name LIKE ? ESCAPE '\' OR shape LIKE ? ESCAPE '\')`

	var total int64
	var countQ string
	var countArgs []interface{}
	if tenantID != 0 {
		countQ = `SELECT COUNT(*) FROM instance_plans WHERE tenant_id=? AND ` + likeClause
		countArgs = []interface{}{tenantID, kw, kw}
	} else {
		countQ = `SELECT COUNT(*) FROM instance_plans WHERE ` + likeClause
		countArgs = []interface{}{kw, kw}
	}
	if err := s.db.QueryRowContext(s.qctx(), countQ, countArgs...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count instance_plans: %w", err)
	}

	offset := (page - 1) * size
	selBase := `SELECT id, name, COALESCE(tenant_id,0), shape, image_id, subnet_id, availability_domain,
		boot_volume_size_gb, ocpus, memory_gb, created_at FROM instance_plans`
	var selQ string
	var selArgs []interface{}
	if tenantID != 0 {
		selQ = selBase + ` WHERE tenant_id=? AND ` + likeClause
		selArgs = []interface{}{tenantID, kw, kw}
	} else {
		selQ = selBase + ` WHERE ` + likeClause
		selArgs = []interface{}{kw, kw}
	}
	selQ += ` ORDER BY id DESC LIMIT ? OFFSET ?`
	selArgs = append(selArgs, size, offset)
	rows, err := s.db.QueryContext(s.qctx(), selQ, selArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var list []InstancePlan
	for rows.Next() {
		var p InstancePlan
		if err := rows.Scan(&p.ID, &p.Name, &p.TenantID, &p.Shape, &p.ImageID, &p.SubnetID,
			&p.AvailabilityDomain, &p.BootVolumeSizeGB, &p.OCPUs, &p.MemoryGB, &p.CreatedAt); err != nil {
			return nil, 0, err
		}
		list = append(list, p)
	}
	return list, total, rows.Err()
}

func (s *Store) CreateInstancePlan(p *InstancePlan) error {
	res, err := s.db.ExecContext(s.qctx(), `INSERT INTO instance_plans (name, tenant_id, shape, image_id, subnet_id, availability_domain, boot_volume_size_gb, ocpus, memory_gb) VALUES (?,?,?,?,?,?,?,?,?)`,
		p.Name, nullableTenantID(p.TenantID), p.Shape, p.ImageID, p.SubnetID, p.AvailabilityDomain, p.BootVolumeSizeGB, p.OCPUs, p.MemoryGB)
	if err != nil {
		return err
	}
	if id, err := res.LastInsertId(); err == nil {
		p.ID = id
	}
	return nil
}

func (s *Store) UpdateInstancePlan(p *InstancePlan) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE instance_plans SET name=?, shape=?, image_id=?, subnet_id=?, availability_domain=?, boot_volume_size_gb=?, ocpus=?, memory_gb=? WHERE id=?`,
		p.Name, p.Shape, p.ImageID, p.SubnetID, p.AvailabilityDomain, p.BootVolumeSizeGB, p.OCPUs, p.MemoryGB, p.ID)
	return err
}

func (s *Store) DeleteInstancePlan(id int64) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM instance_plans WHERE id=?`, id)
	return err
}

// ── Users ──────────────────────────────────────────────────────────────

func (s *Store) ListUsers() ([]User, error) {
	rows, err := s.db.QueryContext(s.qctx(), `SELECT id, username, role, mfa_enabled, email, created_at, updated_at FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.MFAEnabled, &u.Email, &u.CreatedAt, &u.UpdatedAt); err != nil {
			return nil, err
		}
		list = append(list, u)
	}
	return list, rows.Err()
}

func (s *Store) GetUserByUsername(username string) (*User, error) {
	var u User
	err := s.db.QueryRowContext(s.qctx(), `SELECT id, username, password_hash, role, mfa_enabled, mfa_secret, email, created_at, updated_at FROM users WHERE username=?`, username).
		Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.MFAEnabled, &u.MFASecret, &u.Email, &u.CreatedAt, &u.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.MFASecret = s.decryptSecret(u.MFASecret)
	return &u, nil
}

func (s *Store) GetUserByID(id int64) (*User, error) {
	var u User
	err := s.db.QueryRowContext(s.qctx(), `SELECT id, username, password_hash, role, mfa_enabled, mfa_secret, email, created_at, updated_at FROM users WHERE id=?`, id).
		Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.MFAEnabled, &u.MFASecret, &u.Email, &u.CreatedAt, &u.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.MFASecret = s.decryptSecret(u.MFASecret)
	return &u, nil
}

func (s *Store) CreateUser(u *User) error {
	res, err := s.db.ExecContext(s.qctx(), `INSERT INTO users (username, password_hash, role, email) VALUES (?,?,?,?)`,
		u.Username, u.PasswordHash, u.Role, u.Email)
	if err != nil {
		return err
	}
	if id, err := res.LastInsertId(); err == nil {
		u.ID = id
	}
	return nil
}

func (s *Store) UpdateUserPassword(id int64, hash string) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE users SET password_hash=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, hash, id)
	return err
}

func (s *Store) UpdateUserRole(id int64, role string) error {
	_, err := s.db.ExecContext(s.qctx(), `UPDATE users SET role=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, role, id)
	return err
}

func (s *Store) UpdateUserMFA(id int64, secret string, enabled bool) error {
	encSecret, err := s.encryptSecret(secret)
	if err != nil {
		return fmt.Errorf("encrypt user mfa secret: %w", err)
	}
	_, err = s.db.ExecContext(s.qctx(), `UPDATE users SET mfa_secret=?, mfa_enabled=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, encSecret, enabled, id)
	return err
}

func (s *Store) DeleteUser(id int64) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM users WHERE id=?`, id)
	return err
}

// DeleteUserIfNotLastAdmin deletes a user unless it is the only remaining
// admin. The guard is part of the DELETE statement so two concurrent deletes
// cannot both pass a separate count check and leave zero admins.
func (s *Store) DeleteUserIfNotLastAdmin(id int64) (bool, error) {
	res, err := s.db.ExecContext(s.qctx(), `DELETE FROM users
		WHERE id=? AND (role <> 'admin' OR (SELECT COUNT(*) FROM users WHERE role='admin') > 1)`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ── Stock Alerts ────────────────────────────────────────────────────────

func (s *Store) CreateStockAlert(a *StockAlert) error {
	res, err := s.db.ExecContext(s.qctx(),
		`INSERT INTO stock_alerts (tenant_id, region, shape, availability_domain, chat_id, enabled)
		 VALUES (?,?,?,?,?,?)`,
		a.TenantID, a.Region, a.Shape, a.AvailabilityDomain, a.ChatID, a.Enabled)
	if err != nil {
		return err
	}
	if id, err := res.LastInsertId(); err == nil {
		a.ID = id
	}
	return nil
}

func (s *Store) ListStockAlerts(tenantID int64) ([]StockAlert, error) {
	sel := `SELECT id, tenant_id, region, shape, availability_domain, chat_id, enabled,
		last_checked_at, last_stock_status, created_at, updated_at
		FROM stock_alerts`
	var rows *sql.Rows
	var err error
	if tenantID != 0 {
		rows, err = s.db.QueryContext(s.qctx(), sel+` WHERE tenant_id=? ORDER BY id DESC`, tenantID)
	} else {
		rows, err = s.db.QueryContext(s.qctx(), sel+` ORDER BY id DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []StockAlert
	for rows.Next() {
		var a StockAlert
		if err := rows.Scan(&a.ID, &a.TenantID, &a.Region, &a.Shape,
			&a.AvailabilityDomain, &a.ChatID, &a.Enabled,
			&a.LastCheckedAt, &a.LastStockStatus, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		list = append(list, a)
	}
	return list, rows.Err()
}

func (s *Store) GetStockAlertByID(id int64) (*StockAlert, error) {
	var a StockAlert
	err := s.db.QueryRowContext(s.qctx(),
		`SELECT id, tenant_id, region, shape, availability_domain, chat_id, enabled,
		 last_checked_at, last_stock_status, created_at, updated_at
		 FROM stock_alerts WHERE id=?`, id).
		Scan(&a.ID, &a.TenantID, &a.Region, &a.Shape,
			&a.AvailabilityDomain, &a.ChatID, &a.Enabled,
			&a.LastCheckedAt, &a.LastStockStatus, &a.CreatedAt, &a.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &a, err
}

func (s *Store) UpdateStockAlert(a *StockAlert) error {
	_, err := s.db.ExecContext(s.qctx(),
		`UPDATE stock_alerts SET tenant_id=?, region=?, shape=?, availability_domain=?, chat_id=?, enabled=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
		a.TenantID, a.Region, a.Shape, a.AvailabilityDomain, a.ChatID, a.Enabled, a.ID)
	return err
}

func (s *Store) DeleteStockAlert(id int64) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM stock_alerts WHERE id=?`, id)
	return err
}

func (s *Store) ListEnabledStockAlerts() ([]StockAlert, error) {
	rows, err := s.db.QueryContext(s.qctx(),
		`SELECT id, tenant_id, region, shape, availability_domain, chat_id, enabled,
		 last_checked_at, last_stock_status, created_at, updated_at
		 FROM stock_alerts WHERE enabled=1 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []StockAlert
	for rows.Next() {
		var a StockAlert
		if err := rows.Scan(&a.ID, &a.TenantID, &a.Region, &a.Shape,
			&a.AvailabilityDomain, &a.ChatID, &a.Enabled,
			&a.LastCheckedAt, &a.LastStockStatus, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		list = append(list, a)
	}
	return list, rows.Err()
}

func (s *Store) UpdateStockAlertStatus(id int64, status string) error {
	_, err := s.db.ExecContext(s.qctx(),
		`UPDATE stock_alerts SET last_checked_at=CURRENT_TIMESTAMP, last_stock_status=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
		status, id)
	return err
}

// ── Revoked Sessions ───────────────────────────────────────────────────

func (s *Store) RevokeSession(sid string, revokedAt int64) error {
	_, err := s.db.ExecContext(s.qctx(),
		`INSERT INTO revoked_sessions (sid, revoked_at) VALUES (?,?) ON CONFLICT(sid) DO UPDATE SET revoked_at=excluded.revoked_at`,
		sid, revokedAt)
	return err
}

func (s *Store) IsSessionRevoked(sid string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(s.qctx(), `SELECT 1 FROM revoked_sessions WHERE sid=?`, sid).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) PruneRevokedSessions(beforeUnix int64) error {
	_, err := s.db.ExecContext(s.qctx(), `DELETE FROM revoked_sessions WHERE revoked_at < ?`, beforeUnix)
	return err
}
