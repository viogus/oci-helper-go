package handler

import (
	"errors"
	"testing"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/core"

	"github.com/viogus/oci-helper-go/internal/db"
)

// TestApplyLivePublicIP pins the invariant that makes dns-auto-sync a DDNS loop
// rather than a "replicate the database" loop: the value that reaches the
// reconciler always comes from OCI's current VNIC state. When that state cannot
// be read, the stored instances.public_ip must NOT be used as a fallback — using
// it is what let the loop restore a dead record after every deletion.
func TestApplyLivePublicIP(t *testing.T) {
	stale := db.Instance{ID: "1:ocid1.instance.oc1..aaaa", Name: "stale-inst", PublicIP: "203.0.113.10"}

	tests := []struct {
		name   string
		vnics  []core.Vnic
		err    error
		wantIP string
		wantOK bool
	}{
		{
			name:   "live IP replaces the stale stored value",
			vnics:  []core.Vnic{{PublicIp: common.String("198.51.100.24")}},
			wantIP: "198.51.100.24",
			wantOK: true,
		},
		{
			name: "secondary VNIC provides live IP when primary has none",
			vnics: []core.Vnic{
				{PrivateIp: common.String("10.0.0.2")},
				{PublicIp: common.String("198.51.100.99")},
			},
			wantIP: "198.51.100.99",
			wantOK: true,
		},
		{
			name:   "OCI error yields no reading, never the stored value",
			vnics:  nil,
			err:    errors.New("oci: 404 NotAuthorizedOrNotFound"),
			wantIP: stale.PublicIP,
			wantOK: false,
		},
		{
			name:   "no VNIC attached yields no reading",
			vnics:  nil,
			wantIP: stale.PublicIP,
			wantOK: false,
		},
		{
			name:   "VNIC without a public IP yields no reading",
			vnics:  []core.Vnic{{PrivateIp: common.String("10.0.0.2")}},
			wantIP: stale.PublicIP,
			wantOK: false,
		},
		{
			name:   "empty public IP string yields no reading",
			vnics:  []core.Vnic{{PublicIp: common.String("")}},
			wantIP: stale.PublicIP,
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := applyLivePublicIP(stale, tc.vnics, tc.err)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if got.PublicIP != tc.wantIP {
				t.Fatalf("PublicIP = %q, want %q", got.PublicIP, tc.wantIP)
			}
			// A rejected reading must leave the instance untouched, so that a
			// caller which ignores ok cannot accidentally publish the old IP.
			if !ok && got.PublicIP != stale.PublicIP {
				t.Fatalf("rejected reading mutated PublicIP to %q", got.PublicIP)
			}
		})
	}
}

// TestApplyLivePublicIPKeepsIdentity guards against the resolver dropping fields
// the reconcilers rely on (name for record naming, dns_last_ip for change
// detection, ID for bindings).
func TestApplyLivePublicIPKeepsIdentity(t *testing.T) {
	in := db.Instance{ID: "7:ocid1.instance.oc1..bbbb", TenantID: 7, Name: "inst-a", DNSLastIP: "10.9.9.9"}
	got, ok := applyLivePublicIP(in, []core.Vnic{{PublicIp: common.String("1.2.3.4")}}, nil)
	if !ok {
		t.Fatal("expected a reading")
	}
	if got.ID != in.ID || got.TenantID != in.TenantID || got.Name != in.Name || got.DNSLastIP != in.DNSLastIP {
		t.Fatalf("identity fields changed: %+v", got)
	}
}
