package oci

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/core"
	"github.com/oracle/oci-go-sdk/v65/monitoring"
)

func testRSAPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	der := x509.MarshalPKCS1PrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der}))
}

// TestFetchInstancesTrafficDetailNoRace exercises concurrent VNIC discovery and
// monitoring queries across 15 instances under -race to verify there is no
// interceptor data race on c.compute.Interceptor.
func TestFetchInstancesTrafficDetailNoRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/vnicAttachments"):
			instID := r.URL.Query().Get("instanceId")
			suffix := strings.TrimPrefix(instID, "ocid1.instance.oc1.iad.")
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":             "ocid1.vnicattachment.oc1.iad." + suffix,
				"instanceId":     instID,
				"vnicId":         "ocid1.vnic.oc1.iad." + suffix,
				"compartmentId":  "ocid1.tenancy.oc1..test",
				"lifecycleState": "ATTACHED",
			}})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/vnics/"):
			vnicID := strings.TrimPrefix(r.URL.Path, "/20160918/vnics/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             vnicID,
				"displayName":    "primary",
				"compartmentId":  "ocid1.tenancy.oc1..test",
				"lifecycleState": "AVAILABLE",
				"isPrimary":      true,
			})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/metrics/actions/summarizeMetricsData"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"aggregatedDatapoints": []map[string]any{{
					"timestamp": time.Now().UTC().Format(time.RFC3339),
					"value":     1024,
				}},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := common.NewRawConfigurationProvider(
		"ocid1.tenancy.oc1..test",
		"ocid1.user.oc1..test",
		"us-ashburn-1",
		"aa:bb:cc:dd:ee:ff",
		testRSAPEM(t),
		nil,
	)
	comp, err := core.NewComputeClientWithConfigurationProvider(cfg)
	if err != nil {
		t.Fatalf("compute client: %v", err)
	}
	vcn, err := core.NewVirtualNetworkClientWithConfigurationProvider(cfg)
	if err != nil {
		t.Fatalf("vcn client: %v", err)
	}
	mon, err := monitoring.NewMonitoringClientWithConfigurationProvider(cfg)
	if err != nil {
		t.Fatalf("monitoring client: %v", err)
	}
	comp.Host = srv.URL
	vcn.Host = srv.URL
	mon.Host = srv.URL
	comp.HTTPClient = srv.Client()
	vcn.HTTPClient = srv.Client()
	mon.HTTPClient = srv.Client()

	c := &Client{compute: comp, vcn: vcn, monitoring: mon}

	refs := make([]InstanceTrafficRef, 15)
	for i := range refs {
		refs[i] = InstanceTrafficRef{
			OCID: fmt.Sprintf("ocid1.instance.oc1.iad.test%d", i),
			Name: fmt.Sprintf("inst-%d", i),
		}
	}
	end := time.Now().UTC()
	start := end.Add(-1 * time.Hour)
	detail, err := c.FetchInstancesTrafficDetail(context.Background(), "ocid1.tenancy.oc1..test", "us-ashburn-1", refs, start, end)
	if err != nil {
		t.Fatalf("FetchInstancesTrafficDetail: %v", err)
	}
	if len(detail.Stats) != 15 {
		t.Fatalf("got %d instances, want 15", len(detail.Stats))
	}
	if detail.UnreadableVNICs != 0 || detail.FailedMetrics != 0 {
		t.Fatalf("unexpected failures: unreadable=%d failedMetrics=%d", detail.UnreadableVNICs, detail.FailedMetrics)
	}
	for _, st := range detail.Stats {
		if len(st.Vnics) != 1 || st.Inbound <= 0 || st.Outbound <= 0 {
			t.Fatalf("unexpected stat: %+v", st)
		}
	}
}

func TestGetProxyTransportRedactsCredentialsOnError(t *testing.T) {
	raw := "http://supersecretuser:supersecretpass@bad host:9999"
	_, err := getProxyTransport(raw)
	if err == nil {
		t.Fatal("expected error for invalid proxy URL")
	}
	if strings.Contains(err.Error(), "supersecretuser") || strings.Contains(err.Error(), "supersecretpass") {
		t.Fatalf("proxy error leaked credentials: %v", err)
	}
	if _, err := getProxyTransport("ftp://example.com:21"); err == nil {
		t.Fatal("expected error for non-http(s) proxy scheme")
	}
}
