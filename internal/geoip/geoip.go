// Package geoip provides key-less IP geolocation lookups.
package geoip

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Info holds geolocation data for a single IP address.
type Info struct {
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
	Country string  `json:"country"`
	Area    string  `json:"regionName"`
	City    string  `json:"city"`
	Org     string  `json:"org"`
	Asn     string  `json:"as"`
}

// Provider endpoint. Variable so tests can point it at a local server.
var (
	// ipwho.is: free, key-less and served over HTTPS. The plaintext HTTP
	// ip-api.com fallback was removed to prevent unencrypted egress / MITM.
	ipwhoisBase = "https://ipwho.is/"
)

// ipwhoisResponse matches the JSON returned by ipwho.is.
type ipwhoisResponse struct {
	Success    bool    `json:"success"`
	Message    string  `json:"message"`
	Latitude   float64 `json:"latitude"`
	Longitude  float64 `json:"longitude"`
	Country    string  `json:"country"`
	Region     string  `json:"region"`
	City       string  `json:"city"`
	Connection struct {
		ASN int64  `json:"asn"`
		Org string `json:"org"`
	} `json:"connection"`
}

// Lookup resolves the geolocation of a public IP address over HTTPS.
// Returns an error if the IP is private/loopback or the provider fails.
func Lookup(ip string) (*Info, error) {
	// Skip private and loopback addresses — no geolocation data.
	if isPrivate(ip) {
		return nil, fmt.Errorf("private IP address")
	}

	client := &http.Client{Timeout: 5 * time.Second}
	info, err := lookupIPWhois(client, ip)
	if err != nil {
		return nil, fmt.Errorf("geoip: ipwho.is: %w", err)
	}
	return info, nil
}

func lookupIPWhois(client *http.Client, ip string) (*Info, error) {
	resp, err := client.Get(ipwhoisBase + url.PathEscape(ip))
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var raw ipwhoisResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if !raw.Success {
		if raw.Message == "" {
			raw.Message = "lookup failed"
		}
		return nil, fmt.Errorf("%s", raw.Message)
	}

	return &Info{
		Lat:     raw.Latitude,
		Lng:     raw.Longitude,
		Country: raw.Country,
		Area:    raw.Region,
		City:    raw.City,
		Org:     raw.Connection.Org,
		Asn:     asnString(raw.Connection.ASN),
	}, nil
}

func asnString(n int64) string {
	if n <= 0 {
		return ""
	}
	return "AS" + strconv.FormatInt(n, 10)
}

func isPrivate(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false // let the upstream API reject invalid IPs with a clear error
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified()
}
