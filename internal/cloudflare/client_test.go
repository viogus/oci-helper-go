package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestCanonicalDNSName(t *testing.T) {
	tests := []struct {
		name     string
		record   string
		zoneName string
		want     string
	}{
		{name: "apex marker", record: "@", zoneName: "example.com", want: "example.com"},
		{name: "apex with trailing dot", record: "@", zoneName: "EXAMPLE.COM.", want: "example.com"},
		{name: "empty record", record: "", zoneName: "example.com", want: "example.com"},
		{name: "single-label relative", record: "vps1", zoneName: "example.com", want: "vps1.example.com"},
		{name: "multi-label relative", record: "vps1.sub", zoneName: "example.com", want: "vps1.sub.example.com"},
		{name: "already FQDN", record: "VPS1.Example.COM.", zoneName: "example.com", want: "vps1.example.com"},
		{name: "zone name itself", record: "Example.com.", zoneName: "example.com", want: "example.com"},
		{name: "non-boundary suffix", record: "myexample.com", zoneName: "example.com", want: "myexample.com.example.com"},
		{name: "empty zone", record: "VPS1.Example.COM.", zoneName: "", want: "vps1.example.com"},
		{name: "apex without zone", record: "@", zoneName: "", want: "@"},
		{name: "whitespace trimmed", record: "  vps1  ", zoneName: "  example.com  ", want: "vps1.example.com"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := CanonicalDNSName(tc.record, tc.zoneName)
			if got != tc.want {
				t.Fatalf("CanonicalDNSName(%q, %q) = %q, want %q", tc.record, tc.zoneName, got, tc.want)
			}
		})
	}
}

type fakeCFServer struct {
	mu           sync.Mutex
	zoneID       string
	zoneName     string
	records      []DNSRecord
	nextID       int
	zoneFailCode int
	patchCalls   int
	postCalls    int
	deleteCalls  []string
}

func newFakeCFServer(t *testing.T, zoneID, zoneName string, initial []DNSRecord) (*fakeCFServer, *httptest.Server) {
	t.Helper()
	f := &fakeCFServer{
		zoneID:   zoneID,
		zoneName: zoneName,
		records:  append([]DNSRecord(nil), initial...),
		nextID:   100,
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		defer f.mu.Unlock()

		prefix := "/zones/" + f.zoneID
		switch {
		case r.Method == http.MethodGet && r.URL.Path == prefix:
			if f.zoneFailCode != 0 {
				w.WriteHeader(f.zoneFailCode)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"errors":  []map[string]any{{"code": 10000, "message": "Authentication error"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result":  Zone{ID: f.zoneID, Name: f.zoneName},
			})

		case r.Method == http.MethodGet && r.URL.Path == prefix+"/dns_records":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result":  f.records,
			})

		case r.Method == http.MethodPost && r.URL.Path == prefix+"/dns_records":
			f.postCalls++
			var rec DNSRecord
			if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
				t.Fatalf("decode POST: %v", err)
			}
			rec.Name = CanonicalDNSName(rec.Name, f.zoneName)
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
			rec.ID = "rec-" + string(rune('a'+(f.nextID%26))) + "-" + rec.Content
			f.records = append(f.records, rec)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result":  rec,
			})

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, prefix+"/dns_records/"):
			f.patchCalls++
			id := strings.TrimPrefix(r.URL.Path, prefix+"/dns_records/")
			var rec DNSRecord
			if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
				t.Fatalf("decode PATCH: %v", err)
			}
			rec.Name = CanonicalDNSName(rec.Name, f.zoneName)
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
			out := make([]DNSRecord, 0, len(f.records))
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
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(ts.Close)
	return f, ts
}

func boolPtr(v bool) *bool { return &v }

func TestGetZoneAndUpdateDNSRecordIP(t *testing.T) {
	t.Run("relative name and apex update FQDN in place and preserve AAAA/TXT", func(t *testing.T) {
		f, ts := newFakeCFServer(t, "zone-1", "example.com", []DNSRecord{
			{ID: "aaaa-1", Type: "AAAA", Name: "vps1.example.com", Content: "2001:db8::1", TTL: 120},
			{ID: "txt-1", Type: "TXT", Name: "vps1.example.com", Content: "v=spf1 -all", TTL: 120},
			{ID: "a-vps1", Type: "A", Name: "vps1.example.com", Content: "1.1.1.1", TTL: 120},
			{ID: "a-apex", Type: "A", Name: "example.com", Content: "2.2.2.2", TTL: 300, Proxied: boolPtr(true)},
		})
		c := NewWithBaseURL("tok", ts.URL)

		z, err := c.GetZone("zone-1")
		if err != nil || z.Name != "example.com" {
			t.Fatalf("GetZone = (%+v, %v), want example.com", z, err)
		}

		if err := c.UpdateDNSRecordIP("zone-1", "vps1", "3.3.3.3"); err != nil {
			t.Fatalf("UpdateDNSRecordIP relative: %v", err)
		}
		if err := c.UpdateDNSRecordIP("zone-1", "@", "4.4.4.4"); err != nil {
			t.Fatalf("UpdateDNSRecordIP apex: %v", err)
		}

		if len(f.records) != 4 {
			t.Fatalf("got %d records, want 4: %+v", len(f.records), f.records)
		}
		if f.records[0].ID != "aaaa-1" || f.records[1].ID != "txt-1" {
			t.Fatalf("non-A records modified: %+v", f.records)
		}
		if f.records[2].Content != "3.3.3.3" || f.records[2].Name != "vps1.example.com" {
			t.Fatalf("vps1 record = %+v", f.records[2])
		}
		if f.records[3].Content != "4.4.4.4" || f.records[3].TTL != 1 || f.records[3].Proxied == nil || !*f.records[3].Proxied {
			t.Fatalf("apex proxied record = %+v", f.records[3])
		}
	})

	t.Run("deduplicates old+new without triggering 81058", func(t *testing.T) {
		f, ts := newFakeCFServer(t, "zone-1", "example.com", []DNSRecord{
			{ID: "a-old", Type: "A", Name: "vps1.example.com", Content: "1.1.1.1", TTL: 120},
			{ID: "a-new", Type: "A", Name: "vps1.example.com", Content: "9.9.9.9", TTL: 120},
		})
		c := NewWithBaseURL("tok", ts.URL)

		if err := c.UpdateDNSRecordIP("zone-1", "vps1.example.com", "9.9.9.9"); err != nil {
			t.Fatalf("UpdateDNSRecordIP dedup old+new: %v", err)
		}
		if f.patchCalls != 0 {
			t.Fatalf("patchCalls = %d, want 0 (should keep existing newIP)", f.patchCalls)
		}
		if len(f.records) != 1 || f.records[0].ID != "a-new" || f.records[0].Content != "9.9.9.9" {
			t.Fatalf("unexpected records: %+v", f.records)
		}
	})

	t.Run("deduplicates old1+old2 by patching first and deleting second", func(t *testing.T) {
		f, ts := newFakeCFServer(t, "zone-1", "example.com", []DNSRecord{
			{ID: "a-1", Type: "A", Name: "vps1.example.com", Content: "1.1.1.1", TTL: 120},
			{ID: "a-2", Type: "A", Name: "vps1.example.com", Content: "2.2.2.2", TTL: 120},
		})
		c := NewWithBaseURL("tok", ts.URL)

		if err := c.UpdateDNSRecordIP("zone-1", "vps1", "9.9.9.9"); err != nil {
			t.Fatalf("UpdateDNSRecordIP dedup old1+old2: %v", err)
		}
		if f.patchCalls != 1 {
			t.Fatalf("patchCalls = %d, want 1", f.patchCalls)
		}
		if len(f.records) != 1 || f.records[0].ID != "a-1" || f.records[0].Content != "9.9.9.9" {
			t.Fatalf("unexpected records: %+v", f.records)
		}
	})

	t.Run("rejects CNAME conflict and reports missing record", func(t *testing.T) {
		_, ts := newFakeCFServer(t, "zone-1", "example.com", []DNSRecord{
			{ID: "cname-1", Type: "CNAME", Name: "alias.example.com", Content: "target.example.com"},
		})
		c := NewWithBaseURL("tok", ts.URL)

		if err := c.UpdateDNSRecordIP("zone-1", "alias", "1.2.3.4"); err == nil || !strings.Contains(err.Error(), "CNAME") {
			t.Fatalf("expected CNAME conflict error, got %v", err)
		}
		if err := c.UpdateDNSRecordIP("zone-1", "missing", "1.2.3.4"); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not found error, got %v", err)
		}
	})

	t.Run("returns error when GetZone fails for relative or apex name", func(t *testing.T) {
		f, ts := newFakeCFServer(t, "zone-1", "example.com", []DNSRecord{
			{ID: "a-1", Type: "A", Name: "vps1.example.com", Content: "1.1.1.1"},
		})
		f.zoneFailCode = http.StatusForbidden
		c := NewWithBaseURL("tok", ts.URL)

		if err := c.UpdateDNSRecordIP("zone-1", "vps1", "2.2.2.2"); err == nil {
			t.Fatal("expected error for relative name when GetZone fails")
		}
		if err := c.UpdateDNSRecordIP("zone-1", "@", "2.2.2.2"); err == nil {
			t.Fatal("expected error for apex name when GetZone fails")
		}
		if err := c.UpdateDNSRecordIP("zone-1", "vps1.example.com", "2.2.2.2"); err != nil {
			t.Fatalf("expected FQDN fallback to succeed, got %v", err)
		}
	})
}

func TestClientHardening(t *testing.T) {
	t.Run("escapes zone/record IDs and rejects empty IDs", func(t *testing.T) {
		var gotPaths []string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPaths = append(gotPaths, r.URL.EscapedPath())
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"result":[]}`))
		}))
		defer ts.Close()
		c := NewWithBaseURL("tok", ts.URL)

		if _, err := c.GetZone(""); err == nil {
			t.Fatal("expected error for empty zone ID in GetZone")
		}
		if _, err := c.ListDNSRecords(""); err == nil {
			t.Fatal("expected error for empty zone ID in ListDNSRecords")
		}
		if _, err := c.UpdateDNSRecord("z", "", DNSRecord{}); err == nil {
			t.Fatal("expected error for empty record ID in UpdateDNSRecord")
		}
		if err := c.DeleteDNSRecord("z", ""); err == nil {
			t.Fatal("expected error for empty record ID in DeleteDNSRecord")
		}
		_, _ = c.ListDNSRecords("a/b?c=1")
		if len(gotPaths) != 1 || !strings.Contains(gotPaths[0], "a%2Fb%3Fc=1") {
			t.Fatalf("expected escaped zone ID path, got %v", gotPaths)
		}
	})

	t.Run("non-JSON HTTP 502 returns APIError", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>502 Bad Gateway</html>"))
		}))
		defer ts.Close()
		c := NewWithBaseURL("tok", ts.URL)

		_, err := c.GetZone("zone-1")
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadGateway {
			t.Fatalf("expected 502 APIError, got %T %v", err, err)
		}
		if !IsRetryable(err) {
			t.Fatalf("502 should be retryable: %v", err)
		}
	})

	t.Run("IsRetryable classifies errors properly", func(t *testing.T) {
		if IsRetryable(nil) {
			t.Fatal("nil must not be retryable")
		}
		if IsRetryable(context.Canceled) {
			t.Fatal("context.Canceled must not be retryable")
		}
		for _, code := range []int{400, 403, 404} {
			if IsRetryable(&APIError{StatusCode: code, Code: 81058, Message: "bad"}) {
				t.Fatalf("HTTP %d must not be retryable", code)
			}
		}
		for _, code := range []int{429, 500, 502, 503} {
			if !IsRetryable(&APIError{StatusCode: code, Message: "transient"}) {
				t.Fatalf("HTTP %d must be retryable", code)
			}
		}
		if !IsRetryable(errors.New("dial tcp: i/o timeout")) {
			t.Fatal("transport error should be retryable")
		}
	})

	t.Run("WithContext cancels request", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer ts.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c := NewWithBaseURL("tok", ts.URL).WithContext(ctx)
		if _, err := c.GetZone("zone-1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("UpdateDNSRecordIPWithZone skips GetZone", func(t *testing.T) {
		f, ts := newFakeCFServer(t, "zone-1", "example.com", []DNSRecord{
			{ID: "a-1", Type: "A", Name: "vps1.example.com", Content: "1.1.1.1", TTL: 120},
		})
		f.zoneFailCode = http.StatusForbidden // GetZone would fail if called
		c := NewWithBaseURL("tok", ts.URL)
		if err := c.UpdateDNSRecordIPWithZone("zone-1", "example.com", "vps1", "5.5.5.5"); err != nil {
			t.Fatalf("UpdateDNSRecordIPWithZone: %v", err)
		}
		if f.records[0].Content != "5.5.5.5" {
			t.Fatalf("record content = %q, want 5.5.5.5", f.records[0].Content)
		}
	})
}
