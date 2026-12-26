package handler

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/pbkdf2"

	"github.com/viogus/oci-helper-go/internal/db"
	"github.com/viogus/oci-helper-go/internal/oci"
)

type backupData struct {
	Version       int                     `json:"version,omitempty"`
	Tenants       []dbTenant              `json:"tenants"`
	Instances     []dbInstance            `json:"instances"`
	Config        []dbConfig              `json:"config"`
	Users         []dbUser                `json:"users"`
	CfCfgs        []db.CfCfg              `json:"cf_configs"`
	IpData        []db.IpData             `json:"ip_data"`
	SSHKeys       []db.SSHKey             `json:"ssh_keys"`
	InstancePlans []db.InstancePlan       `json:"instance_plans"`
	StockAlerts   []db.StockAlert         `json:"stock_alerts"`
	Tasks         []db.Task               `json:"tasks"`
	CreateTasks   []db.CreateTask         `json:"create_tasks"`
	DNGBindings   []db.InstanceDNSBinding `json:"dns_bindings"`
	KeyFiles      []dbKeyFile             `json:"key_files"`
}

// lightweight copies to avoid import cycle (handler already imports db)
type dbTenant struct {
	ID                                                                                                    int64
	Name, UserOCID, TenancyOCID, Region, Fingerprint, KeyFile, Status, AccountStatus, HomeRegion, Subscribed string
}

type dbInstance struct {
	ID, Name, OCID, Shape, State, PublicIP, PrivateIP, Region, AvailabilityDomain, FaultDomain, ImageID, SubnetID, DNSLastIP string
	TenantID                                                                                                                 int64
	OCPU, MemoryGB                                                                                                           float64
	BootVolumeGB                                                                                                             int64
}

type dbConfig struct {
	Key, Value string
}

type dbUser struct {
	Username     string
	PasswordHash string
	Role         string
	MFASecret    string
	Email        string
	MFAEnabled   bool
}

type dbKeyFile struct {
	Name    string
	Content []byte
}

func (s *Server) handleBackup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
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

	store := s.store.WithContext(r.Context())
	data := backupData{Version: 2}

	tenants, err := store.ListTenants()
	if err != nil {
		s.apiErr(w, r, "list tenants: ", err)
		return
	}
	for _, t := range tenants {
		data.Tenants = append(data.Tenants, dbTenant{
			ID: t.ID, Name: t.Name, UserOCID: t.UserOCID, TenancyOCID: t.TenancyOCID,
			Region: t.Region, Fingerprint: t.Fingerprint, KeyFile: t.KeyFile, Status: t.Status,
			AccountStatus: t.AccountStatus, HomeRegion: t.HomeRegion, Subscribed: t.Subscribed,
		})
	}

	instances, err := store.ListInstances(0)
	if err != nil {
		s.apiErr(w, r, "list instances: ", err)
		return
	}
	for _, i := range instances {
		data.Instances = append(data.Instances, dbInstance{
			ID: i.ID, Name: i.Name, OCID: i.OCID, Shape: i.Shape,
			State: i.State, PublicIP: i.PublicIP, PrivateIP: i.PrivateIP, Region: i.Region,
			AvailabilityDomain: i.AvailabilityDomain, FaultDomain: i.FaultDomain, ImageID: i.ImageID, SubnetID: i.SubnetID,
			DNSLastIP: i.DNSLastIP,
			TenantID:  i.TenantID, OCPU: i.OCPU, MemoryGB: i.MemoryGB, BootVolumeGB: i.BootVolumeGB,
		})
	}

	// export all config keys
	configList, err := store.ListAllConfig()
	if err != nil {
		s.apiErr(w, r, "list config: ", err)
		return
	}
	for _, c := range configList {
		if db.IsSensitiveConfigKey(c.Key) && db.HasEncryptedPrefix(c.Value) {
			jsonErr(w, "backup aborted: stored secrets could not be decrypted with the active encryption key")
			return
		}
		data.Config = append(data.Config, dbConfig{Key: c.Key, Value: c.Value})
	}

	users, err := store.ListUsers()
	if err != nil {
		s.apiErr(w, r, "list users: ", err)
		return
	}
	for _, u := range users {
		// Re-read full rows so password hashes and MFA secrets survive
		// backup/restore. Abort on error instead of silently omitting a user.
		full, err := store.GetUserByUsername(u.Username)
		if err != nil {
			s.apiErr(w, r, "get user: ", err)
			return
		}
		if full == nil {
			continue
		}
		if db.HasEncryptedPrefix(full.MFASecret) {
			jsonErr(w, "backup aborted: stored user MFA secret could not be decrypted with the active encryption key")
			return
		}
		data.Users = append(data.Users, dbUser{
			Username:     full.Username,
			PasswordHash: full.PasswordHash,
			Role:         full.Role,
			MFASecret:    full.MFASecret,
			Email:        full.Email,
			MFAEnabled:   full.MFAEnabled,
		})
	}
	// A failed table read must abort the backup — silently exporting an
	// empty table produces a backup that restores as partial data loss.
	if data.CfCfgs, err = store.ListCfCfgs(); err != nil {
		s.apiErr(w, r, "list cf configs: ", err)
		return
	}
	for _, cfg := range data.CfCfgs {
		if db.HasEncryptedPrefix(cfg.Token) || db.HasEncryptedPrefix(cfg.APIKey) {
			jsonErr(w, "backup aborted: stored Cloudflare credentials could not be decrypted with the active encryption key")
			return
		}
	}
	if data.IpData, err = store.ListIpData(0, ""); err != nil {
		s.apiErr(w, r, "list ip data: ", err)
		return
	}
	sshKeys, err := store.ListSSHKeysWithPrivate()
	if err != nil {
		s.apiErr(w, r, "list ssh keys: ", err)
		return
	}
	encKey, err := s.getSSHEncryptionKey()
	if err != nil {
		s.apiErr(w, r, "load ssh encryption key: ", err)
		return
	}
	for i := range sshKeys {
		if sshKeys[i].PrivateKey != "" {
			plainKey, decErr := decryptSSHPrivateKey(encKey, sshKeys[i].PrivateKey)
			if decErr != nil {
				s.apiErr(w, r, "decrypt ssh key: ", decErr)
				return
			}
			sshKeys[i].PrivateKey = string(plainKey)
		}
	}
	data.SSHKeys = sshKeys
	if data.InstancePlans, err = store.ListInstancePlans(0); err != nil {
		s.apiErr(w, r, "list instance plans: ", err)
		return
	}
	if data.StockAlerts, err = store.ListStockAlerts(0); err != nil {
		s.apiErr(w, r, "list stock alerts: ", err)
		return
	}
	if data.Tasks, err = store.ListAllTasks(); err != nil {
		s.apiErr(w, r, "list tasks: ", err)
		return
	}
	if data.CreateTasks, err = store.ListCreateTasks(0); err != nil {
		s.apiErr(w, r, "list recurring tasks: ", err)
		return
	}
	for _, ct := range data.CreateTasks {
		if db.HasEncryptedPrefix(ct.RootPassword) {
			jsonErr(w, "backup aborted: stored recurring task secret could not be decrypted with the active encryption key")
			return
		}
	}
	if data.DNGBindings, err = store.ListInstanceDNSBindings(""); err != nil {
		s.apiErr(w, r, "list dns bindings: ", err)
		return
	}
	entries, rdErr := os.ReadDir(s.cfg.KeysDir)
	if rdErr != nil && !os.IsNotExist(rdErr) {
		s.apiErr(w, r, "read keys dir: ", rdErr)
		return
	}
	for _, e := range entries {
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		content, rfErr := os.ReadFile(filepath.Join(s.cfg.KeysDir, e.Name()))
		if rfErr != nil {
			s.apiErr(w, r, "read key file: ", rfErr)
			return
		}
		data.KeyFiles = append(data.KeyFiles, dbKeyFile{Name: e.Name(), Content: content})
	}

	plain, err := json.Marshal(data)
	if err != nil {
		s.apiErr(w, r, "marshal backup: ", err)
		return
	}
	encrypted, err := encrypt(plain, req.Password)
	if err != nil {
		s.apiErr(w, r, "encrypt: ", err)
		return
	}

	s.audit(0, "backup:export", "", r)
	jsonOK(w, map[string]string{"data": base64.RawURLEncoding.EncodeToString(encrypted)})
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Password string `json:"password"`
		Data     string `json:"data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	if req.Password == "" || req.Data == "" {
		jsonErr(w, "password and data required")
		return
	}

	nTenants, nInstances, err := s.restoreDataCtx(r.Context(), req.Password, req.Data)
	if err != nil {
		// Restore errors are validation-oriented and safe to surface (they help
		// the operator fix a bad backup); they never include filesystem paths
		// beyond the offending key name.
		jsonErr(w, err.Error())
		return
	}
	s.audit(0, "backup:restore", fmt.Sprintf("%d tenants, %d instances", nTenants, nInstances), r)
	jsonOK(w, map[string]string{"status": "ok"})
}

// restoreData decrypts an encrypted backup payload and imports it into the
// database (wiping existing data first). Returns restored tenant/instance
// counts. Used by the Telegram restore flow, which has no request context.
func (s *Server) restoreData(password, data string) (int, int, error) {
	return s.restoreDataCtx(context.Background(), password, data)
}

// restoreDataCtx is restoreData with request/operation cancellation.
func (s *Server) restoreDataCtx(ctx context.Context, password, data string) (int, int, error) {
	store := s.store.WithContext(ctx)
	encrypted, err := base64.RawURLEncoding.DecodeString(data)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid data: %w", err)
	}

	plain, err := decrypt(encrypted, password)
	if err != nil {
		return 0, 0, fmt.Errorf("decrypt failed: wrong password or corrupt data")
	}

	var payload backupData
	if err := json.Unmarshal(plain, &payload); err != nil {
		return 0, 0, fmt.Errorf("invalid backup: %w", err)
	}

	// Validate key filenames BEFORE mutating the database.
	for _, kf := range payload.KeyFiles {
		if kf.Name == "" {
			continue
		}
		if kf.Name == "." || kf.Name == ".." || filepath.Base(kf.Name) != kf.Name || strings.ContainsAny(kf.Name, `/\`+"\x00") {
			return 0, 0, fmt.Errorf("restore key file %q: invalid name", kf.Name)
		}
	}

	// Resolve backup's own ssh_key_encryption_key (for legacy v1 backups whose
	// SSH private keys are stored ciphertext rather than plaintext inside the
	// password-encrypted archive) and the target key that will be active after commit.
	var backupKey []byte
	for _, c := range payload.Config {
		if c.Key == "ssh_key_encryption_key" {
			if decoded, err := base64.StdEncoding.DecodeString(c.Value); err == nil && len(decoded) == 32 {
				backupKey = decoded
			}
			break
		}
	}
	var targetKey []byte
	if s.cfg.SSHEncryptionKey != "" {
		if decoded, err := base64.StdEncoding.DecodeString(s.cfg.SSHEncryptionKey); err == nil && len(decoded) == 32 {
			targetKey = decoded
		}
	}
	if len(targetKey) != 32 && len(backupKey) == 32 {
		targetKey = append([]byte(nil), backupKey...)
	}
	if len(targetKey) != 32 {
		targetKey = make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, targetKey); err != nil {
			return 0, 0, fmt.Errorf("generate target key: %w", err)
		}
	}
	// Always synchronize EVERY ssh_key_encryption_key entry in payload.Config to
	// targetKey so duplicate entries can never overwrite targetKey on restore.
	encodedTargetKey := base64.StdEncoding.EncodeToString(targetKey)
	foundKeyCfg := false
	for i := range payload.Config {
		if payload.Config[i].Key == "ssh_key_encryption_key" {
			payload.Config[i].Value = encodedTargetKey
			foundKeyCfg = true
		}
	}
	if !foundKeyCfg {
		payload.Config = append(payload.Config, dbConfig{Key: "ssh_key_encryption_key", Value: encodedTargetKey})
	}

	// Normalize mfa_enabled without mfa_secret inside the payload (updating all
	// duplicate entries) so restored config cannot lock out logins.
	var hasMFAEnabled, hasMFASecret bool
	for _, c := range payload.Config {
		if c.Key == "mfa_enabled" && c.Value == "true" {
			hasMFAEnabled = true
		}
		if c.Key == "mfa_secret" {
			hasMFASecret = (c.Value != "")
		}
	}
	if hasMFAEnabled && !hasMFASecret {
		log.Printf("[restore] mfa_enabled without mfa_secret; disabling MFA")
		for i := range payload.Config {
			if payload.Config[i].Key == "mfa_enabled" && payload.Config[i].Value == "true" {
				payload.Config[i].Value = "false"
			}
		}
	}

	// Stage key files on disk BEFORE committing the DB transaction so disk/perm
	// failures abort cleanly without leaving DB and filesystem out of sync.
	type stagedKey struct {
		tmp string
		dst string
	}
	var staged []stagedKey
	defer func() {
		for _, st := range staged {
			if st.tmp != "" {
				_ = os.Remove(st.tmp)
			}
		}
	}()
	if len(payload.KeyFiles) > 0 {
		if err := os.MkdirAll(s.cfg.KeysDir, 0700); err != nil {
			return 0, 0, fmt.Errorf("create keys dir: %w", err)
		}
		for _, kf := range payload.KeyFiles {
			if kf.Name == "" {
				continue
			}
			tf, err := os.CreateTemp(s.cfg.KeysDir, ".restore-*.tmp")
			if err != nil {
				return 0, 0, fmt.Errorf("stage key file %s: %w", kf.Name, err)
			}
			tmpPath := tf.Name()
			staged = append(staged, stagedKey{tmp: tmpPath, dst: filepath.Join(s.cfg.KeysDir, kf.Name)})
			if err := tf.Chmod(0600); err != nil {
				tf.Close()
				return 0, 0, fmt.Errorf("chmod staged key file %s: %w", kf.Name, err)
			}
			if _, err := tf.Write(kf.Content); err != nil {
				tf.Close()
				return 0, 0, fmt.Errorf("write staged key file %s: %w", kf.Name, err)
			}
			if err := tf.Sync(); err != nil {
				tf.Close()
				return 0, 0, fmt.Errorf("sync staged key file %s: %w", kf.Name, err)
			}
			if err := tf.Close(); err != nil {
				return 0, 0, fmt.Errorf("close staged key file %s: %w", kf.Name, err)
			}
		}
	}

	// Use an isolated store clone carrying targetKey inside the transaction so
	// the live store's secret key is never mutated if the transaction rolls back.
	txStore := store.CloneWithSecretKey(targetKey)

	// clear existing data before restore
	tx, err := txStore.BeginTx()
	if err != nil {
		return 0, 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() // safe no-op after successful Commit

	if err := txStore.ClearAllTx(tx); err != nil {
		return 0, 0, fmt.Errorf("clear: %w", err)
	}

	for _, t := range payload.Tenants {
		if err := txStore.CreateTenantImportWithIDTx(tx, t.ID, t.Name, t.UserOCID, t.TenancyOCID, t.Region, t.Fingerprint, t.KeyFile, t.Status, t.AccountStatus, t.HomeRegion, t.Subscribed); err != nil {
			return 0, 0, fmt.Errorf("restore tenant: %w", err)
		}
	}
	for _, i := range payload.Instances {
		if err := txStore.UpsertInstanceImportTx(tx, i.ID, i.TenantID, i.Name, i.OCID, i.Shape, i.State, i.PublicIP, i.PrivateIP, i.Region, i.AvailabilityDomain, i.FaultDomain, i.ImageID, i.SubnetID, i.DNSLastIP, i.OCPU, i.MemoryGB, i.BootVolumeGB); err != nil {
			return 0, 0, fmt.Errorf("restore instance: %w", err)
		}
	}
	for _, c := range payload.Config {
		if err := txStore.SetConfigTx(tx, c.Key, c.Value); err != nil {
			return 0, 0, fmt.Errorf("restore config: %w", err)
		}
	}
	// Invalidate all sessions minted before restore.
	if err := txStore.SetConfigTx(tx, "global_session_min_iat", strconv.FormatInt(time.Now().UnixNano(), 10)); err != nil {
		return 0, 0, fmt.Errorf("restore session cutoff: %w", err)
	}
	for _, u := range payload.Users {
		if err := txStore.CreateUserImportTx(tx, u.Username, u.PasswordHash, u.Role, u.MFASecret, u.Email, u.MFAEnabled); err != nil {
			return 0, 0, fmt.Errorf("restore user: %w", err)
		}
	}
	for i := range payload.CfCfgs {
		if err := txStore.CreateCfCfgImportTx(tx, &payload.CfCfgs[i]); err != nil {
			return 0, 0, fmt.Errorf("restore cf config: %w", err)
		}
	}
	for i := range payload.IpData {
		if err := txStore.CreateIpDataImportTx(tx, &payload.IpData[i]); err != nil {
			return 0, 0, fmt.Errorf("restore ip data: %w", err)
		}
	}
	for i := range payload.SSHKeys {
		k := payload.SSHKeys[i]
		if k.PrivateKey != "" {
			if payload.Version >= 2 {
				enc, encErr := encryptSSHPrivateKey(targetKey, []byte(k.PrivateKey))
				if encErr != nil {
					return 0, 0, fmt.Errorf("encrypt restored ssh key: %w", encErr)
				}
				k.PrivateKey = enc
			} else {
				if len(backupKey) != 32 {
					return 0, 0, fmt.Errorf("legacy backup ssh key %q missing valid backup encryption key", k.Name)
				}
				// Legacy v1 backups store ciphertext encrypted under backupKey.
				// Re-encrypt only when targetKey differs from backupKey.
				if !bytes.Equal(backupKey, targetKey) {
					plainKey, decErr := decryptSSHPrivateKey(backupKey, k.PrivateKey)
					if decErr != nil {
						return 0, 0, fmt.Errorf("decrypt legacy ssh key %q: %w", k.Name, decErr)
					}
					enc, encErr := encryptSSHPrivateKey(targetKey, plainKey)
					if encErr != nil {
						return 0, 0, fmt.Errorf("re-encrypt restored ssh key: %w", encErr)
					}
					k.PrivateKey = enc
				}
			}
		}
		if err := txStore.CreateSSHKeyImportTx(tx, &k); err != nil {
			return 0, 0, fmt.Errorf("restore ssh key: %w", err)
		}
	}
	for i := range payload.InstancePlans {
		if err := txStore.CreateInstancePlanImportTx(tx, &payload.InstancePlans[i]); err != nil {
			return 0, 0, fmt.Errorf("restore instance plan: %w", err)
		}
	}
	for i := range payload.StockAlerts {
		if err := txStore.CreateStockAlertImportTx(tx, &payload.StockAlerts[i]); err != nil {
			return 0, 0, fmt.Errorf("restore stock alert: %w", err)
		}
	}
	for i := range payload.Tasks {
		if err := txStore.CreateTaskImportTx(tx, &payload.Tasks[i]); err != nil {
			return 0, 0, fmt.Errorf("restore task: %w", err)
		}
	}
	for i := range payload.CreateTasks {
		if err := txStore.CreateCreateTaskTx(tx, &payload.CreateTasks[i]); err != nil {
			return 0, 0, fmt.Errorf("restore recurring task: %w", err)
		}
	}
	for i := range payload.DNGBindings {
		if err := txStore.CreateInstanceDNSBindingImportTx(tx, &payload.DNGBindings[i]); err != nil {
			return 0, 0, fmt.Errorf("restore dns binding: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit: %w", err)
	}
	// Commit succeeded — switch live store secret key FIRST, then reset and
	// reload the SSH encryption key cache so concurrent readers stay consistent.
	s.store.SetSecretKey(targetKey)
	s.resetSSHEncryptionKey()
	if _, err := s.getSSHEncryptionKey(); err != nil {
		log.Printf("[restore] reload ssh encryption key: %v", err)
	}
	// Cached enriched tenant responses refer to the pre-restore rows.
	s.clearTenantInfoCache()
	// Drop cached zone names and recent IP overrides from before restore.
	s.clearDNSCaches()
	// Restored config may enable MFA (or change the secret); refresh the
	// in-memory cache so login enforcement matches the restored DB instead
	// of the pre-restore state until restart.
	s.refreshMFACache()
	for i := range staged {
		if err := os.Rename(staged[i].tmp, staged[i].dst); err != nil {
			return 0, 0, fmt.Errorf("restore key file %s: %w", filepath.Base(staged[i].dst), err)
		}
		staged[i].tmp = ""
		oci.PurgePEMCache(staged[i].dst)
	}

	return len(payload.Tenants), len(payload.Instances), nil
}

func encrypt(plaintext []byte, password string) ([]byte, error) {
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, err
	}
	key := pbkdf2.Key([]byte(password), salt, 600000, 32, sha256.New)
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
	// format: salt + nonce + ciphertext
	out := make([]byte, 0, len(salt)+len(nonce)+len(plaintext)+16)
	out = append(out, salt...)
	out = append(out, nonce...)
	return gcm.Seal(out, nonce, plaintext, nil), nil
}

func decrypt(data []byte, password string) ([]byte, error) {
	const saltLen = 16
	if len(data) < saltLen+12 {
		return nil, fmt.Errorf("ciphertext too short")
	}
	salt := data[:saltLen]
	key := pbkdf2.Key([]byte(password), salt, 600000, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonceSize := gcm.NonceSize()
	if len(data) < saltLen+nonceSize {
		return nil, fmt.Errorf("ciphertext too short")
	}
	nonce := data[saltLen : saltLen+nonceSize]
	ciphertext := data[saltLen+nonceSize:]
	return gcm.Open(nil, nonce, ciphertext, nil)
}
