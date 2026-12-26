package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oracle/oci-go-sdk/v65/core"

	"github.com/viogus/oci-helper-go/internal/cloudflare"
	"github.com/viogus/oci-helper-go/internal/db"
	ociclient "github.com/viogus/oci-helper-go/internal/oci"
)

// --- cloudflare ---

func (s *Server) handleCloudflare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && !s.requireAdmin(w, r) {
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/cloudflare/")
	path = strings.TrimSuffix(path, "/")
	parts := strings.Split(path, "/")

	// Resolve token: use cfg_id query param or default config
	token := s.resolveCFToken(r)
	if token == "" {
		// Try the default cloudflare_token config
		var cfErr error
		token, cfErr = s.store.GetConfig("cloudflare_token")
		if cfErr != nil {
			log.Printf("[cloudflare] GetConfig cloudflare_token error: %v", cfErr)
		}
		if token == "" {
			jsonErr(w, "cloudflare not configured — set token or create a CF config")
			return
		}
	}
	cf := s.newCloudflareClient(token).WithContext(r.Context())

	switch {
	case path == "zones" && r.Method == http.MethodGet:
		zones, err := cf.ListZones()
		if err != nil {
			s.apiErr(w, r, "list zones: ", err)
			return
		}
		for _, z := range zones {
			s.cacheZoneName(z.ID, z.Name)
		}
		jsonOK(w, zones)

	case len(parts) == 2 && parts[1] == "records" && r.Method == http.MethodGet:
		zoneID := parts[0]
		if !validZoneID(zoneID) {
			jsonErr(w, "invalid zone id")
			return
		}
		records, err := cf.ListDNSRecords(zoneID)
		if err != nil {
			s.apiErr(w, r, "list records: ", err)
			return
		}
		jsonOK(w, records)

	case len(parts) == 2 && parts[1] == "records" && r.Method == http.MethodPost:
		zoneID := parts[0]
		if !validZoneID(zoneID) {
			jsonErr(w, "invalid zone id")
			return
		}
		var record cloudflare.DNSRecord
		if err := json.NewDecoder(r.Body).Decode(&record); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		created, err := cf.CreateDNSRecord(zoneID, record)
		if err != nil {
			s.apiErr(w, r, "create record: ", err)
			return
		}
		s.audit(0, "cloudflare:record:create", record.Name, r)
		jsonOK(w, created)

	case len(parts) == 3 && parts[1] == "records" && r.Method == http.MethodPut:
		zoneID, recordID := parts[0], parts[2]
		if !validZoneID(zoneID) {
			jsonErr(w, "invalid zone id")
			return
		}
		var record cloudflare.DNSRecord
		if err := json.NewDecoder(r.Body).Decode(&record); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		updated, err := cf.UpdateDNSRecord(zoneID, recordID, record)
		if err != nil {
			s.apiErr(w, r, "update record: ", err)
			return
		}
		s.audit(0, "cloudflare:record:update", record.Name, r)
		jsonOK(w, updated)

	case len(parts) == 3 && parts[1] == "records" && r.Method == http.MethodDelete:
		zoneID, recordID := parts[0], parts[2]
		if !validZoneID(zoneID) {
			jsonErr(w, "invalid zone id")
			return
		}
		if err := cf.DeleteDNSRecord(zoneID, recordID); err != nil {
			s.apiErr(w, r, "delete record: ", err)
			return
		}
		s.audit(0, "cloudflare:record:delete", recordID, r)
		jsonOK(w, map[string]string{"status": "ok"})

	case path == "update-ip" && r.Method == http.MethodPost:
		var req struct {
			ZoneID string `json:"zoneId"`
			Name   string `json:"name"`
			NewIP  string `json:"newIp"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		if !validZoneID(req.ZoneID) {
			jsonErr(w, "invalid zone id")
			return
		}
		s.dnsOpMu.Lock()
		fqdn, err := s.resolveCanonicalDNSName(cf, req.ZoneID, req.Name)
		if err == nil {
			err = cf.UpdateDNSRecordIPWithZone(req.ZoneID, s.cachedZoneName(req.ZoneID), fqdn, req.NewIP)
		}
		s.dnsOpMu.Unlock()
		if err != nil {
			s.apiErr(w, r, "update ip: ", err)
			return
		}
		s.audit(0, "cloudflare:ip:update", fqdn+" → "+maskIP(req.NewIP), r)
		jsonOK(w, map[string]string{"status": "ok"})

	default:
		jsonErr(w, "unknown cloudflare endpoint")
	}
}

func (s *Server) resolveCFToken(r *http.Request) string {
	cfgIDStr := r.URL.Query().Get("cfg_id")
	if cfgIDStr == "" {
		return ""
	}
	cfgID, err := strconv.ParseInt(cfgIDStr, 10, 64)
	if err != nil || cfgID <= 0 {
		return ""
	}
	cfg, err := s.store.GetCfCfg(int64(cfgID))
	if err != nil || cfg == nil || cfg.Token == "" {
		return ""
	}
	return cfg.Token
}

// ── CfCfg CRUD ────────────────────────────────────────────────────────

func (s *Server) handleCloudflareCfgs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && !s.requireAdmin(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := s.store.ListCfCfgs()
		if err != nil {
			s.apiErr(w, r, "list cf configs: ", err)
			return
		}
		if list == nil {
			list = []db.CfCfg{}
		}
		for i := range list {
			list[i] = maskCfCfg(list[i])
		}
		jsonOK(w, map[string]interface{}{"data": list})

	case http.MethodPost:
		var cfg db.CfCfg
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		if cfg.Name == "" {
			jsonErr(w, "name required")
			return
		}
		if cfg.ZoneID != "" && !validZoneID(cfg.ZoneID) {
			jsonErr(w, "invalid zone id")
			return
		}
		if err := s.store.CreateCfCfg(&cfg); err != nil {
			s.apiErr(w, r, "create cf config: ", err)
			return
		}
		s.audit(0, "cloudflare:cfg:create", cfg.Name, r)
		jsonOK(w, maskCfCfg(cfg))

	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

// maskCfCfg returns a copy of cfg with credential fields redacted for API
// responses, so list endpoints never leak Cloudflare tokens/API keys.
func maskCfCfg(cfg db.CfCfg) db.CfCfg {
	cfg.Token = maskSecret(cfg.Token)
	cfg.APIKey = maskSecret(cfg.APIKey)
	return cfg
}

func (s *Server) handleCloudflareCfgByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && !s.requireAdmin(w, r) {
		return
	}
	idStr := strings.TrimPrefix(r.URL.Path, "/api/cloudflare/cfgs/")
	idStr = strings.TrimSuffix(idStr, "/")
	id, err := parseInt64(idStr)
	if err != nil || id <= 0 {
		jsonErr(w, "invalid config id")
		return
	}

	switch r.Method {
	case http.MethodPut:
		// Partial update: omitted fields keep their current values, so an
		// edit that only touches e.g. zone_id no longer blanks token/email.
		var req struct {
			Name    *string `json:"name"`
			Token   *string `json:"token"`
			Email   *string `json:"email"`
			APIKey  *string `json:"apiKey"`
			ZoneID  *string `json:"zoneId"`
			Enabled *bool   `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		cur, gerr := s.store.GetCfCfg(id)
		if gerr != nil || cur == nil {
			jsonErr(w, "cf config not found")
			return
		}
		merged := *cur
		if req.Name != nil {
			merged.Name = *req.Name
		}
		if req.Token != nil {
			// Ignore a redacted round-trip value so a UI that shows the masked
			// token cannot overwrite the real one.
			if !strings.Contains(*req.Token, "***") {
				merged.Token = *req.Token
			}
		}
		if req.Email != nil {
			merged.Email = *req.Email
		}
		if req.APIKey != nil {
			if !strings.Contains(*req.APIKey, "***") {
				merged.APIKey = *req.APIKey
			}
		}
		if req.ZoneID != nil {
			merged.ZoneID = *req.ZoneID
		}
		if req.Enabled != nil {
			merged.Enabled = *req.Enabled
		}
		if merged.Name == "" {
			jsonErr(w, "name required")
			return
		}
		if merged.ZoneID != "" && !validZoneID(merged.ZoneID) {
			jsonErr(w, "invalid zone id")
			return
		}
		if err := s.store.UpdateCfCfg(&merged); err != nil {
			s.apiErr(w, r, "update cf config: ", err)
			return
		}
		s.audit(0, "cloudflare:cfg:update", merged.Name, r)
		fresh, _ := s.store.GetCfCfg(id)
		if fresh == nil {
			fresh = &merged
		}
		jsonOK(w, maskCfCfg(*fresh))

	case http.MethodDelete:
		if err := s.store.DeleteCfCfg(id); err != nil {
			s.apiErr(w, r, "delete cf config: ", err)
			return
		}
		s.audit(0, "cloudflare:cfg:delete", fmt.Sprintf("%d", id), r)
		jsonOK(w, map[string]string{"status": "ok"})

	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

// ── Instance DNS Binding CRUD ──────────────────────────────────────────

// handleDNSBindings lists or creates instance→DNS bindings.
// GET  /api/cloudflare/bindings           -> list all bindings (optionally ?instance_id=)
// POST /api/cloudflare/bindings           -> create a binding
func (s *Server) handleDNSBindings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && !s.requireAdmin(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		instanceID := r.URL.Query().Get("instance_id")
		list, err := s.store.ListInstanceDNSBindings(instanceID)
		if err != nil {
			s.apiErr(w, r, "list dns bindings: ", err)
			return
		}
		if list == nil {
			list = []db.InstanceDNSBinding{}
		}
		jsonOK(w, map[string]interface{}{"data": list})

	case http.MethodPost:
		var b db.InstanceDNSBinding
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		if b.InstanceID == "" {
			jsonErr(w, "instance_id required")
			return
		}
		// The binding must reference an instance that exists and belong to
		// that instance's tenant — a composite instance id already embeds the
		// tenant, so any mismatched tenant_id is rejected.
		inst, ierr := s.store.GetInstanceByID(b.InstanceID)
		if ierr != nil || inst == nil {
			jsonErr(w, "instance not found")
			return
		}
		if b.TenantID != 0 && b.TenantID != inst.TenantID {
			jsonErr(w, "tenant_id does not match the instance")
			return
		}
		b.TenantID = inst.TenantID
		if b.Name == "" {
			jsonErr(w, "name (DNS record name) required")
			return
		}
		if !validDNSName(b.Name) {
			jsonErr(w, "invalid DNS record name")
			return
		}
		if b.ZoneID == "" {
			jsonErr(w, "zone_id required")
			return
		}
		if !validZoneID(b.ZoneID) {
			jsonErr(w, "invalid zone id")
			return
		}
		if b.TTL == 0 {
			b.TTL = 120
		}
		if b.TTL != 1 && (b.TTL < 60 || b.TTL > 86400) {
			jsonErr(w, "ttl must be 1 (auto) or between 60 and 86400")
			return
		}
		if err := s.store.CreateInstanceDNSBinding(&b); err != nil {
			s.apiErr(w, r, "create dns binding: ", err)
			return
		}
		s.audit(b.TenantID, "cloudflare:binding:create", b.InstanceID+" -> "+b.Name, r)
		jsonOK(w, b)

	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

// handleDNSBindingByID updates or deletes a single binding.
// PUT    /api/cloudflare/bindings/{id}
// DELETE /api/cloudflare/bindings/{id}
func (s *Server) handleDNSBindingByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && !s.requireAdmin(w, r) {
		return
	}
	idStr := strings.TrimPrefix(r.URL.Path, "/api/cloudflare/bindings/")
	idStr = strings.TrimSuffix(idStr, "/")
	id, err := parseInt64(idStr)
	if err != nil || id <= 0 {
		jsonErr(w, "invalid binding id")
		return
	}

	switch r.Method {
	case http.MethodPut:
		// Pointer fields distinguish "field omitted" from an explicit zero
		// value (e.g. cfCfgId: 0 clears the config, enabled: false disables),
		// so partial updates never clobber the untouched columns.
		var req struct {
			InstanceID *string `json:"instanceId"`
			TenantID   *int64  `json:"tenantId"`
			Name       *string `json:"name"`
			CfCfgID    *int64  `json:"cfCfgId"`
			ZoneID     *string `json:"zoneId"`
			Proxied    *bool   `json:"proxied"`
			TTL        *int    `json:"ttl"`
			Enabled    *bool   `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		cur, gerr := s.store.GetInstanceDNSBinding(id)
		if gerr != nil || cur == nil {
			jsonErr(w, "binding not found")
			return
		}
		merged := *cur
		if req.InstanceID != nil {
			merged.InstanceID = *req.InstanceID
		}
		if req.TenantID != nil {
			merged.TenantID = *req.TenantID
		}
		if req.Name != nil {
			merged.Name = *req.Name
		}
		if req.CfCfgID != nil {
			merged.CfCfgID = *req.CfCfgID
		}
		if req.ZoneID != nil {
			merged.ZoneID = *req.ZoneID
		}
		if req.Proxied != nil {
			merged.Proxied = *req.Proxied
		}
		if req.TTL != nil {
			merged.TTL = *req.TTL
		}
		if req.Enabled != nil {
			merged.Enabled = *req.Enabled
		}
		inst, ierr := s.store.GetInstanceByID(merged.InstanceID)
		if ierr != nil || inst == nil {
			jsonErr(w, "instance not found")
			return
		}
		if merged.TenantID != 0 && merged.TenantID != inst.TenantID {
			jsonErr(w, "tenant_id does not match the instance")
			return
		}
		merged.TenantID = inst.TenantID
		if merged.Name == "" {
			jsonErr(w, "name (DNS record name) required")
			return
		}
		if !validDNSName(merged.Name) {
			jsonErr(w, "invalid DNS record name")
			return
		}
		if merged.ZoneID == "" {
			jsonErr(w, "zone_id required")
			return
		}
		if !validZoneID(merged.ZoneID) {
			jsonErr(w, "invalid zone id")
			return
		}
		if merged.TTL == 0 {
			merged.TTL = 120
		}
		if merged.TTL != 1 && (merged.TTL < 60 || merged.TTL > 86400) {
			jsonErr(w, "ttl must be 1 (auto) or between 60 and 86400")
			return
		}
		if err := s.store.UpdateInstanceDNSBinding(&merged); err != nil {
			s.apiErr(w, r, "update dns binding: ", err)
			return
		}
		s.audit(merged.TenantID, "cloudflare:binding:update", merged.InstanceID+" -> "+merged.Name, r)
		// Re-read so created_at/updated_at reflect the stored row.
		fresh, _ := s.store.GetInstanceDNSBinding(id)
		if fresh == nil {
			fresh = &merged
		}
		jsonOK(w, fresh)

	case http.MethodDelete:
		cur, _ := s.store.GetInstanceDNSBinding(id)
		if err := s.store.DeleteInstanceDNSBinding(id); err != nil {
			s.apiErr(w, r, "delete dns binding: ", err)
			return
		}
		tenantID := int64(0)
		if cur != nil {
			tenantID = cur.TenantID
		}
		s.audit(tenantID, "cloudflare:binding:delete", fmt.Sprintf("%d", id), r)
		jsonOK(w, map[string]string{"status": "ok"})

	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

// ── OCI Auto-Sync DNS ─────────────────────────────────────────────────

func (s *Server) handleCloudflareOCISync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TenantID    int64    `json:"tenant_id"`
		ZoneID      string   `json:"zone_id"`
		Domain      string   `json:"domain"`
		Action      string   `json:"action"` // add, remove, update
		CfgID       int64    `json:"cfg_id"`
		InstanceIDs []string `json:"instance_ids"` // optional: specific instances
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	if req.TenantID == 0 || req.ZoneID == "" {
		jsonErr(w, "tenant_id and zone_id required")
		return
	}
	if !validZoneID(req.ZoneID) {
		jsonErr(w, "invalid zone id")
		return
	}
	if req.Action != "add" && req.Action != "remove" && req.Action != "update" {
		jsonErr(w, "action must be add, remove, or update")
		return
	}

	// Resolve token
	var token string
	if req.CfgID > 0 {
		cfg, err := s.store.GetCfCfg(req.CfgID)
		if err != nil || cfg == nil {
			jsonErr(w, "cf config not found")
			return
		}
		token = cfg.Token
	} else {
		token, _ = s.store.GetConfig("cloudflare_token")
	}
	if token == "" {
		jsonErr(w, "cloudflare token not available")
		return
	}

	syncCtx, syncCancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer syncCancel()

	cf := s.newCloudflareClient(token).WithContext(syncCtx)
	tenant, err := s.store.GetTenant(req.TenantID)
	if err != nil || tenant == nil {
		jsonErr(w, "tenant not found")
		return
	}

	// Get instances (enforcing tenant ownership for caller-supplied IDs).
	var instances []db.Instance
	if len(req.InstanceIDs) > 0 {
		for _, id := range req.InstanceIDs {
			lookupID := compositeInstanceID(req.TenantID, id)
			inst, _ := s.store.GetInstanceByID(lookupID)
			if inst != nil && inst.TenantID == req.TenantID {
				instances = append(instances, *inst)
			}
		}
	} else {
		list, err := s.store.ListInstances(req.TenantID)
		if err != nil {
			s.apiErr(w, r, "list instances: ", err)
			return
		}
		instances = list
	}

	results := make([]map[string]interface{}, 0, len(instances))
	claimed := make(map[string]string)
	s.dnsOpMu.Lock()
	defer s.dnsOpMu.Unlock()

	var implicitRecords []cloudflare.DNSRecord
	implicitLoaded := false
	loadImplicitRecords := func() ([]cloudflare.DNSRecord, error) {
		if !implicitLoaded {
			recs, err := cf.ListDNSRecords(req.ZoneID)
			if err != nil {
				return nil, err
			}
			implicitRecords = recs
			implicitLoaded = true
		}
		return implicitRecords, nil
	}

	for _, inst := range instances {
		if inst.PublicIP == "" && req.Action != "remove" {
			continue
		}

		// If explicit bindings exist for this instance, operate on them
		// instead of the implicit name+domain convention.
		bindings, bErr := s.instanceBindings(inst.ID)
		if bErr == nil && len(bindings) > 0 {
			allOK := true
			skippedAny := false
			for _, b := range bindings {
				bindingCF, bZone, bErr := s.cloudflareClientFor(b.CfCfgID, b.ZoneID)
				if bErr != nil {
					allOK = false
					results = append(results, map[string]interface{}{
						"instance": inst.Name, "dns": b.Name, "action": "error", "error": bErr.Error(),
					})
					continue
				}
				bindingCF = bindingCF.WithContext(syncCtx)
				fqdn, zErr := s.resolveCanonicalDNSName(bindingCF, bZone, b.Name)
				if zErr != nil {
					allOK = false
					results = append(results, map[string]interface{}{
						"instance": inst.Name, "dns": b.Name, "action": "error", "error": zErr.Error(),
					})
					continue
				}
				claimKey := bZone + "|" + fqdn
				if req.Action == "remove" {
					recs, err := bindingCF.ListDNSRecords(bZone)
					if err != nil {
						allOK = false
						results = append(results, map[string]interface{}{
							"instance": inst.Name, "dns": fqdn, "action": "error", "error": err.Error(),
						})
						continue
					}
					deleted := 0
					var firstErr error
					for _, rec := range recs {
						if normalizeDNSName(rec.Name) == fqdn && strings.EqualFold(rec.Type, "A") {
							if err := bindingCF.DeleteDNSRecord(bZone, rec.ID); err != nil {
								if firstErr == nil {
									firstErr = err
								}
							} else {
								deleted++
							}
						}
					}
					if firstErr != nil {
						allOK = false
						results = append(results, map[string]interface{}{
							"instance": inst.Name, "dns": fqdn, "action": "error", "error": firstErr.Error(), "deleted": deleted,
						})
					} else if deleted == 0 {
						results = append(results, map[string]interface{}{
							"instance": inst.Name, "dns": fqdn, "action": "skip", "reason": "no matching record found",
						})
					} else {
						results = append(results, map[string]interface{}{
							"instance": inst.Name, "dns": fqdn, "action": "remove", "ip": inst.PublicIP, "deleted": deleted,
						})
					}
					continue
				}
				if owner, dup := claimed[claimKey]; dup && owner != inst.ID {
					allOK = false
					results = append(results, map[string]interface{}{
						"instance": inst.Name, "dns": fqdn, "action": "error", "error": "duplicate dns name already claimed",
					})
					continue
				}
				claimed[claimKey] = inst.ID
				if req.Action == "add" {
					recs, err := bindingCF.ListDNSRecords(bZone)
					if err != nil {
						allOK = false
						results = append(results, map[string]interface{}{
							"instance": inst.Name, "dns": fqdn, "action": "error", "error": err.Error(),
						})
						continue
					}
					aRecs, conflict := findARecordTargets(recs, fqdn)
					if conflict != "" {
						allOK = false
						results = append(results, map[string]interface{}{
							"instance": inst.Name, "dns": fqdn, "action": "error", "error": fmt.Sprintf("conflicting %s record already exists for %s", conflict, fqdn),
						})
						continue
					}
					if len(aRecs) > 0 {
						skippedAny = true
						results = append(results, map[string]interface{}{
							"instance": inst.Name, "dns": fqdn, "action": "skip", "reason": "record already exists",
						})
						continue
					}
				}
				entry := s.syncBindingToDNSWithCtx(syncCtx, inst, b)
				if entry["error"] != nil {
					allOK = false
				}
				if req.Action == "update" && entry["action"] == "create" {
					entry["action"] = "update"
				}
				results = append(results, entry)
			}
			if allOK && !skippedAny && (req.Action == "add" || req.Action == "update") {
				if serr := s.store.UpdateInstanceDNSIP(inst.ID, inst.PublicIP); serr != nil {
					log.Printf("[cloudflare:oci-sync] save last IP for %s: %v", inst.Name, serr)
				}
			}
			continue
		}

		rawName := buildImplicitDNSName(inst.Name, req.Domain)
		fqdn, zErr := s.resolveCanonicalDNSName(cf, req.ZoneID, rawName)
		if zErr != nil {
			results = append(results, map[string]interface{}{
				"instance": inst.Name,
				"ip":       inst.PublicIP,
				"dns":      rawName,
				"action":   "error",
				"error":    zErr.Error(),
			})
			continue
		}
		if req.Action != "remove" {
			claimKey := req.ZoneID + "|" + fqdn
			if owner, dup := claimed[claimKey]; dup && owner != inst.ID {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"action":   "error",
					"error":    "duplicate dns name already claimed",
				})
				continue
			}
			claimed[claimKey] = inst.ID
		}

		switch req.Action {
		case "add":
			// Check existing A records (and CNAME conflicts) to avoid duplicates.
			existing, err := loadImplicitRecords()
			if err != nil {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"action":   "error",
					"error":    err.Error(),
				})
				continue
			}
			aRecords, conflict := findARecordTargets(existing, fqdn)
			if conflict != "" {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"action":   "error",
					"error":    fmt.Sprintf("conflicting %s record already exists for %s", conflict, fqdn),
				})
				continue
			}
			if len(aRecords) > 0 {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"action":   "skip",
					"reason":   "record already exists",
				})
				continue
			}
			desired := cloudflare.DNSRecord{
				Type:    "A",
				Name:    fqdn,
				Content: inst.PublicIP,
				TTL:     120,
			}
			created, err := cf.CreateDNSRecord(req.ZoneID, desired)
			if err == nil {
				if created != nil {
					rec := *created
					if rec.Name == "" {
						rec.Name = fqdn
					}
					if rec.Type == "" {
						rec.Type = "A"
					}
					implicitRecords = append(implicitRecords, rec)
				} else {
					implicitRecords = append(implicitRecords, desired)
				}
				if serr := s.store.UpdateInstanceDNSIP(inst.ID, inst.PublicIP); serr != nil {
					log.Printf("[cloudflare:oci-sync] save last IP for %s: %v", inst.Name, serr)
				}
			}
			results = append(results, map[string]interface{}{
				"instance": inst.Name,
				"ip":       inst.PublicIP,
				"dns":      fqdn,
				"action":   "add",
				"error":    errStr(err),
			})

		case "remove":
			records, err := loadImplicitRecords()
			if err != nil {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"error":    err.Error(),
				})
				continue
			}
			deletedIDs := make(map[string]bool)
			deleted := 0
			var firstErr error
			for _, rec := range records {
				if normalizeDNSName(rec.Name) == fqdn && strings.EqualFold(rec.Type, "A") {
					if err := cf.DeleteDNSRecord(req.ZoneID, rec.ID); err != nil {
						if firstErr == nil {
							firstErr = err
						}
					} else {
						deletedIDs[rec.ID] = true
						deleted++
					}
				}
			}
			if deleted > 0 {
				kept := implicitRecords[:0]
				for _, rec := range implicitRecords {
					if !deletedIDs[rec.ID] {
						kept = append(kept, rec)
					}
				}
				implicitRecords = kept
			}
			if firstErr != nil {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"action":   "remove",
					"deleted":  deleted,
					"error":    firstErr.Error(),
				})
			} else if deleted == 0 {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"action":   "skip",
					"reason":   "no matching record found",
				})
			} else {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"action":   "remove",
					"deleted":  deleted,
				})
			}

		case "update":
			records, err := loadImplicitRecords()
			if err != nil {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"error":    err.Error(),
				})
				continue
			}
			aRecords, conflict := findARecordTargets(records, fqdn)
			if conflict != "" {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"error":    fmt.Sprintf("conflicting %s record already exists for %s", conflict, fqdn),
				})
				continue
			}
			if len(aRecords) == 0 {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"error":    fmt.Sprintf("dns record %s not found in zone %s", fqdn, req.ZoneID),
				})
				continue
			}
			res, err := reconcileARecordCtx(syncCtx, cf, req.ZoneID, implicitRecords, aRecordDesired{
				FQDN:    fqdn,
				IP:      inst.PublicIP,
				TTL:     120,
				Retries: 2,
			})
			implicitRecords = res.Records
			if err != nil {
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"error":    err.Error(),
				})
			} else {
				if serr := s.store.UpdateInstanceDNSIP(inst.ID, inst.PublicIP); serr != nil {
					log.Printf("[cloudflare:oci-sync] save last IP for %s: %v", inst.Name, serr)
				}
				results = append(results, map[string]interface{}{
					"instance": inst.Name,
					"ip":       inst.PublicIP,
					"dns":      fqdn,
					"action":   "update",
				})
			}
		}
	}

	s.audit(req.TenantID, "cloudflare:oci-sync", fmt.Sprintf("%s %d records", req.Action, len(results)), r)
	jsonOK(w, map[string]interface{}{"results": results})
}

func parseInt64(s string) (int64, error) {
	return strconv.ParseInt(s, 10, 64)
}

// dnsNameRe admits letters, digits and the DNS punctuation used in record
// names: dots (labels), hyphens, and underscores. The apex marker "@" is only
// allowed as the entire name (checked in validDNSName).
var dnsNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// validDNSName does a sanity check on a full DNS record name: total length
// ≤ 253, per-label length ≤ 63, no empty labels, no leading/trailing dots and
// no characters outside the ASCII hostname set. The apex name "@" is allowed.
func validDNSName(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	if s == "@" {
		return true
	}
	if !dnsNameRe.MatchString(s) || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
	}
	return true
}

func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type dnsIPOverride struct {
	ip string
	at time.Time
}

func normalizeDNSName(s string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(s), "."))
}

func buildImplicitDNSName(instName, domain string) string {
	name := strings.TrimRight(strings.TrimSpace(instName), ".")
	if name == "" {
		return ""
	}
	dom := strings.TrimRight(strings.TrimSpace(domain), ".")
	if dom == "" {
		return name
	}
	if name == "@" {
		return dom
	}
	lowerName := strings.ToLower(name)
	lowerDom := strings.ToLower(dom)
	if lowerName == lowerDom || strings.HasSuffix(lowerName, "."+lowerDom) {
		return name
	}
	return name + "." + dom
}

func compositeInstanceID(tenantID int64, instanceID string) string {
	if instanceID != "" && !strings.Contains(instanceID, ":") && tenantID > 0 {
		return fmt.Sprintf("%d:%s", tenantID, instanceID)
	}
	return instanceID
}

func (s *Server) newCloudflareClient(token string) *cloudflare.Client {
	return cloudflare.NewWithBaseURL(token, s.cfBaseURL)
}

func validZoneID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func (s *Server) clearDNSCaches() {
	s.cfZoneNamesMu.Lock()
	s.cfZoneNames = make(map[string]string)
	s.cfZoneNamesMu.Unlock()

	s.dnsOverridesMu.Lock()
	s.dnsIPOverrides = make(map[string]dnsIPOverride)
	s.dnsOverridesMu.Unlock()
}

func (s *Server) cachedZoneName(zoneID string) string {
	if zoneID == "" {
		return ""
	}
	s.cfZoneNamesMu.RLock()
	defer s.cfZoneNamesMu.RUnlock()
	if s.cfZoneNames == nil {
		return ""
	}
	return s.cfZoneNames[zoneID]
}

func (s *Server) cacheZoneName(zoneID, zoneName string) {
	if zoneID == "" {
		return
	}
	norm := normalizeDNSName(zoneName)
	if norm == "" {
		return
	}
	s.cfZoneNamesMu.Lock()
	if s.cfZoneNames == nil {
		s.cfZoneNames = make(map[string]string)
	}
	s.cfZoneNames[zoneID] = norm
	s.cfZoneNamesMu.Unlock()
}

func (s *Server) resolveCanonicalDNSName(cf *cloudflare.Client, zoneID, name string) (string, error) {
	trimmed := normalizeDNSName(name)
	if trimmed == "" {
		return "", fmt.Errorf("dns record name required")
	}
	zoneName := s.cachedZoneName(zoneID)
	if zoneName == "" && zoneID != "" {
		z, err := cf.GetZone(zoneID)
		if err != nil {
			if trimmed == "@" || !strings.Contains(trimmed, ".") {
				return "", fmt.Errorf("resolve zone %s for %q: %w", zoneID, name, err)
			}
			log.Printf("[cloudflare] get zone %s failed for %q, falling back to literal name: %v", zoneID, name, err)
		} else if z != nil && z.Name != "" {
			zoneName = normalizeDNSName(z.Name)
			s.cacheZoneName(zoneID, zoneName)
		}
	}
	return cloudflare.CanonicalDNSName(trimmed, zoneName), nil
}

const dnsIPOverrideTTL = 5 * time.Minute

func (s *Server) recordChangedIP(instanceID, newIP string) {
	if instanceID == "" || newIP == "" {
		return
	}
	now := time.Now()
	s.dnsOverridesMu.Lock()
	if s.dnsIPOverrides == nil {
		s.dnsIPOverrides = make(map[string]dnsIPOverride)
	}
	for id, ov := range s.dnsIPOverrides {
		if now.Sub(ov.at) > dnsIPOverrideTTL {
			delete(s.dnsIPOverrides, id)
		}
	}
	s.dnsIPOverrides[instanceID] = dnsIPOverride{ip: newIP, at: now}
	s.dnsOverridesMu.Unlock()
}

// applyRecentIPOverridesLocked overlays any ChangeInstanceIP result recorded
// at or after cycleStartedAt onto the resolved live instance list so an
// in-flight auto-sync cycle cannot revert DNS to a pre-swap IP.
func (s *Server) applyRecentIPOverridesLocked(allInstances, resolved []db.Instance, cycleStartedAt time.Time) []db.Instance {
	s.dnsOverridesMu.Lock()
	defer s.dnsOverridesMu.Unlock()
	if len(s.dnsIPOverrides) == 0 {
		return resolved
	}
	now := time.Now()
	for id, ov := range s.dnsIPOverrides {
		if now.Sub(ov.at) > dnsIPOverrideTTL {
			delete(s.dnsIPOverrides, id)
		}
	}
	if len(s.dnsIPOverrides) == 0 {
		return resolved
	}

	out := make([]db.Instance, len(resolved))
	copy(out, resolved)
	seen := make(map[string]bool, len(out))
	for i := range out {
		seen[out[i].ID] = true
		if ov, ok := s.dnsIPOverrides[out[i].ID]; ok && !ov.at.Before(cycleStartedAt) {
			out[i].PublicIP = ov.ip
		}
	}
	for _, inst := range allInstances {
		if seen[inst.ID] {
			continue
		}
		if ov, ok := s.dnsIPOverrides[inst.ID]; ok && !ov.at.Before(cycleStartedAt) {
			inst.PublicIP = ov.ip
			out = append(out, inst)
			seen[inst.ID] = true
		}
	}
	return out
}

func (s *Server) triggerDNSAutoSync() {
	if s.dnsAutoSyncTrigger == nil {
		return
	}
	select {
	case s.dnsAutoSyncTrigger <- struct{}{}:
	default:
	}
}

// updateCfDNSAfterChangeIP mirrors the Java change-IP flow's optional
// Cloudflare DNS update. If the instance has one or more explicit DNS
// bindings, it updates each of them to point at the new public IP. Otherwise
// it falls back to the legacy prefix.domain convention: an explicit domain
// argument wins, and when it is empty the CfCfg name is used as the suffix
// (legacy behaviour — the config name doubled as the domain).
func (s *Server) updateCfDNSAfterChangeIP(tenantID, cfgID int64, instanceID, prefix, domain, newIP string, proxied *bool, ttl int, remark string) error {
	s.dnsOpMu.Lock()
	defer s.dnsOpMu.Unlock()

	parentCtx := s.stopCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	cfCtx, cfCancel := context.WithTimeout(parentCtx, 60*time.Second)
	defer cfCancel()

	compID := compositeInstanceID(tenantID, instanceID)

	// Prefer explicit per-instance bindings, if any.
	if compID != "" {
		bindings, _ := s.instanceBindings(compID)
		if len(bindings) > 0 {
			var lastErr error
			for _, b := range bindings {
				inst := db.Instance{ID: compID, Name: prefix, PublicIP: newIP}
				entry := s.syncBindingToDNSWithCtx(cfCtx, inst, b)
				if entry["error"] != nil {
					lastErr = fmt.Errorf("update %s -> %s: %v", compID, b.Name, entry["error"])
					log.Printf("[change-ip] binding %s -> %s: %v", compID, b.Name, entry["error"])
				}
			}
			if lastErr != nil {
				return lastErr
			}
			if err := s.store.UpdateInstanceDNSIP(compID, newIP); err != nil {
				log.Printf("[change-ip] save last IP for %s: %v", compID, err)
			}
			return nil
		}
	}

	cfg, err := s.store.GetCfCfg(cfgID)
	if err != nil || cfg == nil || cfg.Token == "" {
		return fmt.Errorf("cloudflare config not found")
	}
	trimmedPrefix := strings.TrimSpace(prefix)
	if trimmedPrefix == "" || cfg.ZoneID == "" {
		return fmt.Errorf("domain prefix and zone required")
	}
	rawName := trimmedPrefix
	if trimmedPrefix == "@" {
		if strings.TrimSpace(domain) != "" {
			rawName = strings.TrimSpace(domain)
		}
	} else {
		suffix := strings.TrimSpace(domain)
		if suffix == "" && strings.Contains(cfg.Name, ".") {
			suffix = cfg.Name // legacy: config name doubles as the domain suffix only when it looks like a domain
		}
		if suffix != "" {
			rawName = buildImplicitDNSName(trimmedPrefix, suffix)
		}
	}

	cf := s.newCloudflareClient(cfg.Token).WithContext(cfCtx)
	fqdn, err := s.resolveCanonicalDNSName(cf, cfg.ZoneID, rawName)
	if err != nil {
		return err
	}
	records, err := cf.ListDNSRecords(cfg.ZoneID)
	if err != nil {
		return err
	}
	_, err = reconcileARecordCtx(cfCtx, cf, cfg.ZoneID, records, aRecordDesired{
		FQDN:    fqdn,
		IP:      newIP,
		Proxied: proxied,
		TTL:     ttl,
		Comment: remark,
		Retries: 2,
	})
	if err == nil && compID != "" {
		if serr := s.store.UpdateInstanceDNSIP(compID, newIP); serr != nil {
			log.Printf("[change-ip] save last IP for %s: %v", compID, serr)
		}
	}
	return err
}

// ── DNS Auto-Sync Monitor ───────────────────────────────────────────────

// cloudflareClientFor resolves a Cloudflare client for a binding/config ID.
// If cfgID > 0 it looks up a named CfCfg; otherwise it falls back to the
// global cloudflare_token config. Returns a nil client and the zone ID only
// when a token is available.
func (s *Server) cloudflareClientFor(cfgID int64, fallbackZone string) (*cloudflare.Client, string, error) {
	var token string
	cfg, err := s.store.GetCfCfg(cfgID)
	if err == nil && cfg != nil && cfg.Token != "" {
		token = cfg.Token
	}
	if token == "" {
		token, _ = s.store.GetConfig("cloudflare_token")
	}
	if token == "" {
		return nil, "", fmt.Errorf("no cloudflare token available")
	}
	// The caller's explicit zone (from a binding) takes precedence over the
	// named config's own zone, so bindings can target a different zone than
	// the config's default.
	zone := fallbackZone
	if zone == "" && cfg != nil {
		zone = cfg.ZoneID
	}
	return s.newCloudflareClient(token), zone, nil
}

// instanceBindings returns bindings for an instance (only enabled ones),
// paged directly from the store.
func (s *Server) instanceBindings(instanceID string) ([]db.InstanceDNSBinding, error) {
	list, err := s.store.ListInstanceDNSBindings(instanceID)
	if err != nil {
		return nil, err
	}
	out := list[:0]
	for _, b := range list {
		if b.Enabled && b.Name != "" {
			out = append(out, b)
		}
	}
	return out, nil
}

// dnsAutoSyncState holds runtime state for the background DNS auto-sync monitor.
type dnsAutoSyncState struct {
	mu          sync.Mutex
	lastRun     time.Time
	lastResults []map[string]interface{}
	running     bool
}

// startDNSAutoSync runs the background DNS auto-sync monitor in a goroutine.
// It polls every 60 seconds, checks dns_auto_sync_enabled config, and updates
// Cloudflare DNS records when public IPs change.
func (s *Server) startDNSAutoSync() {
	log.Println("[dns-auto-sync] monitor started")
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopping:
			log.Println("[dns-auto-sync] monitor stopped")
			return
		case <-ticker.C:
			s.runDNSAutoSync()
		case <-s.dnsAutoSyncTrigger:
			s.runDNSAutoSync()
		}
	}
}

// runDNSAutoSync performs one cycle of the auto-sync: reads config, fetches
// all instances with public IPs, and creates or updates Cloudflare DNS records
// when an IP has changed since the last sync.
func (s *Server) runDNSAutoSync() {
	s.dnsSyncState.mu.Lock()
	if s.dnsSyncState.running {
		s.dnsSyncState.mu.Unlock()
		return // prevent overlapping runs
	}
	s.dnsSyncState.running = true
	s.dnsSyncState.mu.Unlock()

	defer func() {
		if r := recover(); r != nil {
			log.Printf("[dns-auto-sync] panic: %v", r)
		}
		s.dnsSyncState.mu.Lock()
		s.dnsSyncState.running = false
		s.dnsSyncState.lastRun = time.Now()
		s.dnsSyncState.mu.Unlock()
	}()

	enabled, _ := s.store.GetConfig("dns_auto_sync_enabled")
	if enabled != "true" {
		return
	}

	// Get ALL instances across all tenants.
	instances, err := s.store.ListInstances(0) // tenantID=0 means all
	if err != nil {
		log.Printf("[dns-auto-sync] list instances: %v", err)
		return
	}

	// Ask OCI for each instance's current public IP before reconciling. The
	// stored instances.public_ip is only as fresh as the last full sync (it can
	// be months old), and pointing records at it is what turns this loop into a
	// "keep the wrong record alive" loop: it would enforce "record == row"
	// instead of "record == reality", and restore a dead IP every time the
	// record was deleted. Instances whose live IP cannot be read are dropped
	// here so neither phase touches their DNS with a stale value.
	allInstances := instances
	storedIPs := make(map[string]string, len(allInstances))
	for _, inst := range allInstances {
		storedIPs[inst.ID] = inst.PublicIP
	}
	parentCtx := s.stopCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	cycleStartedAt := time.Now()
	ctx, cancel := context.WithTimeout(parentCtx, 90*time.Second)
	resolved := s.resolveLivePublicIPs(ctx, allInstances)
	cancel()

	zoneID, _ := s.store.GetConfig("dns_auto_sync_zone_id")
	domain, _ := s.store.GetConfig("dns_auto_sync_domain")
	cfgIDStr, _ := s.store.GetConfig("dns_auto_sync_cfg_id")

	// Resolve the named CF config (if any): its token is preferred over the
	// global cloudflare_token, and its zone falls back when no global
	// dns_auto_sync_zone_id is set.
	var autoCfg *db.CfCfg
	if cfgID, err := strconv.ParseInt(cfgIDStr, 10, 64); err == nil && cfgID > 0 {
		if cfg, cfgErr := s.store.GetCfCfg(cfgID); cfgErr == nil && cfg != nil && cfg.Token != "" {
			autoCfg = cfg
		}
	}
	if zoneID == "" && autoCfg != nil {
		zoneID = autoCfg.ZoneID
	}

	var results []map[string]interface{}
	func() {
		s.dnsOpMu.Lock()
		defer s.dnsOpMu.Unlock()

		cfCtx, cfCancel := context.WithTimeout(parentCtx, 60*time.Second)
		defer cfCancel()

		instances = s.applyRecentIPOverridesLocked(allInstances, resolved, cycleStartedAt)
		for _, inst := range instances {
			if inst.PublicIP != "" && inst.PublicIP != storedIPs[inst.ID] && s.store != nil {
				if err := s.store.UpdateInstancePublicIP(inst.ID, inst.PublicIP); err != nil {
					log.Printf("[dns-auto-sync] update public_ip for %s: %v", inst.Name, err)
				}
			}
		}

		claimed := make(map[string]string)

		// ── Phase 1: explicit per-instance bindings ───────────────────
		// Each binding carries its own CF config + zone, so reconciling it must
		// not depend on the global dns_auto_sync_zone_id — otherwise bindings
		// are silently never created when that global zone is left unset.
		results = append(results, s.reconcileExplicitBindingsWithClaimed(cfCtx, instances, claimed)...)

		// ── Phase 2: implicit "instance name + global domain" convention ──
		// Requires a global zone + token. Without them only the explicit
		// bindings (Phase 1) are reconciled — a skip here, never an early
		// return, otherwise bindings would never be created when the global
		// zone is left unset.
		if zoneID == "" {
			log.Println("[dns-auto-sync] zone_id not configured; explicit bindings synced, implicit sync skipped")
			return
		}
		token := ""
		if autoCfg != nil {
			token = autoCfg.Token
		}
		if token == "" {
			token, _ = s.store.GetConfig("cloudflare_token")
		}
		if token == "" {
			log.Println("[dns-auto-sync] no Cloudflare token configured; implicit sync skipped")
			return
		}
		results = append(results, s.syncImplicitDNSWithClaimed(cfCtx, instances, zoneID, domain, token, claimed)...)
	}()

	// Save last sync time and results summary.
	s.setConfig("dns_auto_sync_last_time", time.Now().UTC().Format(time.RFC3339))
	if len(results) > 0 {
		summary, _ := json.Marshal(results)
		s.setConfig("dns_auto_sync_last_results", string(summary))
	}

	s.dnsSyncState.mu.Lock()
	s.dnsSyncState.lastResults = results
	s.dnsSyncState.mu.Unlock()
}

// resolveLivePublicIPs returns the instances with PublicIP replaced by the
// address OCI reports for their VNIC right now.
//
// This is the input side of a DDNS loop, and getting it wrong is subtle: as long
// as the loop compares a stored IP against another stored IP, a wrong row is not
// merely stale, it is authoritative — the loop will faithfully recreate a dead
// record after every deletion. Reading the live address makes staleness
// impossible by construction, so no freshness threshold is needed.
//
// Instances whose live IP cannot be determined (OCI error, no VNIC, no public
// IP) are omitted: not writing DNS is the only safe outcome there, and falling
// back to the stored value would reinstate the very bug this fixes. The guard
// therefore sits on the API call, not on the age of the data.
func (s *Server) resolveLivePublicIPs(ctx context.Context, instances []db.Instance) []db.Instance {
	tenants := make(map[int64]*db.Tenant)        // nil value = tenant unavailable
	clients := make(map[int64]*ociclient.Client) // nil value = client unavailable
	out := make([]db.Instance, 0, len(instances))

	for _, inst := range instances {
		if strings.EqualFold(inst.State, "TERMINATED") || strings.EqualFold(inst.State, "TERMINATING") {
			continue
		}
		tenant, ok := tenants[inst.TenantID]
		if !ok {
			t, err := s.store.GetTenant(inst.TenantID)
			if err != nil || t == nil {
				log.Printf("[dns-auto-sync] tenant %d unavailable, its instances skipped: %v", inst.TenantID, err)
			}
			tenant = t
			tenants[inst.TenantID] = tenant
		}
		if tenant == nil {
			continue
		}

		client, ok := clients[inst.TenantID]
		if !ok {
			c, err := s.clientFor(tenant)
			if err != nil {
				log.Printf("[dns-auto-sync] tenant %s oci client: %v", tenant.Name, err)
			}
			client = c
			clients[inst.TenantID] = client
		}
		if client == nil {
			continue
		}

		// Switching region does not touch the network (it only rewrites the
		// SDK endpoints), but it is not safe against concurrent use of the same
		// client — keep this loop sequential. Always reset to tenant.Region
		// when inst.Region is empty so a prior extra-region instance never
		// leaks its region onto subsequent instances.
		region := inst.Region
		if region == "" {
			region = tenant.Region
		}
		if region != "" {
			client.SetRegion(region)
		}

		vnics, err := client.GetInstanceVNICs(ctx, tenant.TenancyOCID, bareOCID(inst.OCID))
		live, ok := applyLivePublicIP(inst, vnics, err)
		if !ok {
			if err != nil {
				log.Printf("[dns-auto-sync] %s: no live IP from OCI, record left untouched: %v", inst.Name, err)
			} else {
				log.Printf("[dns-auto-sync] %s: VNIC has no public IP, record left untouched", inst.Name)
			}
			continue
		}
		if live.PublicIP != inst.PublicIP {
			log.Printf("[dns-auto-sync] %s: stored IP %q is outdated, OCI reports %s", inst.Name, inst.PublicIP, live.PublicIP)
		}
		out = append(out, live)
	}
	return out
}

// applyLivePublicIP overwrites inst.PublicIP with the address its VNIC holds
// right now. ok is false when the reading cannot be trusted — the lookup failed
// or no VNIC holds a public IP — in which case the caller must leave DNS alone
// rather than fall back to the stored instances.public_ip.
func applyLivePublicIP(inst db.Instance, vnics []core.Vnic, err error) (db.Instance, bool) {
	if err != nil || len(vnics) == 0 {
		return inst, false
	}
	for _, v := range vnics {
		if v.PublicIp != nil && *v.PublicIp != "" {
			inst.PublicIP = *v.PublicIp
			return inst, true
		}
	}
	return inst, false
}

type aRecordDesired struct {
	FQDN    string
	IP      string
	Proxied *bool
	TTL     int
	Comment string
	Retries int
}

type reconcileResult struct {
	Action  string
	Deleted int
	Created *cloudflare.DNSRecord
	Updated *cloudflare.DNSRecord
	Records []cloudflare.DNSRecord
}

func effectiveARecordTTL(proxied *bool, requestedTTL int, existingProxied *bool) int {
	ttl := requestedTTL
	if ttl == 0 {
		ttl = 120
	}
	if proxied != nil {
		if *proxied {
			return 1
		}
		return ttl
	}
	if existingProxied != nil && *existingProxied {
		return 1
	}
	return ttl
}

// reconcileARecord ensures zoneID has a single A record for want.FQDN pointing
// at want.IP without disturbing coexisting non-CNAME records (AAAA/TXT/MX/...).
// Pre-existing duplicate A records are cleaned up only after a keeper record
// carries want.IP; when one of the duplicates already carries want.IP, it is
// kept as-is to avoid Cloudflare error 81058 ("identical record already exists").
func retrySleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func reconcileARecord(cf *cloudflare.Client, zoneID string, records []cloudflare.DNSRecord, want aRecordDesired) (reconcileResult, error) {
	return reconcileARecordCtx(context.Background(), cf, zoneID, records, want)
}

func reconcileARecordCtx(ctx context.Context, cf *cloudflare.Client, zoneID string, records []cloudflare.DNSRecord, want aRecordDesired) (reconcileResult, error) {
	aRecords, conflict := findARecordTargets(records, want.FQDN)
	if conflict != "" {
		return reconcileResult{Action: "error", Records: records}, fmt.Errorf("conflicting %s record already exists for %s", conflict, want.FQDN)
	}
	maxAttempts := want.Retries
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	if len(aRecords) == 0 {
		desired := cloudflare.DNSRecord{
			Type:    "A",
			Name:    want.FQDN,
			Content: want.IP,
			Proxied: want.Proxied,
			TTL:     effectiveARecordTTL(want.Proxied, want.TTL, nil),
			Comment: want.Comment,
		}
		var created *cloudflare.DNSRecord
		var err error
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			created, err = cf.CreateDNSRecord(zoneID, desired)
			if err == nil || !cloudflare.IsRetryable(err) {
				break
			}
			if attempt < maxAttempts {
				if serr := retrySleepCtx(ctx, 300*time.Millisecond); serr != nil {
					return reconcileResult{Action: "create", Records: records}, serr
				}
			}
		}
		out := make([]cloudflare.DNSRecord, len(records), len(records)+1)
		copy(out, records)
		if err == nil {
			if created != nil {
				rec := *created
				if rec.Name == "" {
					rec.Name = want.FQDN
				}
				if rec.Type == "" {
					rec.Type = "A"
				}
				out = append(out, rec)
			} else {
				out = append(out, desired)
			}
		}
		return reconcileResult{Action: "create", Created: created, Records: out}, err
	}

	keeperIdx := -1
	for i, r := range aRecords {
		if r.Content == want.IP {
			keeperIdx = i
			break
		}
	}

	var updated *cloudflare.DNSRecord
	var keeper cloudflare.DNSRecord
	patched := false

	if keeperIdx >= 0 {
		keeper = aRecords[keeperIdx]
		proxiedChanged := want.Proxied != nil && (keeper.Proxied != nil && *keeper.Proxied) != *want.Proxied
		effProxied := keeper.Proxied != nil && *keeper.Proxied
		if want.Proxied != nil {
			effProxied = *want.Proxied
		}
		ttlChanged := !effProxied && want.TTL > 0 && keeper.TTL != want.TTL
		commentChanged := want.Comment != "" && keeper.Comment != want.Comment
		needsMetaUpdate := proxiedChanged || ttlChanged || commentChanged
		if !needsMetaUpdate && len(aRecords) == 1 {
			return reconcileResult{Action: "skip", Records: records}, nil
		}
		if needsMetaUpdate {
			proxied := want.Proxied
			if proxied == nil {
				proxied = keeper.Proxied
			}
			reqTTL := want.TTL
			if reqTTL == 0 && keeper.TTL > 0 {
				reqTTL = keeper.TTL
			}
			comment := want.Comment
			if comment == "" {
				comment = keeper.Comment
			}
			patch := cloudflare.DNSRecord{
				Type:    "A",
				Name:    want.FQDN,
				Content: want.IP,
				Proxied: proxied,
				TTL:     effectiveARecordTTL(proxied, reqTTL, keeper.Proxied),
				Comment: comment,
			}
			var err error
			for attempt := 1; attempt <= maxAttempts; attempt++ {
				updated, err = cf.UpdateDNSRecord(zoneID, keeper.ID, patch)
				if err == nil || !cloudflare.IsRetryable(err) {
					break
				}
				if attempt < maxAttempts {
					if serr := retrySleepCtx(ctx, 300*time.Millisecond); serr != nil {
						return reconcileResult{Action: "update", Records: records}, serr
					}
				}
			}
			if err != nil {
				return reconcileResult{Action: "update", Records: records}, err
			}
			patched = true
			if updated != nil {
				keeper = *updated
				if keeper.Name == "" {
					keeper.Name = want.FQDN
				}
				if keeper.Type == "" {
					keeper.Type = "A"
				}
			} else {
				patch.ID = keeper.ID
				keeper = patch
			}
		}
	} else {
		keeperIdx = 0
		keeper = aRecords[0]
		proxied := want.Proxied
		if proxied == nil {
			proxied = keeper.Proxied
		}
		reqTTL := want.TTL
		if reqTTL == 0 && keeper.TTL > 0 {
			reqTTL = keeper.TTL
		}
		comment := want.Comment
		if comment == "" {
			comment = keeper.Comment
		}
		patch := cloudflare.DNSRecord{
			Type:    "A",
			Name:    want.FQDN,
			Content: want.IP,
			Proxied: proxied,
			TTL:     effectiveARecordTTL(proxied, reqTTL, keeper.Proxied),
			Comment: comment,
		}
		var err error
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			updated, err = cf.UpdateDNSRecord(zoneID, keeper.ID, patch)
			if err == nil || !cloudflare.IsRetryable(err) {
				break
			}
			if attempt < maxAttempts {
				if serr := retrySleepCtx(ctx, 300*time.Millisecond); serr != nil {
					return reconcileResult{Action: "update", Records: records}, serr
				}
			}
		}
		if err != nil {
			return reconcileResult{Action: "update", Records: records}, err
		}
		patched = true
		if updated != nil {
			keeper = *updated
			if keeper.Name == "" {
				keeper.Name = want.FQDN
			}
			if keeper.Type == "" {
				keeper.Type = "A"
			}
		} else {
			patch.ID = keeper.ID
			keeper = patch
		}
	}

	deletedIDs := make(map[string]bool)
	deleted := 0
	var delErr error
delLoop:
	for i, r := range aRecords {
		if i == keeperIdx {
			continue
		}
		if ctx.Err() != nil {
			if delErr == nil {
				delErr = ctx.Err()
			}
			break
		}
		var err error
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			err = cf.DeleteDNSRecord(zoneID, r.ID)
			if err == nil || !cloudflare.IsRetryable(err) {
				break
			}
			if attempt < maxAttempts {
				if serr := retrySleepCtx(ctx, 300*time.Millisecond); serr != nil {
					if delErr == nil {
						delErr = serr
					}
					break delLoop
				}
			}
		}
		if err != nil {
			if delErr == nil {
				delErr = err
			}
			continue
		}
		deletedIDs[r.ID] = true
		deleted++
	}

	out := make([]cloudflare.DNSRecord, 0, len(records)-deleted)
	for _, r := range records {
		if deletedIDs[r.ID] {
			continue
		}
		if patched && r.ID == keeper.ID {
			out = append(out, keeper)
			continue
		}
		out = append(out, r)
	}
	return reconcileResult{
		Action:  "update",
		Deleted: deleted,
		Updated: updated,
		Records: out,
	}, delErr
}

// syncImplicitDNS reconciles instances without explicit bindings against the
// global zone using the legacy "instance name [+ domain]" convention. Returns
// per-instance result entries (update/create/error).
func (s *Server) syncImplicitDNS(instances []db.Instance, zoneID, domain, token string) []map[string]interface{} {
	return s.syncImplicitDNSWithCtx(context.Background(), instances, zoneID, domain, token)
}

func (s *Server) syncImplicitDNSWithCtx(ctx context.Context, instances []db.Instance, zoneID, domain, token string) []map[string]interface{} {
	return s.syncImplicitDNSWithClaimed(ctx, instances, zoneID, domain, token, make(map[string]string))
}

func (s *Server) syncImplicitDNSWithClaimed(ctx context.Context, instances []db.Instance, zoneID, domain, token string, claimed map[string]string) []map[string]interface{} {
	cf := s.newCloudflareClient(token).WithContext(ctx)
	existingRecords, err := cf.ListDNSRecords(zoneID)
	if err != nil {
		log.Printf("[dns-auto-sync] list dns records: %v", err)
		return nil
	}

	var results []map[string]interface{}

	for _, inst := range instances {
		if inst.PublicIP == "" {
			continue
		}
		// Instances with explicit bindings were reconciled in Phase 1.
		bindings, bErr := s.instanceBindings(inst.ID)
		if bErr == nil && len(bindings) > 0 {
			continue
		}

		// Build DNS name: instance name + optional domain suffix, then resolve
		// against the zone so relative names match Cloudflare's FQDN records.
		rawName := buildImplicitDNSName(inst.Name, domain)
		fqdn, zErr := s.resolveCanonicalDNSName(cf, zoneID, rawName)
		if zErr != nil {
			log.Printf("[dns-auto-sync] resolve %s: %v", rawName, zErr)
			results = append(results, map[string]interface{}{
				"instance": inst.Name,
				"dns":      rawName,
				"ip":       inst.PublicIP,
				"action":   "error",
				"error":    zErr.Error(),
			})
			continue
		}
		claimKey := zoneID + "|" + fqdn
		if owner, dup := claimed[claimKey]; dup && owner != inst.ID {
			log.Printf("[dns-auto-sync] skipping %s: %s already claimed by %s", inst.Name, fqdn, owner)
			results = append(results, map[string]interface{}{
				"instance": inst.Name,
				"dns":      fqdn,
				"ip":       inst.PublicIP,
				"action":   "error",
				"error":    fmt.Sprintf("duplicate dns name %s already claimed by instance %s", fqdn, owner),
			})
			continue
		}
		claimed[claimKey] = inst.ID

		lastIP := inst.DNSLastIP
		res, err := reconcileARecordCtx(ctx, cf, zoneID, existingRecords, aRecordDesired{
			FQDN:    fqdn,
			IP:      inst.PublicIP,
			TTL:     120,
			Retries: 1,
		})
		existingRecords = res.Records

		if err != nil {
			log.Printf("[dns-auto-sync] %s %s: %v", res.Action, inst.Name, err)
			entry := map[string]interface{}{
				"instance": inst.Name,
				"dns":      fqdn,
				"ip":       inst.PublicIP,
				"action":   res.Action,
				"error":    err.Error(),
			}
			if res.Deleted > 0 {
				entry["deleted_duplicates"] = res.Deleted
			}
			results = append(results, entry)
			continue
		}

		if res.Action == "skip" {
			if inst.DNSLastIP != inst.PublicIP {
				if err := s.store.UpdateInstanceDNSIP(inst.ID, inst.PublicIP); err != nil {
					log.Printf("[dns-auto-sync] save last IP for %s: %v", inst.Name, err)
				}
			}
			continue
		}

		if res.Action == "create" {
			log.Printf("[dns-auto-sync] %s: (new) %s (created)", inst.Name, inst.PublicIP)
			results = append(results, map[string]interface{}{
				"instance": inst.Name,
				"dns":      fqdn,
				"ip":       inst.PublicIP,
				"action":   "create",
			})
		} else {
			if res.Deleted > 0 {
				log.Printf("[dns-auto-sync] %s: %s -> %s (updated, deleted %d duplicate(s))", inst.Name, lastIP, inst.PublicIP, res.Deleted)
			} else {
				log.Printf("[dns-auto-sync] %s: %s -> %s (updated)", inst.Name, lastIP, inst.PublicIP)
			}
			entry := map[string]interface{}{
				"instance": inst.Name,
				"dns":      fqdn,
				"ip":       inst.PublicIP,
				"action":   "update",
				"old_ip":   lastIP,
			}
			if res.Deleted > 0 {
				entry["deleted_duplicates"] = res.Deleted
			}
			results = append(results, entry)
		}

		// Persist last known IP.
		if err := s.store.UpdateInstanceDNSIP(inst.ID, inst.PublicIP); err != nil {
			log.Printf("[dns-auto-sync] save last IP for %s: %v", inst.Name, err)
		}
	}
	return results
}

// reconcileExplicitBindings reconciles every enabled per-instance DNS binding
// across all tenants. Bindings carry their own CF config + zone, so this runs
// independently of the global auto-sync zone/domain settings — an instance
// that only has bindings must still get its records created/updated.
func (s *Server) reconcileExplicitBindings(instances []db.Instance) []map[string]interface{} {
	return s.reconcileExplicitBindingsWithCtx(context.Background(), instances)
}

func (s *Server) reconcileExplicitBindingsWithCtx(ctx context.Context, instances []db.Instance) []map[string]interface{} {
	return s.reconcileExplicitBindingsWithClaimed(ctx, instances, make(map[string]string))
}

func (s *Server) reconcileExplicitBindingsWithClaimed(ctx context.Context, instances []db.Instance, claimed map[string]string) []map[string]interface{} {
	var results []map[string]interface{}
	for _, inst := range instances {
		if inst.PublicIP == "" {
			continue
		}
		bindings, bErr := s.instanceBindings(inst.ID)
		if bErr != nil || len(bindings) == 0 {
			continue
		}
		allOK := true
		for _, b := range bindings {
			entry := s.syncBindingToDNSWithClaimed(ctx, inst, b, claimed)
			results = append(results, entry)
			if entry["error"] != nil {
				allOK = false
				log.Printf("[dns-auto-sync] binding %s -> %s: %v", inst.Name, b.Name, entry["error"])
			}
		}
		// Bindings share the instance's dns_last_ip; advance only when all succeeded.
		if allOK {
			if err := s.store.UpdateInstanceDNSIP(inst.ID, inst.PublicIP); err != nil {
				log.Printf("[dns-auto-sync] save last IP for %s: %v", inst.Name, err)
			}
		}
	}
	return results
}

// syncBindingToDNS ensures the DNS record named by binding.Name (inside
// binding.ZoneID) points at inst.PublicIP. Uses the binding's own CfCfg (or
// falls back to the global token) and record settings. Returns a result entry
// describing the action taken.
func (s *Server) syncBindingToDNS(inst db.Instance, b db.InstanceDNSBinding) map[string]interface{} {
	return s.syncBindingToDNSWithCtx(context.Background(), inst, b)
}

func (s *Server) syncBindingToDNSWithCtx(ctx context.Context, inst db.Instance, b db.InstanceDNSBinding) map[string]interface{} {
	return s.syncBindingToDNSWithClaimed(ctx, inst, b, nil)
}

func (s *Server) syncBindingToDNSWithClaimed(ctx context.Context, inst db.Instance, b db.InstanceDNSBinding, claimed map[string]string) map[string]interface{} {
	entry := map[string]interface{}{
		"instance": inst.Name,
		"dns":      b.Name,
		"ip":       inst.PublicIP,
	}
	cf, zoneID, err := s.cloudflareClientFor(b.CfCfgID, b.ZoneID)
	if err != nil {
		entry["action"] = "error"
		entry["error"] = err.Error()
		return entry
	}
	cf = cf.WithContext(ctx)
	if zoneID == "" {
		zoneID = b.ZoneID
	}

	fqdn, err := s.resolveCanonicalDNSName(cf, zoneID, b.Name)
	if err != nil {
		entry["action"] = "error"
		entry["error"] = err.Error()
		return entry
	}
	entry["dns"] = fqdn
	if claimed != nil {
		claimKey := zoneID + "|" + fqdn
		if owner, dup := claimed[claimKey]; dup && owner != inst.ID {
			entry["action"] = "error"
			entry["error"] = fmt.Sprintf("duplicate dns name %s already claimed by instance %s", fqdn, owner)
			return entry
		}
		claimed[claimKey] = inst.ID
	}

	// Find existing A records (and CNAME conflicts) with the same FQDN in this zone.
	records, err := cf.ListDNSRecords(zoneID)
	if err != nil {
		entry["action"] = "error"
		entry["error"] = "list records: " + err.Error()
		return entry
	}
	res, err := reconcileARecordCtx(ctx, cf, zoneID, records, aRecordDesired{
		FQDN:    fqdn,
		IP:      inst.PublicIP,
		Proxied: &b.Proxied,
		TTL:     b.TTL,
		Retries: 2,
	})
	entry["action"] = res.Action
	if res.Action == "skip" {
		entry["reason"] = "ip unchanged"
	}
	if res.Deleted > 0 {
		entry["deleted_duplicates"] = res.Deleted
	}
	if err != nil {
		entry["error"] = err.Error()
	}
	return entry
}

// findARecordTargets scans a zone's records for all A records matching fqdn.
// Coexisting non-CNAME records (AAAA/MX/TXT/...) are ignored. A CNAME record
// sharing fqdn is returned as a conflict because CNAME and A cannot coexist.
func findARecordTargets(records []cloudflare.DNSRecord, fqdn string) (aRecords []cloudflare.DNSRecord, conflict string) {
	target := normalizeDNSName(fqdn)
	for _, rec := range records {
		if normalizeDNSName(rec.Name) != target {
			continue
		}
		if strings.EqualFold(rec.Type, "CNAME") {
			return nil, "CNAME"
		}
		if strings.EqualFold(rec.Type, "A") {
			aRecords = append(aRecords, rec)
		}
	}
	return aRecords, ""
}

// ── DNS Auto-Sync API Handlers ──────────────────────────────────────────

// handleCloudflareAutoSyncStatus returns the current auto-sync configuration and state.
func (s *Server) handleCloudflareAutoSyncStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	enabled, _ := s.store.GetConfig("dns_auto_sync_enabled")
	zoneID, _ := s.store.GetConfig("dns_auto_sync_zone_id")
	domain, _ := s.store.GetConfig("dns_auto_sync_domain")
	cfgIDStr, _ := s.store.GetConfig("dns_auto_sync_cfg_id")
	lastTime, _ := s.store.GetConfig("dns_auto_sync_last_time")
	lastResultsStr, _ := s.store.GetConfig("dns_auto_sync_last_results")

	var lastResults []map[string]interface{}
	if lastResultsStr != "" {
		_ = json.Unmarshal([]byte(lastResultsStr), &lastResults)
	}
	// Fill from in-memory state if config is empty.
	if len(lastResults) == 0 {
		s.dnsSyncState.mu.Lock()
		lastResults = s.dnsSyncState.lastResults
		s.dnsSyncState.mu.Unlock()
	}

	jsonOK(w, map[string]interface{}{
		"enabled":         enabled == "true",
		"zoneId":          zoneID,
		"domain":          domain,
		"cfgId":           cfgIDStr,
		"lastSync":        lastTime,
		"lastCount":       len(lastResults),
		"lastSyncResults": lastResults,
	})
}

// handleCloudflareAutoSyncTrigger manually triggers a DNS auto-sync cycle.
func (s *Server) handleCloudflareAutoSyncTrigger(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.triggerDNSAutoSync()
	jsonOK(w, map[string]string{"status": "triggered"})
}
