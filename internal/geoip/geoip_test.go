package geoip

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// pointProviders swaps the provider endpoint for the duration of a test.
func pointProviders(t *testing.T, whoisURL string) {
	t.Helper()
	oldWhois := ipwhoisBase
	ipwhoisBase = whoisURL
	t.Cleanup(func() {
		ipwhoisBase = oldWhois
	})
}

func TestLookup_PrivateIPNeedsNoNetwork(t *testing.T) {
	for _, ip := range []string{"10.0.0.5", "192.168.1.10", "127.0.0.1", "::1"} {
		info, err := Lookup(ip)
		if err == nil || info != nil {
			t.Fatalf("Lookup(%q) = %v, %v; want nil, error", ip, info, err)
		}
	}
}

func TestLookup_IPWhois(t *testing.T) {
	whois := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"success":true,"latitude":35.68,"longitude":139.76,`+
			`"country":"Japan","region":"Tokyo","city":"Tokyo",`+
			`"connection":{"asn":2516,"org":"KDDI"}}`)
	}))
	defer whois.Close()
	pointProviders(t, whois.URL+"/")

	info, err := Lookup("203.0.113.10")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if info.Lat != 35.68 || info.Lng != 139.76 {
		t.Fatalf("lat/lng = %v/%v, want 35.68/139.76", info.Lat, info.Lng)
	}
	if info.City != "Tokyo" || info.Area != "Tokyo" || info.Country != "Japan" {
		t.Fatalf("city/area/country = %q/%q/%q", info.City, info.Area, info.Country)
	}
	if info.Org != "KDDI" || info.Asn != "AS2516" {
		t.Fatalf("org/asn = %q/%q, want KDDI/AS2516", info.Org, info.Asn)
	}
}

func TestLookup_ProviderFailsReturnsError(t *testing.T) {
	whois := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"success":false,"message":"reserved range"}`)
	}))
	defer whois.Close()
	pointProviders(t, whois.URL+"/")

	if info, err := Lookup("203.0.113.10"); err == nil || info != nil {
		t.Fatalf("Lookup = %v, %v; want nil, error", info, err)
	}
}
