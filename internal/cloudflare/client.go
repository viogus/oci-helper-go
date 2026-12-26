// Package cloudflare provides a lightweight HTTP client for the Cloudflare API v4.
package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBaseURL     = "https://api.cloudflare.com/client/v4"
	maxResponseBytes   = 10 << 20 // 10 MiB
	maxPaginationPages = 100
)

var (
	errInvalidInput     = errors.New("cloudflare: invalid input")
	errResponseTooLarge = errors.New("cloudflare: response too large")
)

type APIError struct {
	StatusCode int
	Code       int
	Message    string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return "cloudflare: " + e.Message
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("cloudflare: HTTP %d", e.StatusCode)
	}
	return "cloudflare: API error"
}

// IsRetryable reports whether err represents a transient failure (rate limit,
// 5xx, or transport error) that is worth retrying.
func IsRetryable(err error) bool {
	if err == nil ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, errInvalidInput) ||
		errors.Is(err, errResponseTooLarge) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode >= 500
	}
	return true
}

type Client struct {
	token   string
	baseURL string
	ctx     context.Context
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

type resultInfo struct {
	Page       int `json:"page"`
	PerPage    int `json:"per_page"`
	Count      int `json:"count"`
	TotalPages int `json:"total_pages"`
	TotalCount int `json:"total_count"`
}

type apiResponse[T any] struct {
	Success    bool       `json:"success"`
	Errors     []any      `json:"errors"`
	Messages   []any      `json:"messages"`
	Result     T          `json:"result"`
	ResultInfo resultInfo `json:"result_info"`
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

// WithContext returns a shallow copy of the client whose HTTP requests use ctx.
func (c *Client) WithContext(ctx context.Context) *Client {
	if ctx == nil {
		ctx = context.Background()
	}
	cp := *c
	cp.ctx = ctx
	return &cp
}

func (c *Client) GetZone(zoneID string) (*Zone, error) {
	if zoneID == "" {
		return nil, fmt.Errorf("%w: zone ID required", errInvalidInput)
	}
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
	const perPage = 50 // Cloudflare GET /zones max per_page is 50
	for page := 1; page <= maxPaginationPages; page++ {
		var resp apiResponse[[]Zone]
		path := "/zones?" + url.Values{"page": {strconv.Itoa(page)}, "per_page": {strconv.Itoa(perPage)}}.Encode()
		if err := c.do("GET", path, nil, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Result...)
		if resp.ResultInfo.TotalPages > 0 {
			if page >= resp.ResultInfo.TotalPages {
				break
			}
		} else if len(resp.Result) < perPage {
			break
		}
		if page == maxPaginationPages {
			log.Printf("[cloudflare] warning: ListZones hit pagination cap (%d pages); results may be truncated", maxPaginationPages)
		}
	}
	return all, nil
}

func (c *Client) ListDNSRecords(zoneID string) ([]DNSRecord, error) {
	if zoneID == "" {
		return nil, fmt.Errorf("%w: zone ID required", errInvalidInput)
	}
	escapedZone := url.PathEscape(zoneID)
	var all []DNSRecord
	const perPage = 100
	for page := 1; page <= maxPaginationPages; page++ {
		var resp apiResponse[[]DNSRecord]
		path := "/zones/" + escapedZone + "/dns_records?" + url.Values{"page": {strconv.Itoa(page)}, "per_page": {strconv.Itoa(perPage)}}.Encode()
		if err := c.do("GET", path, nil, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Result...)
		if resp.ResultInfo.TotalPages > 0 {
			if page >= resp.ResultInfo.TotalPages {
				break
			}
		} else if len(resp.Result) < perPage {
			break
		}
		if page == maxPaginationPages {
			log.Printf("[cloudflare] warning: ListDNSRecords(%s) hit pagination cap (%d pages); results may be truncated", zoneID, maxPaginationPages)
		}
	}
	return all, nil
}

func (c *Client) CreateDNSRecord(zoneID string, record DNSRecord) (*DNSRecord, error) {
	if zoneID == "" {
		return nil, fmt.Errorf("%w: zone ID required", errInvalidInput)
	}
	var resp apiResponse[DNSRecord]
	if err := c.do("POST", "/zones/"+url.PathEscape(zoneID)+"/dns_records", record, &resp); err != nil {
		return nil, err
	}
	return &resp.Result, nil
}

func (c *Client) UpdateDNSRecord(zoneID, recordID string, record DNSRecord) (*DNSRecord, error) {
	if zoneID == "" || recordID == "" {
		return nil, fmt.Errorf("%w: zone ID and record ID required", errInvalidInput)
	}
	var resp apiResponse[DNSRecord]
	path := "/zones/" + url.PathEscape(zoneID) + "/dns_records/" + url.PathEscape(recordID)
	if err := c.do("PATCH", path, record, &resp); err != nil {
		return nil, err
	}
	return &resp.Result, nil
}

func (c *Client) DeleteDNSRecord(zoneID, recordID string) error {
	if zoneID == "" || recordID == "" {
		return fmt.Errorf("%w: zone ID and record ID required", errInvalidInput)
	}
	var resp apiResponse[any]
	path := "/zones/" + url.PathEscape(zoneID) + "/dns_records/" + url.PathEscape(recordID)
	return c.do("DELETE", path, nil, &resp)
}

func (c *Client) UpdateDNSRecordIP(zoneID, name, newIP string) error {
	return c.UpdateDNSRecordIPWithZone(zoneID, "", name, newIP)
}

func (c *Client) UpdateDNSRecordIPWithZone(zoneID, zoneName, name, newIP string) error {
	trimmed := strings.ToLower(strings.TrimRight(strings.TrimSpace(name), "."))
	if trimmed == "" {
		return fmt.Errorf("%w: dns record name required", errInvalidInput)
	}
	zn := strings.ToLower(strings.TrimRight(strings.TrimSpace(zoneName), "."))
	if zn == "" {
		if z, err := c.GetZone(zoneID); err != nil {
			if trimmed == "@" || !strings.Contains(trimmed, ".") {
				return fmt.Errorf("get zone %s: %w", zoneID, err)
			}
		} else if z != nil {
			zn = z.Name
		}
	}
	target := CanonicalDNSName(trimmed, zn)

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
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(bodyBytes))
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

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return fmt.Errorf("%w: exceeded %d bytes", errResponseTooLarge, maxResponseBytes)
	}

	// Check Cloudflare API success before returning typed result
	var check struct {
		Success bool `json:"success"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &check); err == nil && !check.Success {
		if len(check.Errors) > 0 {
			return &APIError{
				StatusCode: resp.StatusCode,
				Code:       check.Errors[0].Code,
				Message:    check.Errors[0].Message,
			}
		}
		return &APIError{StatusCode: resp.StatusCode}
	}
	if resp.StatusCode >= 400 {
		return &APIError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("HTTP %d", resp.StatusCode),
		}
	}

	return json.Unmarshal(raw, result)
}
