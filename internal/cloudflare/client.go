// Package cloudflare provides a lightweight HTTP client for the Cloudflare API v4.
package cloudflare

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const defaultBaseURL = "https://api.cloudflare.com/client/v4"

type Client struct {
	token   string
	baseURL string
	client  *http.Client
}

type Zone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type DNSRecord struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type,omitempty"`
	Name    string `json:"name,omitempty"`
	Content string `json:"content,omitempty"`
	Proxied *bool  `json:"proxied,omitempty"`
	TTL     int    `json:"ttl,omitempty"`
	Comment string `json:"comment,omitempty"`
}

type apiResponse[T any] struct {
	Success  bool  `json:"success"`
	Errors   []any `json:"errors"`
	Messages []any `json:"messages"`
	Result   T     `json:"result"`
}

func New(token string) *Client {
	return NewWithBaseURL(token, defaultBaseURL)
}

func NewWithBaseURL(token, baseURL string) *Client {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		b = defaultBaseURL
	}
	return &Client{
		token:   token,
		baseURL: b,
		client:  &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *Client) GetZone(zoneID string) (*Zone, error) {
	var resp apiResponse[Zone]
	if err := c.do("GET", "/zones/"+url.PathEscape(zoneID), nil, &resp); err != nil {
		return nil, err
	}
	return &resp.Result, nil
}

// CanonicalDNSName normalizes a DNS record name against its zone name so
// relative names ("vps1"), multi-label relative names ("vps1.sub"), and the
// apex marker ("@") all expand to the lowercase FQDN form returned by
// Cloudflare's ListDNSRecords API.
func CanonicalDNSName(name, zoneName string) string {
	n := strings.ToLower(strings.TrimRight(strings.TrimSpace(name), "."))
	z := strings.ToLower(strings.TrimRight(strings.TrimSpace(zoneName), "."))
	if n == "" || n == "@" {
		if z != "" {
			return z
		}
		return n
	}
	if z == "" || n == z || strings.HasSuffix(n, "."+z) {
		return n
	}
	return n + "." + z
}

func (c *Client) ListZones() ([]Zone, error) {
	var all []Zone
	page := 1
	for {
		var resp apiResponse[[]Zone]
		path := "/zones?" + url.Values{"page": {strconv.Itoa(page)}, "per_page": {"100"}}.Encode()
		if err := c.do("GET", path, nil, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Result...)
		if len(resp.Result) < 100 {
			break
		}
		page++
	}
	return all, nil
}

func (c *Client) ListDNSRecords(zoneID string) ([]DNSRecord, error) {
	var all []DNSRecord
	page := 1
	for {
		var resp apiResponse[[]DNSRecord]
		path := "/zones/" + zoneID + "/dns_records?" + url.Values{"page": {strconv.Itoa(page)}, "per_page": {"100"}}.Encode()
		if err := c.do("GET", path, nil, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Result...)
		if len(resp.Result) < 100 {
			break
		}
		page++
	}
	return all, nil
}

func (c *Client) CreateDNSRecord(zoneID string, record DNSRecord) (*DNSRecord, error) {
	var resp apiResponse[DNSRecord]
	if err := c.do("POST", "/zones/"+zoneID+"/dns_records", record, &resp); err != nil {
		return nil, err
	}
	return &resp.Result, nil
}

func (c *Client) UpdateDNSRecord(zoneID, recordID string, record DNSRecord) (*DNSRecord, error) {
	var resp apiResponse[DNSRecord]
	if err := c.do("PATCH", "/zones/"+zoneID+"/dns_records/"+recordID, record, &resp); err != nil {
		return nil, err
	}
	return &resp.Result, nil
}

func (c *Client) DeleteDNSRecord(zoneID, recordID string) error {
	var resp apiResponse[any]
	return c.do("DELETE", "/zones/"+zoneID+"/dns_records/"+recordID, nil, &resp)
}

func (c *Client) UpdateDNSRecordIP(zoneID, name, newIP string) error {
	trimmed := strings.ToLower(strings.TrimRight(strings.TrimSpace(name), "."))
	if trimmed == "" {
		return fmt.Errorf("dns record name required")
	}
	zoneName := ""
	if z, err := c.GetZone(zoneID); err != nil {
		if trimmed == "@" || !strings.Contains(trimmed, ".") {
			return fmt.Errorf("get zone %s: %w", zoneID, err)
		}
	} else if z != nil {
		zoneName = z.Name
	}
	target := CanonicalDNSName(trimmed, zoneName)

	records, err := c.ListDNSRecords(zoneID)
	if err != nil {
		return err
	}
	var aRecords []DNSRecord
	for _, r := range records {
		rn := strings.ToLower(strings.TrimRight(strings.TrimSpace(r.Name), "."))
		if rn != target {
			continue
		}
		if strings.EqualFold(r.Type, "CNAME") {
			return fmt.Errorf("conflicting CNAME record already exists for %s", target)
		}
		if strings.EqualFold(r.Type, "A") {
			aRecords = append(aRecords, r)
		}
	}
	if len(aRecords) == 0 {
		return fmt.Errorf("dns record %s not found in zone %s", target, zoneID)
	}

	// Prefer keeping a record that already carries newIP so we never PATCH
	// another record to the same IP before deleting the duplicate (which
	// Cloudflare rejects with error 81058).
	keeperIdx := -1
	for i, r := range aRecords {
		if r.Content == newIP {
			keeperIdx = i
			break
		}
	}
	if keeperIdx < 0 {
		keeper := aRecords[0]
		ttl := keeper.TTL
		if ttl == 0 {
			ttl = 120
		}
		if keeper.Proxied != nil && *keeper.Proxied {
			ttl = 1
		}
		_, err := c.UpdateDNSRecord(zoneID, keeper.ID, DNSRecord{
			Type:    "A",
			Name:    target,
			Content: newIP,
			Proxied: keeper.Proxied,
			TTL:     ttl,
			Comment: keeper.Comment,
		})
		if err != nil {
			return err
		}
		keeperIdx = 0
	}

	var delErr error
	for i, r := range aRecords {
		if i == keeperIdx {
			continue
		}
		if err := c.DeleteDNSRecord(zoneID, r.ID); err != nil && delErr == nil {
			delErr = err
		}
	}
	return delErr
}

func (c *Client) do(method, path string, body interface{}, result interface{}) error {
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal: %w", err)
		}
	}

	base := c.baseURL
	if base == "" {
		base = defaultBaseURL
	}
	req, err := http.NewRequest(method, base+path, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("do: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}

	// Check Cloudflare API success before returning typed result
	var check struct {
		Success bool `json:"success"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &check); err == nil && !check.Success {
		if len(check.Errors) > 0 {
			return fmt.Errorf("cloudflare: %s", check.Errors[0].Message)
		}
		return fmt.Errorf("cloudflare: API error")
	}

	return json.Unmarshal(raw, result)
}
