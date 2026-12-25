package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/viogus/oci-helper-go/internal/cloudflare"
	"github.com/viogus/oci-helper-go/internal/db"
)

type fakeCloudflareAPI struct {
	mu           sync.Mutex
	zoneID       string
	zoneName     string
	records      []cloudflare.DNSRecord
	nextID       int
	zoneFailCode int
	getZoneCalls int
	postCalls    int
	patchCalls   int
	deleteCalls  []string
}

func newFakeCloudflareAPI(t *testing.T, zoneID, zoneName string, initial []cloudflare.DNSRecord) (*fakeCloudflareAPI, *httptest.Server) {
	t.Helper()
	f := &fakeCloudflareAPI{
		zoneID:   zoneID,
		zoneName: zoneName,
		records:  append([]cloudflare.DNSRecord(nil), initial...),
		nextID:   1,
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		defer f.mu.Unlock()

		prefix := "/zones/" + f.zoneID
		switch {
		case r.Method == http.MethodGet && r.URL.Path == prefix:
			f.getZoneCalls++
			if f.zoneFailCode != 0 {
				w.WriteHeader(f.zoneFailCode)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"errors":  []map[string]any{{"code": 10000, "message": "Forbidden"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result":  cloudflare.Zone{ID: f.zoneID, Name: f.zoneName},
			})

		case r.Method == http.MethodGet && r.URL.Path == prefix+"/dns_records":
			snap := append([]cloudflare.DNSRecord(nil), f.records...)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result":  snap,
			})

		case r.Method == http.MethodPost && r.URL.Path == prefix+"/dns_records":
			f.postCalls++
			var rec cloudflare.DNSRecord
			if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
				t.Fatalf("decode POST: %v", err)
			}
			// Mirror real Cloudflare: expand relative names and @ to FQDN.
			rec.Name = cloudflare.CanonicalDNSName(rec.Name, f.zoneName)
			if rec.Proxied != nil && *rec.Proxied && rec.TTL != 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"errors":  []map[string]any{{"code": 1004, "message": "TTL must be 1 when proxied"}},
				})
				return
			}
			for _, ex := range f.records {
				if strings.EqualFold(ex.Type, rec.Type) && strings.EqualFold(ex.Name, rec.Name) && ex.Content == rec.Content {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"success": false,
						"errors":  []map[string]any{{"code": 81058, "message": "An identical record already exists."}},
					})
					return
				}
			}
			f.nextID++
			rec.ID = fmt.Sprintf("gen-%d", f.nextID)
			f.records = append(f.records, rec)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result":  rec,
			})

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, prefix+"/dns_records/"):
			f.patchCalls++
			id := strings.TrimPrefix(r.URL.Path, prefix+"/dns_records/")
			var rec cloudflare.DNSRecord
			if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
				t.Fatalf("decode PATCH: %v", err)
			}
			rec.Name = cloudflare.CanonicalDNSName(rec.Name, f.zoneName)
			if rec.Proxied != nil && *rec.Proxied && rec.TTL != 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"errors":  []map[string]any{{"code": 1004, "message": "TTL must be 1 when proxied"}},
				})
				return
			}
			for _, ex := range f.records {
				if ex.ID != id && strings.EqualFold(ex.Type, rec.Type) && strings.EqualFold(ex.Name, rec.Name) && ex.Content == rec.Content {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"success": false,
						"errors":  []map[string]any{{"code": 81058, "message": "An identical record already exists."}},
					})
					return
				}
			}
			for i := range f.records {
				if f.records[i].ID == id {
					rec.ID = id
					f.records[i] = rec
					_ = json.NewEncoder(w).Encode(map[string]any{
						"success": true,
						"result":  rec,
					})
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": false,
				"errors":  []map[string]any{{"code": 81044, "message": "Record not found"}},
			})

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, prefix+"/dns_records/"):
			id := strings.TrimPrefix(r.URL.Path, prefix+"/dns_records/")
			f.deleteCalls = append(f.deleteCalls, id)
			out := make([]cloudflare.DNSRecord, 0, len(f.records))
			for _, ex := range f.records {
				if ex.ID != id {
					out = append(out, ex)
				}
			}
			f.records = out
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result":  map[string]string{"id": id},
			})

		default:
			t.Fatalf("unexpected Cloudflare request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(ts.Close)
	return f, ts
}

func boolPtr(v bool) *bool { return &v }

func aRecordsFor(f *fakeCloudflareAPI, name string) []cloudflare.DNSRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []cloudflare.DNSRecord
	for _, r := range f.records {
		if strings.EqualFold(r.Name, name) && strings.EqualFold(r.Type, "A") {
			out = append(out, r)
		}
	}
	return out
}

func TestSyncImplicitDNSRelativeDomainUpdatesInPlace(t *testing.T) {
	srv, store, _, cleanup := setupTestServer(t)
	defer cleanup()

	inst := seedInstance(t, store) // Name: "myvps", PublicIP: "1.2.3.4"
	if err := store.UpdateInstanceDNSIP(inst.ID, "1.1.1.1"); err != nil {
		t.Fatalf("set dns_last_ip: %v", err)
	}
	inst.PublicIP = "2.2.2.2"
	inst.DNSLastIP = "1.1.1.1"

	f, cfTS := newFakeCloudflareAPI(t, "zone-1", "example.com", []cloudflare.DNSRecord{
		{ID: "a-old", Type: "A", Name: "myvps.example.com", Content: "1.1.1.1", TTL: 120},
		{ID: "aaaa-1", Type: "AAAA", Name: "myvps.example.com", Content: "2001:db8::1", TTL: 120},
	})
	srv.cfBaseURL = cfTS.URL

	// Empty domain -> "myvps" expands to "myvps.example.com" and PATCHes in place.
	results := srv.syncImplicitDNS([]db.Instance{*inst}, "zone-1", "", "tok")
	if len(results) != 1 || results[0]["action"] != "update" || results[0]["error"] != nil {
		t.Fatalf("unexpected results (empty domain): %+v", results)
	}
	if f.postCalls != 0 || f.patchCalls != 1 {
		t.Fatalf("empty domain: post=%d patch=%d, want 0/1", f.postCalls, f.patchCalls)
	}
	gotA := aRecordsFor(f, "myvps.example.com")
	if len(gotA) != 1 || gotA[0].Content != "2.2.2.2" {
		t.Fatalf("empty domain A records = %+v", gotA)
	}

	// Relative domain suffix "sub" -> "myvps.sub.example.com".
	inst2 := db.Instance{ID: "1:ocid1.instance.sub", TenantID: inst.TenantID, Name: "myvps", PublicIP: "3.3.3.3", DNSLastIP: "9.9.9.9"}
	f.mu.Lock()
	f.records = append(f.records, cloudflare.DNSRecord{ID: "a-sub", Type: "A", Name: "myvps.sub.example.com", Content: "9.9.9.9", TTL: 120})
	f.mu.Unlock()
	results = srv.syncImplicitDNS([]db.Instance{inst2}, "zone-1", "sub", "tok")
	if len(results) != 1 || results[0]["action"] != "update" || results[0]["error"] != nil {
		t.Fatalf("unexpected results (relative domain): %+v", results)
	}
	gotSub := aRecordsFor(f, "myvps.sub.example.com")
	if len(gotSub) != 1 || gotSub[0].Content != "3.3.3.3" {
		t.Fatalf("relative domain A records = %+v", gotSub)
	}
}

func TestSyncImplicitDNSSelfHealsDuplicatesAndGuardsCollisions(t *testing.T) {
	srv, store, _, cleanup := setupTestServer(t)
	defer cleanup()

	tenantID := seedTenant(t, store)
	instA := db.Instance{ID: itoa(tenantID) + ":ocid1.instance.a", TenantID: tenantID, Name: "myvps", PublicIP: "2.2.2.2", DNSLastIP: "2.2.2.2"}
	instB := db.Instance{ID: itoa(tenantID) + ":ocid1.instance.b", TenantID: tenantID, Name: "myvps", PublicIP: "5.5.5.5", DNSLastIP: "5.5.5.5"}
	if err := store.UpsertInstance(&instA); err != nil {
		t.Fatalf("upsert A: %v", err)
	}
	if err := store.UpsertInstance(&instB); err != nil {
		t.Fatalf("upsert B: %v", err)
	}

	f, cfTS := newFakeCloudflareAPI(t, "zone-1", "example.com", []cloudflare.DNSRecord{
		{ID: "a-old", Type: "A", Name: "myvps.example.com", Content: "1.1.1.1", TTL: 120},
		{ID: "a-new", Type: "A", Name: "myvps.example.com", Content: "2.2.2.2", TTL: 120},
		{ID: "aaaa-1", Type: "AAAA", Name: "myvps.example.com", Content: "2001:db8::2", TTL: 120},
		{ID: "txt-1", Type: "TXT", Name: "myvps.example.com", Content: "keep-me", TTL: 120},
	})
	srv.cfBaseURL = cfTS.URL

	// Even with DNSLastIP == PublicIP, duplicate A records are cleaned up without 81058,
	// AAAA/TXT stay intact, and instB (same name) is rejected instead of creating a 2nd record.
	results := srv.syncImplicitDNS([]db.Instance{instA, instB}, "zone-1", "example.com", "tok")
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2: %+v", len(results), results)
	}
	if results[0]["action"] != "update" || results[0]["deleted_duplicates"] != 1 || results[0]["error"] != nil {
		t.Fatalf("unexpected dedup result: %+v", results[0])
	}
	if results[1]["action"] != "error" || !strings.Contains(results[1]["error"].(string), "already claimed") {
		t.Fatalf("unexpected collision result: %+v", results[1])
	}
	if f.patchCalls != 0 {
		t.Fatalf("patchCalls = %d, want 0", f.patchCalls)
	}
	gotA := aRecordsFor(f, "myvps.example.com")
	if len(gotA) != 1 || gotA[0].ID != "a-new" || gotA[0].Content != "2.2.2.2" {
		t.Fatalf("got A records = %+v", gotA)
	}
	f.mu.Lock()
	total := len(f.records)
	f.mu.Unlock()
	if total != 3 {
		t.Fatalf("expected 3 records (A+AAAA+TXT), got %d: %+v", total, f.records)
	}
}

func TestSyncBindingToDNSRelativeApexDedupAndGetZoneError(t *testing.T) {
	srv, store, _, cleanup := setupTestServer(t)
	defer cleanup()

	if err := store.SetConfig("cloudflare_token", "tok"); err != nil {
		t.Fatalf("set token: %v", err)
	}
	inst := seedInstance(t, store)

	t.Run("relative and apex bindings update FQDN in place and preserve AAAA/TXT", func(t *testing.T) {
		f, cfTS := newFakeCloudflareAPI(t, "zone-1", "example.com", []cloudflare.DNSRecord{
			{ID: "aaaa-1", Type: "AAAA", Name: "vps1.example.com", Content: "2001:db8::1", TTL: 120},
			{ID: "txt-1", Type: "TXT", Name: "vps1.example.com", Content: "ok", TTL: 120},
			{ID: "a-vps1-old", Type: "A", Name: "vps1.example.com", Content: "1.1.1.1", TTL: 120},
			{ID: "a-vps1-new", Type: "A", Name: "vps1.example.com", Content: "8.8.8.8", TTL: 120},
			{ID: "a-apex-1", Type: "A", Name: "example.com", Content: "3.3.3.3", TTL: 120},
			{ID: "a-apex-2", Type: "A", Name: "example.com", Content: "4.4.4.4", TTL: 120},
		})
		srv.cfBaseURL = cfTS.URL

		inst.PublicIP = "8.8.8.8"
		res := srv.syncBindingToDNS(*inst, db.InstanceDNSBinding{Name: "vps1", ZoneID: "zone-1", TTL: 120, Proxied: false, Enabled: true})
		if res["action"] != "update" || res["error"] != nil || res["deleted_duplicates"] != 1 || res["dns"] != "vps1.example.com" {
			t.Fatalf("relative binding dedup failed: %+v", res)
		}
		if f.patchCalls != 0 {
			t.Fatalf("expected no PATCH when keeping existing newIP, got %d", f.patchCalls)
		}

		res = srv.syncBindingToDNS(*inst, db.InstanceDNSBinding{Name: "@", ZoneID: "zone-1", TTL: 120, Proxied: true, Enabled: true})
		if res["action"] != "update" || res["error"] != nil || res["deleted_duplicates"] != 1 || res["dns"] != "example.com" {
			t.Fatalf("apex binding dedup failed: %+v", res)
		}
		apexA := aRecordsFor(f, "example.com")
		if len(apexA) != 1 || apexA[0].Content != "8.8.8.8" || apexA[0].TTL != 1 || apexA[0].Proxied == nil || !*apexA[0].Proxied {
			t.Fatalf("unexpected apex A record: %+v", apexA)
		}
	})

	t.Run("rejects CNAME conflict", func(t *testing.T) {
		_, cfTS := newFakeCloudflareAPI(t, "zone-c", "example.com", []cloudflare.DNSRecord{
			{ID: "cname-1", Type: "CNAME", Name: "alias.example.com", Content: "other.example.com"},
		})
		srv.cfBaseURL = cfTS.URL

		res := srv.syncBindingToDNS(*inst, db.InstanceDNSBinding{Name: "alias", ZoneID: "zone-c", TTL: 120, Enabled: true})
		if res["action"] != "error" || !strings.Contains(fmt.Sprint(res["error"]), "CNAME") {
			t.Fatalf("expected CNAME error, got %+v", res)
		}
	})

	t.Run("GetZone 403 blocks relative and apex names but allows FQDN", func(t *testing.T) {
		f, cfTS := newFakeCloudflareAPI(t, "zone-403", "example.com", []cloudflare.DNSRecord{
			{ID: "a-1", Type: "A", Name: "vps1.example.com", Content: "1.1.1.1", TTL: 120},
		})
		f.zoneFailCode = http.StatusForbidden
		srv.cfBaseURL = cfTS.URL

		res := srv.syncBindingToDNS(*inst, db.InstanceDNSBinding{Name: "vps1", ZoneID: "zone-403", TTL: 120, Enabled: true})
		if res["action"] != "error" || res["error"] == nil {
			t.Fatalf("expected error for relative name on GetZone 403, got %+v", res)
		}
		res = srv.syncBindingToDNS(*inst, db.InstanceDNSBinding{Name: "@", ZoneID: "zone-403", TTL: 120, Enabled: true})
		if res["action"] != "error" || res["error"] == nil {
			t.Fatalf("expected error for apex on GetZone 403, got %+v", res)
		}
		inst.PublicIP = "6.6.6.6"
		res = srv.syncBindingToDNS(*inst, db.InstanceDNSBinding{Name: "vps1.example.com", ZoneID: "zone-403", TTL: 120, Enabled: true})
		if res["action"] != "update" || res["error"] != nil {
			t.Fatalf("expected FQDN fallback to succeed, got %+v", res)
		}
	})
}

func TestUpdateCfDNSAfterChangeIPLegacyAndBinding(t *testing.T) {
	srv, store, _, cleanup := setupTestServer(t)
	defer cleanup()

	inst := seedInstance(t, store)
	cfg := &db.CfCfg{Name: "friendly-label", Token: "tok-cfg", ZoneID: "zone-1", Enabled: true}
	if err := store.CreateCfCfg(cfg); err != nil {
		t.Fatalf("create cf cfg: %v", err)
	}
	cfgs, _ := store.ListCfCfgs()
	cfgID := cfgs[0].ID

	t.Run("legacy path preserves AAAA before A, updates in place, deduplicates, updates dns_last_ip", func(t *testing.T) {
		f, cfTS := newFakeCloudflareAPI(t, "zone-1", "example.com", []cloudflare.DNSRecord{
			{ID: "aaaa-1", Type: "AAAA", Name: "web.example.com", Content: "2001:db8::9", TTL: 120},
			{ID: "a-1", Type: "A", Name: "web.example.com", Content: "1.1.1.1", TTL: 120},
			{ID: "a-2", Type: "A", Name: "web.example.com", Content: "2.2.2.2", TTL: 120},
		})
		srv.cfBaseURL = cfTS.URL

		if err := srv.updateCfDNSAfterChangeIP(inst.TenantID, cfgID, inst.ID, "web", "example.com", "7.7.7.7", boolPtr(false), 120, "updated"); err != nil {
			t.Fatalf("updateCfDNSAfterChangeIP legacy: %v", err)
		}
		if f.postCalls != 0 || f.patchCalls != 1 {
			t.Fatalf("legacy should PATCH in place (not DELETE+POST): post=%d patch=%d", f.postCalls, f.patchCalls)
		}
		gotA := aRecordsFor(f, "web.example.com")
		if len(gotA) != 1 || gotA[0].ID != "a-1" || gotA[0].Content != "7.7.7.7" {
			t.Fatalf("unexpected web A records: %+v", gotA)
		}
		f.mu.Lock()
		hasAAAA := false
		for _, r := range f.records {
			if r.ID == "aaaa-1" {
				hasAAAA = true
			}
		}
		f.mu.Unlock()
		if !hasAAAA {
			t.Fatal("AAAA record was wrongly deleted!")
		}
		reloaded, _ := store.GetInstanceByID(inst.ID)
		if reloaded.DNSLastIP != "7.7.7.7" {
			t.Fatalf("dns_last_ip = %q, want 7.7.7.7", reloaded.DNSLastIP)
		}
	})

	t.Run("legacy prefix @ resolves to zone apex", func(t *testing.T) {
		f, cfTS := newFakeCloudflareAPI(t, "zone-1", "example.com", []cloudflare.DNSRecord{
			{ID: "a-apex", Type: "A", Name: "example.com", Content: "1.1.1.1", TTL: 120},
		})
		srv.cfBaseURL = cfTS.URL

		if err := srv.updateCfDNSAfterChangeIP(inst.TenantID, cfgID, inst.ID, "@", "", "8.8.4.4", boolPtr(false), 120, ""); err != nil {
			t.Fatalf("updateCfDNSAfterChangeIP apex: %v", err)
		}
		gotA := aRecordsFor(f, "example.com")
		if len(gotA) != 1 || gotA[0].ID != "a-apex" || gotA[0].Content != "8.8.4.4" {
			t.Fatalf("unexpected apex A records: %+v", gotA)
		}
	})

	t.Run("binding path updates binding and dns_last_ip", func(t *testing.T) {
		f, cfTS := newFakeCloudflareAPI(t, "zone-1", "example.com", []cloudflare.DNSRecord{
			{ID: "a-bind", Type: "A", Name: "myvps.example.com", Content: "1.1.1.1", TTL: 120},
		})
		srv.cfBaseURL = cfTS.URL

		b := &db.InstanceDNSBinding{
			InstanceID: inst.ID,
			TenantID:   inst.TenantID,
			Name:       "myvps",
			CfCfgID:    cfgID,
			ZoneID:     "zone-1",
			TTL:        120,
			Enabled:    true,
		}
		if err := store.CreateInstanceDNSBinding(b); err != nil {
			t.Fatalf("create binding: %v", err)
		}
		if err := srv.updateCfDNSAfterChangeIP(inst.TenantID, 0, inst.OCID, "ignored", "", "9.9.4.4", nil, 0, ""); err != nil {
			t.Fatalf("updateCfDNSAfterChangeIP binding: %v", err)
		}
		gotA := aRecordsFor(f, "myvps.example.com")
		if len(gotA) != 1 || gotA[0].Content != "9.9.4.4" {
			t.Fatalf("unexpected binding A records: %+v", gotA)
		}
		reloaded, _ := store.GetInstanceByID(inst.ID)
		if reloaded.DNSLastIP != "9.9.4.4" {
			t.Fatalf("dns_last_ip = %q, want 9.9.4.4", reloaded.DNSLastIP)
		}
	})
}

func TestHandleCloudflareOCISync(t *testing.T) {
	srv, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	if err := store.SetConfig("cloudflare_token", "tok-global"); err != nil {
		t.Fatalf("set token: %v", err)
	}
	inst := seedInstance(t, store) // Name: "myvps", PublicIP: "1.2.3.4"

	f, cfTS := newFakeCloudflareAPI(t, "zone-1", "example.com", []cloudflare.DNSRecord{
		{ID: "aaaa-1", Type: "AAAA", Name: "myvps.example.com", Content: "2001:db8::1", TTL: 120},
		{ID: "txt-1", Type: "TXT", Name: "myvps.example.com", Content: "keep", TTL: 120},
		{ID: "a-1", Type: "A", Name: "myvps.example.com", Content: "1.1.1.1", TTL: 120},
		{ID: "a-2", Type: "A", Name: "myvps.example.com", Content: "2.2.2.2", TTL: 120},
	})
	srv.cfBaseURL = cfTS.URL

	// add skips existing FQDN even when domain is omitted.
	addBody := fmt.Sprintf(`{"tenant_id":%d,"zone_id":"zone-1","domain":"","action":"add"}`, inst.TenantID)
	resp := authedReq(t, ts, http.MethodPost, "/api/cloudflare/oci-sync", addBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oci-sync add: status %d", resp.StatusCode)
	}
	var addOut struct {
		Results []map[string]any `json:"results"`
	}
	decodeJSON(t, resp, &addOut)
	if len(addOut.Results) != 1 || addOut.Results[0]["action"] != "skip" {
		t.Fatalf("oci-sync add results = %+v", addOut.Results)
	}

	// update updates and deduplicates A records, leaving AAAA/TXT untouched.
	updBody := fmt.Sprintf(`{"tenant_id":%d,"zone_id":"zone-1","domain":"","action":"update"}`, inst.TenantID)
	resp = authedReq(t, ts, http.MethodPost, "/api/cloudflare/oci-sync", updBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oci-sync update: status %d", resp.StatusCode)
	}
	resp.Body.Close()
	gotA := aRecordsFor(f, "myvps.example.com")
	if len(gotA) != 1 || gotA[0].Content != "1.2.3.4" {
		t.Fatalf("after oci-sync update A records = %+v", gotA)
	}

	// Add a second A record, then remove must delete ALL A records while leaving AAAA/TXT.
	f.mu.Lock()
	f.records = append(f.records, cloudflare.DNSRecord{ID: "a-extra", Type: "A", Name: "myvps.example.com", Content: "9.9.9.9", TTL: 120})
	f.mu.Unlock()
	rmBody := fmt.Sprintf(`{"tenant_id":%d,"zone_id":"zone-1","domain":"","action":"remove"}`, inst.TenantID)
	resp = authedReq(t, ts, http.MethodPost, "/api/cloudflare/oci-sync", rmBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oci-sync remove: status %d", resp.StatusCode)
	}
	var rmOut struct {
		Results []map[string]any `json:"results"`
	}
	decodeJSON(t, resp, &rmOut)
	if len(rmOut.Results) != 1 || rmOut.Results[0]["action"] != "remove" || rmOut.Results[0]["deleted"] != float64(2) {
		t.Fatalf("oci-sync remove results = %+v", rmOut.Results)
	}
	if len(aRecordsFor(f, "myvps.example.com")) != 0 {
		t.Fatalf("expected all A records deleted, got %+v", f.records)
	}
	f.mu.Lock()
	remaining := len(f.records)
	f.mu.Unlock()
	if remaining != 2 {
		t.Fatalf("expected AAAA+TXT preserved (2 records), got %d: %+v", remaining, f.records)
	}
}

func TestApplyRecentIPOverridesLocked(t *testing.T) {
	srv := &Server{
		dnsIPOverrides: make(map[string]dnsIPOverride),
	}
	cycleStart := time.Now()
	all := []db.Instance{
		{ID: "1:inst-a", Name: "a", PublicIP: "1.1.1.1"},
		{ID: "1:inst-b", Name: "b", PublicIP: "2.2.2.2"},
		{ID: "1:inst-c", Name: "c", PublicIP: "3.3.3.3"},
	}
	// inst-b was temporarily omitted from resolved (mid-swap no public IP).
	resolved := []db.Instance{
		{ID: "1:inst-a", Name: "a", PublicIP: "1.1.1.1"},
		{ID: "1:inst-c", Name: "c", PublicIP: "3.3.3.3"},
	}

	srv.dnsOpMu.Lock()
	srv.dnsIPOverrides["1:inst-a"] = dnsIPOverride{ip: "10.0.0.1", at: cycleStart.Add(10 * time.Millisecond)}
	srv.dnsIPOverrides["1:inst-b"] = dnsIPOverride{ip: "10.0.0.2", at: cycleStart.Add(20 * time.Millisecond)}
	srv.dnsIPOverrides["1:inst-c"] = dnsIPOverride{ip: "10.0.0.3", at: cycleStart.Add(-1 * time.Second)} // predates cycle
	got := srv.applyRecentIPOverridesLocked(all, resolved, cycleStart)
	srv.dnsOpMu.Unlock()

	if len(got) != 3 {
		t.Fatalf("got %d instances, want 3: %+v", len(got), got)
	}
	byID := map[string]string{}
	for _, inst := range got {
		byID[inst.ID] = inst.PublicIP
	}
	if byID["1:inst-a"] != "10.0.0.1" {
		t.Fatalf("inst-a IP = %q, want 10.0.0.1", byID["1:inst-a"])
	}
	if byID["1:inst-b"] != "10.0.0.2" {
		t.Fatalf("inst-b IP = %q, want 10.0.0.2", byID["1:inst-b"])
	}
	if byID["1:inst-c"] != "3.3.3.3" {
		t.Fatalf("inst-c IP = %q, want 3.3.3.3 (predated cycle)", byID["1:inst-c"])
	}
}

func TestReconcileARecordMetadataAndRetryPolicy(t *testing.T) {
	t.Run("updates TTL and Comment when IP is unchanged", func(t *testing.T) {
		f, ts := newFakeCloudflareAPI(t, "zone-1", "example.com", []cloudflare.DNSRecord{
			{ID: "a-1", Type: "A", Name: "vps.example.com", Content: "1.2.3.4", TTL: 120, Proxied: boolPtr(false), Comment: "old"},
		})
		cf := cloudflare.NewWithBaseURL("tok", ts.URL)

		res, err := reconcileARecord(cf, "zone-1", f.records, aRecordDesired{
			FQDN:    "vps.example.com",
			IP:      "1.2.3.4",
			Proxied: boolPtr(false),
			TTL:     300,
			Comment: "new-comment",
			Retries: 2,
		})
		if err != nil || res.Action != "update" || f.patchCalls != 1 {
			t.Fatalf("expected metadata PATCH update, got res=%+v err=%v patchCalls=%d", res, err, f.patchCalls)
		}
		if f.records[0].TTL != 300 || f.records[0].Comment != "new-comment" {
			t.Fatalf("metadata not updated: %+v", f.records[0])
		}
	})

	t.Run("does not retry permanent 400 error", func(t *testing.T) {
		var attempts int
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":9999,"message":"bad request"}]}`))
		}))
		defer ts.Close()
		cf := cloudflare.NewWithBaseURL("tok", ts.URL)

		_, err := reconcileARecord(cf, "zone-1", nil, aRecordDesired{
			FQDN:    "vps.example.com",
			IP:      "1.2.3.4",
			TTL:     120,
			Retries: 3,
		})
		if err == nil || attempts != 1 {
			t.Fatalf("expected single attempt on 400, got attempts=%d err=%v", attempts, err)
		}
	})

	t.Run("retries transient 502 on delete", func(t *testing.T) {
		var delAttempts int
		records := []cloudflare.DNSRecord{
			{ID: "a-keep", Type: "A", Name: "vps.example.com", Content: "2.2.2.2", TTL: 120},
			{ID: "a-dup", Type: "A", Name: "vps.example.com", Content: "1.1.1.1", TTL: 120},
		}
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodDelete {
				delAttempts++
				if delAttempts == 1 {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = w.Write([]byte("<html>502</html>"))
					return
				}
				_, _ = w.Write([]byte(`{"success":true,"result":{"id":"a-dup"}}`))
				return
			}
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}))
		defer ts.Close()
		cf := cloudflare.NewWithBaseURL("tok", ts.URL)

		res, err := reconcileARecord(cf, "zone-1", records, aRecordDesired{
			FQDN:    "vps.example.com",
			IP:      "2.2.2.2",
			TTL:     120,
			Retries: 2,
		})
		if err != nil || delAttempts != 2 || res.Deleted != 1 {
			t.Fatalf("expected retryable delete to succeed on attempt 2, got err=%v attempts=%d deleted=%d", err, delAttempts, res.Deleted)
		}
	})
}

func TestCloudflareUpdateIPAndOCISyncBatchAndClearCaches(t *testing.T) {
	srv, store, ts, cleanup := setupTestServer(t)
	defer cleanup()

	if err := store.SetConfig("cloudflare_token", "tok-global"); err != nil {
		t.Fatalf("set token: %v", err)
	}
	tenantID := seedTenant(t, store)
	inst1 := &db.Instance{ID: itoa(tenantID) + ":ocid1.i1", TenantID: tenantID, OCID: "ocid1.i1", Name: "vm1", PublicIP: "1.1.1.1"}
	inst2 := &db.Instance{ID: itoa(tenantID) + ":ocid1.i2", TenantID: tenantID, OCID: "ocid1.i2", Name: "vm2", PublicIP: "2.2.2.2"}
	if err := store.UpsertInstance(inst1); err != nil {
		t.Fatalf("upsert inst1: %v", err)
	}
	if err := store.UpsertInstance(inst2); err != nil {
		t.Fatalf("upsert inst2: %v", err)
	}

	var listCalls int
	f, cfTS := newFakeCloudflareAPI(t, "zone-1", "example.com", []cloudflare.DNSRecord{
		{ID: "a-1", Type: "A", Name: "vm1.example.com", Content: "9.9.9.1", TTL: 120},
		{ID: "a-1-dup", Type: "A", Name: "vm1.example.com", Content: "9.9.9.9", TTL: 120},
		{ID: "a-2", Type: "A", Name: "vm2.example.com", Content: "9.9.9.2", TTL: 120},
	})
	// Wrap the fake CF handler to count ListDNSRecords calls.
	origHandler := cfTS.Config.Handler
	cfTS.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/dns_records") {
			listCalls++
		}
		origHandler.ServeHTTP(w, r)
	})
	srv.cfBaseURL = cfTS.URL

	// Invalid zoneId rejected.
	resp := authedReq(t, ts, http.MethodPost, "/api/cloudflare/update-ip", `{"zoneId":"bad/zone","name":"vm1","newIp":"3.3.3.3"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid zoneId update-ip: got %d, want 400", resp.StatusCode)
	}

	// update-ip resolves relative name and deduplicates.
	resp = authedReq(t, ts, http.MethodPost, "/api/cloudflare/update-ip", `{"zoneId":"zone-1","name":"vm1","newIp":"3.3.3.3"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update-ip: got %d, want 200", resp.StatusCode)
	}
	if got := aRecordsFor(f, "vm1.example.com"); len(got) != 1 || got[0].Content != "3.3.3.3" {
		t.Fatalf("after update-ip A records = %+v", got)
	}

	// oci-sync update fetches ListDNSRecords only once for both instances and updates dns_last_ip.
	listCalls = 0
	body := fmt.Sprintf(`{"tenant_id":%d,"zone_id":"zone-1","domain":"example.com","action":"update"}`, tenantID)
	resp = authedReq(t, ts, http.MethodPost, "/api/cloudflare/oci-sync", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oci-sync update: status %d", resp.StatusCode)
	}
	resp.Body.Close()
	if listCalls != 1 {
		t.Fatalf("expected 1 ListDNSRecords call for multi-instance oci-sync update, got %d", listCalls)
	}
	r1, _ := store.GetInstanceByID(inst1.ID)
	r2, _ := store.GetInstanceByID(inst2.ID)
	if r1.DNSLastIP != "1.1.1.1" || r2.DNSLastIP != "2.2.2.2" {
		t.Fatalf("dns_last_ip not persisted: r1=%q r2=%q", r1.DNSLastIP, r2.DNSLastIP)
	}

	// clearDNSCaches empties both cached zone names and IP overrides.
	srv.cacheZoneName("zone-1", "example.com")
	srv.recordChangedIP(inst1.ID, "8.8.8.8")
	srv.clearDNSCaches()
	if z := srv.cachedZoneName("zone-1"); z != "" {
		t.Fatalf("expected empty cached zone name after clearDNSCaches, got %q", z)
	}
	srv.dnsOpMu.Lock()
	nOverrides := len(srv.dnsIPOverrides)
	srv.dnsOpMu.Unlock()
	if nOverrides != 0 {
		t.Fatalf("expected 0 IP overrides after clearDNSCaches, got %d", nOverrides)
	}
}
