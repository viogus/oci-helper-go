package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/viogus/oci-helper-go/internal/db"
	ociclient "github.com/viogus/oci-helper-go/internal/oci"
)

type tenantInfoCacheEntry struct {
	data      map[string]interface{}
	expiresAt time.Time
}

// invalidateTenantInfo drops the cached enriched tenant response after any
// mutation that changes it (tenant fields, identity users, MFA, API keys).
func (s *Server) invalidateTenantInfo(id int64) {
	s.tenantInfoMu.Lock()
	delete(s.tenantInfoCache, id)
	s.tenantInfoMu.Unlock()
}

// clearTenantInfoCache drops every cached tenant response (used after a
// restore, which replaces all tenant rows).
func (s *Server) clearTenantInfoCache() {
	s.tenantInfoMu.Lock()
	s.tenantInfoCache = make(map[int64]tenantInfoCacheEntry)
	s.tenantInfoMu.Unlock()
}

// tenantUserInfo is a lightweight user representation for the tenant info response.
type tenantUserInfo struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Email          string `json:"email"`
	LifecycleState string `json:"lifecycleState"`
	IsMFA          bool   `json:"isMfa"`
	EmailVerified  bool   `json:"emailVerified"`
	TimeCreated    string `json:"timeCreated"`
	LastLogin      string `json:"lastLogin"`
}

// --- tenants ---

func redactTenantForRole(t db.Tenant, isAdmin bool) db.Tenant {
	if isAdmin {
		return t
	}
	t.KeyFile = ""
	t.Fingerprint = ""
	t.UserOCID = ""
	return t
}

func (s *Server) handleTenants(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		isAdmin := false
		if sess := s.auth.GetSession(r); sess != nil && sess.Role == "admin" {
			isAdmin = true
		}
		keyword := r.URL.Query().Get("keyword")
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page < 1 {
			page = 1
		}
		size, _ := strconv.Atoi(r.URL.Query().Get("size"))
		if size < 1 {
			size = 20
		}
		list, total, err := s.store.ListTenantsPaginated(keyword, page, size)
		if err != nil {
			s.apiErr(w, r, "list tenants: ", err)
			return
		}
		if list == nil {
			list = []db.Tenant{}
		}
		// Attach cached plan type (config key tenant_plan_type_{id}) so the
		// tenants table can show the subscription plan per tenant.
		type tenantRow struct {
			db.Tenant
			PlanType string `json:"planType"`
		}
		rows := make([]tenantRow, 0, len(list))
		for _, t := range list {
			planType, _ := s.store.GetConfig("tenant_plan_type_" + strconv.FormatInt(t.ID, 10))
			rows = append(rows, tenantRow{Tenant: redactTenantForRole(t, isAdmin), PlanType: planType})
		}
		jsonOK(w, map[string]interface{}{"data": rows, "total": total, "page": page, "size": size})
	case http.MethodPost:
		if !s.requireAdmin(w, r) {
			return
		}
		var t db.Tenant
		if err := json.NewDecoder(r.Body).Decode(&t); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		if t.Name == "" || t.TenancyOCID == "" || t.Region == "" || t.KeyFile == "" {
			jsonErr(w, "name, tenancyOcid, region, and keyFile are required")
			return
		}
		// Validate OCI connectivity before saving (with keysDir containment check).
		client, err := clientForTenant(&t, s.cfg.KeysDir, "")
		if err != nil {
			s.clientSafeErrReq(w, r, "OCI client error", err)
			return
		}
		if err := client.ValidateCredentials(r.Context(), t.TenancyOCID); err != nil {
			s.clientSafeErrReq(w, r, "OCI connectivity check failed", err)
			return
		}
		if err := s.store.CreateTenant(&t); err != nil {
			s.apiErr(w, r, "create tenant: ", err)
			return
		}
		s.audit(t.ID, "tenant:create", t.Name, r)
		jsonOK(w, t)
	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleTenantByID(w http.ResponseWriter, r *http.Request) {
	// Tenant lifecycle and identity/credential mutations are admin-only.
	// Reads stay available to operator ("user") sessions.
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !s.requireAdmin(w, r) {
		return
	}
	idStr := strings.TrimPrefix(r.URL.Path, "/api/tenants/")
	idStr = strings.TrimSuffix(idStr, "/")

	// /api/tenants/{id}/info — enriched detail
	if strings.HasSuffix(idStr, "/info") {
		s.handleTenantInfo(w, r)
		return
	}

	// --- identity management sub-routes ---
	// /api/tenants/{id}/users/delete (must be before /users)
	if strings.HasSuffix(idStr, "/users/delete") {
		s.handleTenantUserDelete(w, r)
		return
	}
	if strings.HasSuffix(idStr, "/users/reset-password") {
		s.handleTenantUserResetPassword(w, r)
		return
	}
	if strings.HasSuffix(idStr, "/users/update") {
		s.handleTenantUserUpdate(w, r)
		return
	}
	// /api/tenants/{id}/users — list identity users
	if strings.HasSuffix(idStr, "/users") {
		s.handleTenantUsers(w, r)
		return
	}
	// /api/tenants/{id}/mfa/clear
	if strings.HasSuffix(idStr, "/mfa/clear") {
		s.handleTenantMFAClear(w, r)
		return
	}
	// /api/tenants/{id}/api-keys/clear
	if strings.HasSuffix(idStr, "/api-keys/clear") {
		s.handleTenantAPIKeysClear(w, r)
		return
	}
	// /api/tenants/{id}/password-policy
	if strings.HasSuffix(idStr, "/password-policy") {
		s.handleTenantPasswordPolicy(w, r)
		return
	}
	// G8: /api/tenants/{id}/proxy
	if strings.HasSuffix(idStr, "/proxy") {
		s.handleTenantProxy(w, r)
		return
	}
	// G15: /api/tenants/refresh-plan-type
	if strings.HasSuffix(idStr, "/refresh-plan-type") {
		s.handleRefreshPlanType(w, r)
		return
	}

	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		jsonErr(w, "invalid tenant id")
		return
	}

	switch r.Method {
	case http.MethodPatch:
		var req struct {
			Name           string  `json:"name"`
			NotifyTG       *string `json:"notify_tg"`
			NotifyDingtalk *string `json:"notify_dingtalk"`
			Region         string  `json:"region"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		t, err := s.store.GetTenant(id)
		if err != nil {
			s.apiErr(w, r, "get tenant: ", err)
			return
		}
		if t == nil {
			jsonErr(w, "not found")
			return
		}
		if req.Name != "" {
			t.Name = req.Name
		}
		if req.Region != "" {
			t.Region = req.Region
		}
		// Notification settings stored in config table
		if req.NotifyTG != nil {
			if err := s.store.SetConfig(fmt.Sprintf("tenant_ntg_%d", id), strings.TrimSpace(*req.NotifyTG)); err != nil {
				s.apiErr(w, r, "save tenant telegram notify: ", err)
				return
			}
		}
		if req.NotifyDingtalk != nil {
			dtVal := strings.TrimSpace(*req.NotifyDingtalk)
			if !strings.Contains(dtVal, "***") {
				if dtVal != "" {
					if err := validateDingTalkWebhook(dtVal); err != nil {
						jsonErr(w, err.Error())
						return
					}
				}
				if err := s.store.SetConfig(fmt.Sprintf("tenant_ndtalk_%d", id), dtVal); err != nil {
					s.apiErr(w, r, "save tenant dingtalk notify: ", err)
					return
				}
			}
		}
		if err := s.store.UpdateTenantBasic(id, t.Name, t.Region); err != nil {
			s.apiErr(w, r, "update tenant: ", err)
			return
		}
		s.invalidateTenantInfo(id)
		s.audit(id, "tenant:update", t.Name, r)
		jsonOK(w, t)
	case http.MethodGet:
		t, _ := s.store.GetTenant(id)
		if t == nil {
			jsonErr(w, "not found")
			return
		}
		isAdmin := false
		if sess := s.auth.GetSession(r); sess != nil && sess.Role == "admin" {
			isAdmin = true
		}
		redacted := redactTenantForRole(*t, isAdmin)
		jsonOK(w, &redacted)
	case http.MethodDelete:
		if err := s.store.DeleteTenantCascade(id); err != nil {
			s.apiErr(w, r, "delete tenant: ", err)
			return
		}
		s.invalidateTenantInfo(id)
		s.audit(id, "tenant:delete", fmt.Sprintf("id=%d", id), r)
		jsonOK(w, map[string]string{"status": "ok"})
	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

// GET /api/tenants/{id}/info — enriched tenant detail with OCI data.
func (s *Server) handleTenantInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	idStr := strings.TrimPrefix(r.URL.Path, "/api/tenants/")
	idStr = strings.TrimSuffix(strings.TrimSuffix(idStr, "/info"), "/")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		jsonErr(w, "invalid tenant id")
		return
	}

	isAdmin := false
	if sess := s.auth.GetSession(r); sess != nil && sess.Role == "admin" {
		isAdmin = true
	}
	projectInfo := func(raw map[string]interface{}) map[string]interface{} {
		if isAdmin {
			return raw
		}
		cp := make(map[string]interface{}, len(raw))
		for k, v := range raw {
			if k == "notificationRecipients" || k == "proxy_url" || k == "users" {
				continue
			}
			if k == "tenant" {
				if tp, ok := v.(*db.Tenant); ok && tp != nil {
					red := redactTenantForRole(*tp, false)
					cp[k] = &red
					continue
				}
				if tv, ok := v.(db.Tenant); ok {
					cp[k] = redactTenantForRole(tv, false)
					continue
				}
			}
			cp[k] = v
		}
		return cp
	}

	// Check in-memory cache (10-minute TTL).
	s.tenantInfoMu.RLock()
	if entry, ok := s.tenantInfoCache[id]; ok && time.Now().Before(entry.expiresAt) {
		data := entry.data
		s.tenantInfoMu.RUnlock()
		jsonOK(w, projectInfo(data))
		return
	}
	s.tenantInfoMu.RUnlock()

	t, err := s.store.GetTenant(id)
	if err != nil {
		s.apiErr(w, r, "get tenant: ", err)
		return
	}
	if t == nil {
		jsonErr(w, "not found")
		return
	}

	client, err := s.clientFor(t)
	if err != nil {
		red := redactTenantForRole(*t, isAdmin)
		jsonOK(w, map[string]interface{}{
			"tenant":        &red,
			"regions":       []string{},
			"instanceStats": map[string]int{},
		})
		return
	}

	// Parallel OCI queries: region subscriptions + users + tenancy.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var regionNames = make([]string, 0)
	var userList = make([]tenantUserInfo, 0)
	var userErr, subscriptionErr error
	var subscriptionResult map[string]interface{}

	wg.Add(3)
	// Goroutine 1: list region subscriptions.
	// Each goroutine builds its own client: SetRegion/interceptor helpers mutate
	// shared SDK state, so one client must not be used concurrently.
	go func() {
		defer wg.Done()
		defer recoverBackground("tenant-info-regions")
		c, err := s.clientFor(t)
		if err != nil {
			log.Printf("[tenant-info] oci client for tenant %d: %v", id, err)
			return
		}
		regions, err := c.ListRegionSubscriptions(r.Context())
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			log.Printf("[tenant-info] list regions for tenant %d: %v", id, err)
			return
		}
		for _, reg := range regions {
			if reg.RegionName != nil {
				regionNames = append(regionNames, *reg.RegionName)
			}
		}
	}()
	// Goroutine 2: list identity users.
	go func() {
		defer wg.Done()
		defer recoverBackground("tenant-info-users")
		c, err := s.clientFor(t)
		if err != nil {
			mu.Lock()
			userErr = err
			mu.Unlock()
			return
		}
		users, err := c.ListUsers(r.Context(), t.TenancyOCID)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			userErr = err
			return
		}
		for _, u := range users {
			userList = append(userList, tenantUserInfo{
				ID:             safeStr(u.Id),
				Name:           safeStr(u.Name),
				Email:          safeStr(u.Email),
				LifecycleState: string(u.LifecycleState),
				IsMFA:          boolVal(u.IsMfaActivated),
				EmailVerified:  boolVal(u.EmailVerified),
				TimeCreated:    timeStr(u.TimeCreated),
				LastLogin:      timeStr(u.LastSuccessfulLoginTime),
			})
		}
	}()
	// Goroutine 3: subscription info via OSP Gateway.
	go func() {
		defer wg.Done()
		defer recoverBackground("tenant-info-subscription")
		c, err := s.clientFor(t)
		if err != nil {
			mu.Lock()
			subscriptionErr = err
			mu.Unlock()
			return
		}
		sub, err := c.GetSubscriptionInfo(r.Context())
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			subscriptionErr = err
			return
		}
		if sub != nil {
			subscriptionResult = map[string]interface{}{
				"planType":                     string(sub.PlanType),
				"accountType":                  string(sub.AccountType),
				"currencyCode":                 safeStr(sub.CurrencyCode),
				"upgradeState":                 string(sub.UpgradeState),
				"timeStart":                    timeStr(sub.TimeStart),
				"isIntentToPay":                boolVal(sub.IsIntentToPay),
				"isCorporateConversionAllowed": boolVal(sub.IsCorporateConversionAllowed),
			}
		}
	}()
	wg.Wait()

	// Log non-fatal errors from parallel queries.
	if userErr != nil {
		log.Printf("[tenant-info] list users for tenant %d: %v", id, userErr)
	}
	if subscriptionErr != nil {
		log.Printf("[tenant-info] subscription for tenant %d: %v", id, subscriptionErr)
	}

	// Instance stats (from local DB — already fast, no need to parallelise).
	instances, _ := s.store.ListInstances(id)
	stats := map[string]int{"total": 0, "RUNNING": 0, "STOPPED": 0, "TERMINATED": 0}
	totalOCPU := 0.0
	totalMem := 0.0
	for _, inst := range instances {
		stats["total"]++
		stats[inst.State]++
		totalOCPU += inst.OCPU
		totalMem += inst.MemoryGB
	}

	// Java details parity: instance list, NLB list, and Cloudflare configs.
	nlbList, nlbErr := client.ListNLBs(r.Context(), t.TenancyOCID)
	if nlbErr != nil {
		log.Printf("[tenant-info] list NLBs for tenant %d: %v", id, nlbErr)
	}
	if nlbList == nil {
		nlbList = []ociclient.NLBInfo{}
	}
	cfCfgs, cfErr := s.store.ListCfCfgs()
	if cfErr != nil {
		log.Printf("[tenant-info] list cf configs: %v", cfErr)
	}
	cfCfgList := make([]map[string]interface{}, 0, len(cfCfgs))
	for _, c := range cfCfgs {
		cfCfgList = append(cfCfgList, map[string]interface{}{
			"id":     c.ID,
			"domain": c.Name,
		})
	}

	// Password policy from config table.
	passwordExpiresAfter := 0
	if v, err := s.store.GetConfig(fmt.Sprintf("tenant_pwdexp_%d", id)); err == nil {
		passwordExpiresAfter, _ = strconv.Atoi(v)
	}

	// Notification recipients from config table.
	notificationRecipients := []string{}
	if tg, err := s.store.GetConfig(fmt.Sprintf("tenant_ntg_%d", id)); err == nil && tg != "" {
		notificationRecipients = append(notificationRecipients, tg)
	}
	if dtalk, err := s.store.GetConfig(fmt.Sprintf("tenant_ndtalk_%d", id)); err == nil && dtalk != "" {
		notificationRecipients = append(notificationRecipients, "dingtalk:"+maskSecret(dtalk))
	}

	// Notification test mode — always false for now (simplified).
	notificationTestModeEnabled := false

	// Account creation time: prefer OCI tenancy time, fall back to DB created_at.
	accountCreationTime := t.CreatedAt.Format(time.RFC3339)

	// Subscription info from OSP Gateway (nil if unavailable or unauthorized).
	subscription := interface{}(subscriptionResult)

	resp := map[string]interface{}{
		"tenant":                      t,
		"regions":                     regionNames,
		"instanceList":                instances,
		"nlbList":                     nlbList,
		"cfCfgList":                   cfCfgList,
		"instanceStats":               stats,
		"totalOCPU":                   totalOCPU,
		"totalMemoryGB":               totalMem,
		"users":                       userList,
		"passwordExpiresAfter":        passwordExpiresAfter,
		"notificationRecipients":      notificationRecipients,
		"notificationTestModeEnabled": notificationTestModeEnabled,
		"subscription":                subscription,
		"accountCreationTime":         accountCreationTime,
	}

	// Store in cache with 10-minute TTL.
	s.tenantInfoMu.Lock()
	s.tenantInfoCache[id] = tenantInfoCacheEntry{
		data:      resp,
		expiresAt: time.Now().Add(10 * time.Minute),
	}
	s.tenantInfoMu.Unlock()

	jsonOK(w, projectInfo(resp))
}

// --- instances ---

// tenantAndClient extracts the tenant ID from the URL, fetches the tenant from
// the store, and creates an OCI client. It writes an error response and returns
// false on failure.
func (s *Server) tenantAndClient(w http.ResponseWriter, r *http.Request, idStr string) (int64, *db.Tenant, *ociclient.Client, bool) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		jsonErr(w, "invalid tenant id")
		return 0, nil, nil, false
	}
	t, err := s.store.GetTenant(id)
	if err != nil {
		log.Printf("[tenantAndClient] get tenant %d: %v", id, err)
		s.apiErr(w, r, "get tenant: ", err)
		return 0, nil, nil, false
	}
	if t == nil {
		jsonErr(w, "tenant not found")
		return 0, nil, nil, false
	}
	client, err := s.clientFor(t)
	if err != nil {
		s.apiErr(w, r, "create OCI client: ", err)
		return 0, nil, nil, false
	}
	return id, t, client, true
}

// trimTenantSuffix trims /api/tenants/ prefix and the given suffix from the URL
// path, returning the bare tenant ID string.
func trimTenantSuffix(path, suffix string) string {
	idStr := strings.TrimPrefix(path, "/api/tenants/")
	idStr = strings.TrimSuffix(idStr, suffix)
	return strings.TrimSuffix(idStr, "/")
}

// --- identity user management ---

// GET /api/tenants/{id}/users — list identity users for a tenancy.
func (s *Server) handleTenantUsers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireAdmin(w, r) {
		return
	}
	idStr := trimTenantSuffix(r.URL.Path, "/users")
	_, t, client, ok := s.tenantAndClient(w, r, idStr)
	if !ok {
		return
	}
	users, err := client.ListUsers(r.Context(), t.TenancyOCID)
	if err != nil {
		s.apiErr(w, r, "list users: ", err)
		return
	}
	type userInfo struct {
		ID             string `json:"id"`
		Name           string `json:"name"`
		Email          string `json:"email"`
		LifecycleState string `json:"lifecycleState"`
		IsMFA          bool   `json:"isMfaActivated"`
		EmailVerified  bool   `json:"emailVerified"`
		TimeCreated    string `json:"timeCreated"`
		LastLogin      string `json:"lastSuccessfulLoginTime"`
	}
	var result []userInfo
	for _, u := range users {
		result = append(result, userInfo{
			ID:             safeStr(u.Id),
			Name:           safeStr(u.Name),
			Email:          safeStr(u.Email),
			LifecycleState: string(u.LifecycleState),
			IsMFA:          boolVal(u.IsMfaActivated),
			EmailVerified:  boolVal(u.EmailVerified),
			TimeCreated:    timeStr(u.TimeCreated),
			LastLogin:      timeStr(u.LastSuccessfulLoginTime),
		})
	}
	jsonOK(w, map[string]interface{}{"users": result})
}

// POST /api/tenants/{id}/users/delete — delete an identity user.
func (s *Server) handleTenantUserDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	idStr := trimTenantSuffix(r.URL.Path, "/users/delete")
	id, _, client, ok := s.tenantAndClient(w, r, idStr)
	if !ok {
		return
	}
	var body struct {
		UserID string `json:"user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	if body.UserID == "" {
		jsonErr(w, "user_id required")
		return
	}
	if err := client.DeleteUser(r.Context(), body.UserID); err != nil {
		s.apiErr(w, r, "delete user: ", err)
		return
	}
	s.invalidateTenantInfo(id)
	s.audit(id, "user:delete", body.UserID, r)
	jsonOK(w, map[string]string{"status": "ok", "message": "User deleted"})
}

// POST /api/tenants/{id}/users/reset-password — reset/create UI password for a user.
func (s *Server) handleTenantUserResetPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	idStr := trimTenantSuffix(r.URL.Path, "/users/reset-password")
	id, _, client, ok := s.tenantAndClient(w, r, idStr)
	if !ok {
		return
	}
	var body struct {
		UserID string `json:"user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	if body.UserID == "" {
		jsonErr(w, "user_id required")
		return
	}
	// Attempt 1: classic IAM API (works for non-Identity-Domain users).
	resp, err := client.CreateOrResetUIPassword(r.Context(), body.UserID)
	if err == nil {
		pw := ""
		if resp.Password != nil {
			pw = *resp.Password
		}
		s.invalidateTenantInfo(id)
		s.audit(id, "user:password:reset", body.UserID, r)
		jsonOK(w, map[string]string{"status": "ok", "password": pw})
		return
	}

	// Check if error is a 404/400 — user may be in Identity Domains only.
	var svcErr common.ServiceError
	if errors.As(err, &svcErr) {
		code := svcErr.GetHTTPStatusCode()
		if code == 404 || code == 400 {
			log.Printf("[password-reset] classic API returned %d, trying Identity Domains fallback for user %s", code, body.UserID)
			domainURL, domainErr := client.GetDomainURL(r.Context())
			if domainErr != nil {
				s.apiErr(w, r, "reset password: classic API failed and no Identity Domain available: ", domainErr)
				return
			}
			newPW, domainErr := client.ResetPasswordViaDomain(r.Context(), body.UserID, domainURL)
			if domainErr != nil {
				s.apiErr(w, r, "reset password via Identity Domain: ", domainErr)
				return
			}
			s.invalidateTenantInfo(id)
			s.audit(id, "user:password:reset:domain", body.UserID, r)
			jsonOK(w, map[string]string{"status": "ok", "password": newPW})
			return
		}
	}
	s.apiErr(w, r, "reset password: ", err)
}

// POST /api/tenants/{id}/users/update — update user email and/or description.
func (s *Server) handleTenantUserUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	idStr := trimTenantSuffix(r.URL.Path, "/users/update")
	id, _, client, ok := s.tenantAndClient(w, r, idStr)
	if !ok {
		return
	}
	var body struct {
		UserID      string `json:"user_id"`
		Email       string `json:"email"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	if body.UserID == "" {
		jsonErr(w, "user_id required")
		return
	}
	if body.Email == "" && body.Description == "" {
		jsonErr(w, "at least one of email or description required")
		return
	}
	var emailPtr, descPtr *string
	if body.Email != "" {
		emailPtr = &body.Email
	}
	if body.Description != "" {
		descPtr = &body.Description
	}
	user, err := client.UpdateUser(r.Context(), body.UserID, emailPtr, descPtr)
	if err != nil {
		s.apiErr(w, r, "update user: ", err)
		return
	}
	s.invalidateTenantInfo(id)
	s.audit(id, "user:update", body.UserID, r)
	jsonOK(w, user)
}

// POST /api/tenants/{id}/mfa/clear — clear all MFA TOTP devices for a user.
func (s *Server) handleTenantMFAClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	idStr := trimTenantSuffix(r.URL.Path, "/mfa/clear")
	id, _, client, ok := s.tenantAndClient(w, r, idStr)
	if !ok {
		return
	}
	var body struct {
		UserID string `json:"user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	if body.UserID == "" {
		jsonErr(w, "user_id required")
		return
	}
	devices, err := client.ListMfaTotpDevices(r.Context(), body.UserID)
	if err != nil {
		s.apiErr(w, r, "list mfa devices: ", err)
		return
	}
	var deleted int
	for _, d := range devices {
		if d.Id == nil {
			continue
		}
		if err := client.DeleteMfaTotpDevice(r.Context(), body.UserID, *d.Id); err != nil {
			s.apiErr(w, r, fmt.Sprintf("delete mfa device %s", *d.Id), err)
			return
		}
		deleted++
	}
	s.invalidateTenantInfo(id)
	s.audit(id, "user:mfa:clear", body.UserID, r)
	jsonOK(w, map[string]interface{}{"status": "ok", "deleted": deleted})
}

// POST /api/tenants/{id}/api-keys/clear — clear all API keys for a user.
func (s *Server) handleTenantAPIKeysClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	idStr := trimTenantSuffix(r.URL.Path, "/api-keys/clear")
	id, _, client, ok := s.tenantAndClient(w, r, idStr)
	if !ok {
		return
	}
	var body struct {
		UserID string `json:"user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	if body.UserID == "" {
		jsonErr(w, "user_id required")
		return
	}
	keys, err := client.ListApiKeys(r.Context(), body.UserID)
	if err != nil {
		s.apiErr(w, r, "list api keys: ", err)
		return
	}
	var deleted int
	for _, k := range keys {
		if k.Fingerprint == nil {
			continue
		}
		if err := client.DeleteApiKey(r.Context(), body.UserID, *k.Fingerprint); err != nil {
			s.apiErr(w, r, fmt.Sprintf("delete api key %s", *k.Fingerprint), err)
			return
		}
		deleted++
	}
	s.invalidateTenantInfo(id)
	s.audit(id, "user:apikeys:clear", body.UserID, r)
	jsonOK(w, map[string]interface{}{"status": "ok", "deleted": deleted})
}

// POST /api/tenants/{id}/password-policy — store password expiration setting.
func (s *Server) handleTenantPasswordPolicy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	idStr := trimTenantSuffix(r.URL.Path, "/password-policy")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		jsonErr(w, "invalid tenant id")
		return
	}
	t, err := s.store.GetTenant(id)
	if err != nil {
		log.Printf("[password-policy] get tenant %d: %v", id, err)
		s.apiErr(w, r, "get tenant: ", err)
		return
	}
	if t == nil {
		jsonErr(w, "tenant not found")
		return
	}
	var body struct {
		PasswordExpiresAfter int `json:"password_expires_after"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	configKey := fmt.Sprintf("tenant_pwdexp_%d", id)
	if err := s.store.SetConfig(configKey, strconv.Itoa(body.PasswordExpiresAfter)); err != nil {
		s.apiErr(w, r, "save password policy: ", err)
		return
	}
	s.invalidateTenantInfo(id)
	jsonOK(w, map[string]interface{}{
		"status":                 "ok",
		"password_expires_after": body.PasswordExpiresAfter,
	})
}

// ── G8: Proxy Configuration ─────────────────────────────────────────────

func (s *Server) handleTenantProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	// Proxy configuration controls where OCI credentials are sent, so it is an
	// admin-only setting even though the rest of /api/tenants is operator-level.
	if !s.requireAdmin(w, r) {
		return
	}
	idStr := strings.TrimPrefix(r.URL.Path, "/api/tenants/")
	idStr = strings.TrimSuffix(strings.TrimSuffix(idStr, "/proxy"), "/")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		jsonErr(w, "invalid tenant id")
		return
	}
	t, err := s.store.GetTenant(id)
	if err != nil {
		log.Printf("[proxy] get tenant %d: %v", id, err)
		s.apiErr(w, r, "get tenant: ", err)
		return
	}
	if t == nil {
		jsonErr(w, "tenant not found")
		return
	}
	var req struct {
		ProxyURL string `json:"proxy_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	proxyURL := strings.TrimSpace(req.ProxyURL)
	auditProxy := ""
	if proxyURL != "" {
		u, err := url.Parse(proxyURL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			jsonErr(w, "proxy_url must be an http(s) URL with a host")
			return
		}
		if ip := net.ParseIP(u.Hostname()); ip != nil && (ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()) {
			jsonErr(w, "proxy_url target address is not allowed")
			return
		}
		auditProxy = u.Redacted()
	}
	configKey := fmt.Sprintf("tenant_proxy_%d", id)
	if err := s.store.SetConfig(configKey, proxyURL); err != nil {
		s.apiErr(w, r, "save proxy config: ", err)
		return
	}
	s.invalidateTenantInfo(id)
	s.audit(id, "tenant:proxy", auditProxy, r)
	jsonOK(w, map[string]string{"status": "ok"})
}

// finalizeUniqueKeyFile atomically links tmpPath to a non-colliding filename
// inside keysDir using os.Link so concurrent uploads can never clobber an
// existing tenant's private key.
func finalizeUniqueKeyFile(tmpPath, keysDir, filename string) (string, string, error) {
	ext := filepath.Ext(filename)
	base := strings.TrimSuffix(filename, ext)
	candidate := filename
	for attempt := 0; attempt < 20; attempt++ {
		dst := filepath.Join(keysDir, candidate)
		err := os.Link(tmpPath, dst)
		if err == nil {
			_ = os.Remove(tmpPath)
			return candidate, dst, nil
		}
		if !os.IsExist(err) {
			return "", "", err
		}
		candidate = fmt.Sprintf("%s_%d_%d%s", base, time.Now().UnixNano(), attempt, ext)
	}
	return "", "", fmt.Errorf("could not allocate unique key filename for %s", filename)
}

// ── G9: Bulk Upload Config ──────────────────────────────────────────────

func (s *Server) handleTenantUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		s.apiErr(w, r, "parse multipart form: ", err)
		return
	}
	if files := r.MultipartForm.File["files"]; len(files) > 0 {
		s.handleTenantUploadBatch(w, r, files)
		return
	}
	keyFile, handler, err := r.FormFile("key_file")
	if err != nil {
		s.apiErr(w, r, "key_file required: ", err)
		return
	}
	defer keyFile.Close()

	// Read the key file content
	buf := make([]byte, handler.Size)
	if _, err := io.ReadFull(keyFile, buf); err != nil {
		s.apiErr(w, r, "read key file: ", err)
		return
	}

	// Sanitize filename (reject traversal / "." / "..")
	filename := filepath.Base(handler.Filename)
	if filename == "" || filename == "." || filename == ".." {
		filename = fmt.Sprintf("upload_%d.pem", time.Now().UnixNano())
	}
	if !strings.HasSuffix(strings.ToLower(filename), ".pem") {
		jsonErr(w, "only .pem key files allowed")
		return
	}

	// Parse tenant fields from form before touching disk
	tenant := &db.Tenant{
		Name:        r.FormValue("name"),
		TenancyOCID: r.FormValue("tenancy_ocid"),
		UserOCID:    r.FormValue("user_ocid"),
		Fingerprint: r.FormValue("fingerprint"),
		Region:      r.FormValue("region"),
		KeyFile:     filename,
	}
	if tenant.Name == "" || tenant.TenancyOCID == "" || tenant.UserOCID == "" || tenant.Fingerprint == "" || tenant.Region == "" {
		jsonErr(w, "all fields required: name, tenancy_ocid, user_ocid, fingerprint, region, key_file")
		return
	}

	// Write to a temporary file and validate BEFORE replacing any existing key
	// file so a failed upload never overwrites or deletes an active key.
	if err := os.MkdirAll(s.cfg.KeysDir, 0700); err != nil {
		s.apiErr(w, r, "create keys dir: ", err)
		return
	}
	tmpFile, err := os.CreateTemp(s.cfg.KeysDir, ".upload-*.pem")
	if err != nil {
		s.apiErr(w, r, "save temp key file: ", err)
		return
	}
	tmpPath := tmpFile.Name()
	tmpRemoved := false
	defer func() {
		if !tmpRemoved {
			ociclient.PurgePEMCache(tmpPath)
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmpFile.Write(buf); err != nil {
		tmpFile.Close()
		s.apiErr(w, r, "write temp key file: ", err)
		return
	}
	if err := tmpFile.Chmod(0600); err != nil {
		tmpFile.Close()
		s.apiErr(w, r, "chmod temp key file: ", err)
		return
	}
	tmpFile.Close()

	// Validate OCI connectivity against the temp file
	tCopy := *tenant
	tCopy.KeyFile = tmpPath
	client, err := ociclient.NewClient(&tCopy, "")
	if err != nil {
		s.apiErr(w, r, "oci client: ", err)
		return
	}
	if err := client.ValidateCredentials(r.Context(), tenant.TenancyOCID); err != nil {
		s.apiErr(w, r, "OCI connectivity check failed: ", err)
		return
	}

	var keyPath string
	filename, keyPath, err = finalizeUniqueKeyFile(tmpPath, s.cfg.KeysDir, filename)
	if err != nil {
		s.apiErr(w, r, "finalize key file: ", err)
		return
	}
	tenant.KeyFile = filename
	tmpRemoved = true
	ociclient.PurgePEMCache(keyPath)
	ociclient.PurgePEMCache(tmpPath)

	if err := s.store.CreateTenant(tenant); err != nil {
		_ = os.Remove(keyPath)
		ociclient.PurgePEMCache(keyPath)
		s.apiErr(w, r, "create tenant: ", err)
		return
	}
	s.audit(tenant.ID, "tenant:upload", tenant.Name, r)
	jsonOK(w, tenant)
}

// ── G15: Refresh Plan Type ──────────────────────────────────────────────

func (s *Server) handleRefreshPlanType(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	idStr := trimTenantSuffix(r.URL.Path, "/refresh-plan-type")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		jsonErr(w, "invalid tenant id")
		return
	}
	t, err := s.store.GetTenant(id)
	if err != nil {
		s.apiErr(w, r, "get tenant: ", err)
		return
	}
	if t == nil {
		jsonErr(w, "tenant not found")
		return
	}

	// Call OCI OSP Gateway to get the actual subscription plan type.
	planType := ""
	client, err := s.clientFor(t)
	if err != nil {
		log.Printf("[refresh-plan-type] client for tenant %d: %v", id, err)
	} else {
		if err := client.ValidateCredentials(r.Context(), t.TenancyOCID); err == nil {
			if err := s.store.SetTenantAccountStatus(id, "ACTIVE"); err != nil {
				log.Printf("[tenants] SetTenantAccountStatus: %v", err)
			}
		} else {
			if err := s.store.SetTenantAccountStatus(id, "INACTIVE"); err != nil {
				log.Printf("[tenants] SetTenantAccountStatus: %v", err)
			}
		}
		sub, err := client.GetSubscriptionInfo(r.Context())
		if err != nil {
			log.Printf("[refresh-plan-type] subscription for tenant %d: %v", id, err)
		} else if sub != nil {
			planType = string(sub.PlanType)
		}
	}

	// Store plan type and refresh timestamp.
	if planType != "" {
		if err := s.store.SetConfig(fmt.Sprintf("tenant_plan_type_%d", id), planType); err != nil {
			log.Printf("[refresh-plan-type] save plan type for tenant %d: %v", id, err)
		}
	}
	configKey := fmt.Sprintf("tenant_plan_refresh_%d", id)
	if err := s.store.SetConfig(configKey, time.Now().Format(time.RFC3339)); err != nil {
		s.apiErr(w, r, "save refresh time: ", err)
		return
	}
	s.audit(id, "tenant:refresh-plan-type", "", r)
	jsonOK(w, map[string]string{
		"status":   "ok",
		"planType": planType,
	})
}

// handleRefreshPlanTypeBatch accepts POST with {"tenant_ids": [1, 2, 3]} and
// refreshes the subscription plan type for each tenant in the list.
func (s *Server) handleRefreshPlanTypeBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TenantIDs []int64 `json:"tenant_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	if len(req.TenantIDs) == 0 {
		jsonErr(w, "tenant_ids required")
		return
	}

	type result struct {
		TenantID int64  `json:"tenant_id"`
		PlanType string `json:"plan_type"`
		Status   string `json:"status"`
		Error    string `json:"error"`
	}
	results := make([]result, 0, len(req.TenantIDs))

	for _, tenantID := range req.TenantIDs {
		res := result{TenantID: tenantID}
		t, err := s.store.GetTenant(tenantID)
		if err != nil {
			log.Printf("[batch-subscription] get tenant %d: %v", tenantID, err)
			res.Error = "get tenant: " + err.Error()
			results = append(results, res)
			continue
		}
		if t == nil {
			res.Error = "tenant not found"
			results = append(results, res)
			continue
		}
		client, err := s.clientFor(t)
		if err != nil {
			res.Error = "oci client: " + err.Error()
			results = append(results, res)
			continue
		}
		res.Status = "ACTIVE"
		if err := client.ValidateCredentials(r.Context(), t.TenancyOCID); err != nil {
			res.Status = "INACTIVE"
		}
		if err := s.store.SetTenantAccountStatus(tenantID, res.Status); err != nil {
			log.Printf("[tenants] SetTenantAccountStatus: %v", err)
		}
		sub, err := client.GetSubscriptionInfo(r.Context())
		if err != nil {
			res.Error = "subscription: " + err.Error()
			results = append(results, res)
			continue
		}
		if sub != nil {
			res.PlanType = string(sub.PlanType)
			if err := s.store.SetConfig(fmt.Sprintf("tenant_plan_type_%d", tenantID), res.PlanType); err != nil {
				log.Printf("[refresh-plan-type-batch] save plan type for tenant %d: %v", tenantID, err)
			}
		}
		configKey := fmt.Sprintf("tenant_plan_refresh_%d", tenantID)
		if err := s.store.SetConfig(configKey, time.Now().Format(time.RFC3339)); err != nil {
			log.Printf("[refresh-plan-type-batch] save refresh time for tenant %d: %v", tenantID, err)
		}
		s.audit(tenantID, "tenant:refresh-plan-type", "", r)
		results = append(results, res)
	}

	jsonOK(w, map[string]interface{}{"results": results})
}

// --- helpers ---

func safeStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func boolVal(b *bool) bool {
	if b == nil {
		return false
	}
	return *b
}

func timeStr(t *common.SDKTime) string {
	if t == nil {
		return ""
	}
	return t.Format(time.RFC3339)
}
