// Package cfapi is a minimal Cloudflare API client for Queues HTTP pull
// consumers and Workers KV.
package cfapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the Cloudflare API v4 endpoint.
const DefaultBaseURL = "https://api.cloudflare.com/client/v4"

// MaxValueSize bounds KV reads (KV values are at most 25 MiB).
const MaxValueSize = 25<<20 + 1024

// ErrNotFound is returned for missing KV keys.
var ErrNotFound = errors.New("not found")

// Client talks to one Cloudflare account.
type Client struct {
	BaseURL   string
	AccountID string
	Token     string
	HTTP      *http.Client
	UserAgent string
}

// APIError carries a non-2xx response.
type APIError struct {
	Status     int
	Messages   []string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	msg := strings.Join(e.Messages, "; ")
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("cloudflare api: HTTP %d: %s", e.Status, msg)
}

// Temporary reports whether retrying the same request may succeed.
func (e *APIError) Temporary() bool {
	return e.Status == http.StatusTooManyRequests || e.Status >= 500
}

type apiEnvelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Result json.RawMessage `json:"result"`
}

func (c *Client) base() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return DefaultBaseURL
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base()+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	return c.httpClient().Do(req)
}

func apiErrorFrom(resp *http.Response, body []byte) *APIError {
	e := &APIError{Status: resp.StatusCode}
	if s := resp.Header.Get("Retry-After"); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			e.RetryAfter = time.Duration(n) * time.Second
		}
	}
	var env apiEnvelope
	if json.Unmarshal(body, &env) == nil {
		for _, m := range env.Errors {
			e.Messages = append(e.Messages, fmt.Sprintf("%d: %s", m.Code, m.Message))
		}
	}
	return e
}

// callJSON performs a JSON API call and decodes `result` into out (if non-nil).
func (c *Client) callJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	resp, err := c.do(ctx, method, path, body, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return apiErrorFrom(resp, raw)
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("cloudflare api: decode response: %w", err)
	}
	if !env.Success {
		return apiErrorFrom(resp, raw)
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("cloudflare api: decode result: %w", err)
		}
	}
	return nil
}

func (c *Client) accountPath(format string, args ...any) string {
	return "/accounts/" + url.PathEscape(c.AccountID) + fmt.Sprintf(format, args...)
}

// Message is one message returned by a pull.
type Message struct {
	ID          string         `json:"id"`
	Body        string         `json:"body"`
	TimestampMS int64          `json:"timestamp_ms"`
	Attempts    int            `json:"attempts"`
	LeaseID     string         `json:"lease_id"`
	Metadata    map[string]any `json:"metadata"`
}

// DecodeBody returns the message payload. Bodies of "bytes" and "json"
// messages are base64-encoded by the pull API; "text" bodies are plain.
func (m Message) DecodeBody() ([]byte, error) {
	if ct, _ := m.Metadata["CF-Content-Type"].(string); ct == "text" {
		return []byte(m.Body), nil
	}
	if b, err := base64.StdEncoding.DecodeString(m.Body); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(m.Body)
}

// PullResult is the result of a pull call.
type PullResult struct {
	Messages []Message `json:"messages"`
	Backlog  int       `json:"message_backlog_count"`
}

// Pull leases up to batch messages (1..100) for the visibility timeout.
func (c *Client) Pull(ctx context.Context, queueID string, batch int, visibility time.Duration) (PullResult, error) {
	in := map[string]int64{
		"batch_size":            int64(batch),
		"visibility_timeout_ms": visibility.Milliseconds(),
	}
	var out PullResult
	err := c.callJSON(ctx, http.MethodPost, c.accountPath("/queues/%s/messages/pull", url.PathEscape(queueID)), in, &out)
	return out, err
}

// Retry asks the queue to redeliver a leased message after a delay.
type Retry struct {
	LeaseID      string `json:"lease_id"`
	DelaySeconds int    `json:"delay_seconds,omitempty"`
}

type leaseRef struct {
	LeaseID string `json:"lease_id"`
}

// Ack acknowledges (deletes) and/or retries leased messages.
func (c *Client) Ack(ctx context.Context, queueID string, acks []string, retries []Retry) error {
	if len(acks) == 0 && len(retries) == 0 {
		return nil
	}
	in := struct {
		Acks    []leaseRef `json:"acks"`
		Retries []Retry    `json:"retries"`
	}{Acks: make([]leaseRef, 0, len(acks)), Retries: retries}
	if in.Retries == nil {
		in.Retries = []Retry{}
	}
	for _, id := range acks {
		in.Acks = append(in.Acks, leaseRef{LeaseID: id})
	}
	return c.callJSON(ctx, http.MethodPost, c.accountPath("/queues/%s/messages/ack", url.PathEscape(queueID)), in, nil)
}

// QueueInfo is the subset of queue details used by `check`.
type QueueInfo struct {
	ID        string `json:"queue_id"`
	Name      string `json:"queue_name"`
	Consumers []struct {
		Type string `json:"type"`
	} `json:"consumers"`
}

// GetQueue fetches queue details.
func (c *Client) GetQueue(ctx context.Context, queueID string) (QueueInfo, error) {
	var out QueueInfo
	err := c.callJSON(ctx, http.MethodGet, c.accountPath("/queues/%s", url.PathEscape(queueID)), nil, &out)
	return out, err
}

func (c *Client) kvPath(ns, key string) string {
	return c.accountPath("/storage/kv/namespaces/%s/values/%s", url.PathEscape(ns), url.PathEscape(key))
}

// KVGet reads a value; it returns ErrNotFound for missing keys.
func (c *Client) KVGet(ctx context.Context, ns, key string) ([]byte, error) {
	resp, err := c.do(ctx, http.MethodGet, c.kvPath(ns, key), nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, ErrNotFound
	}
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, apiErrorFrom(resp, raw)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxValueSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxValueSize {
		return nil, fmt.Errorf("kv value %q exceeds %d bytes", key, MaxValueSize)
	}
	return b, nil
}

// KVPut writes a value; ttl <= 0 means no expiration (minimum is 60s).
func (c *Client) KVPut(ctx context.Context, ns, key string, value []byte, ttl time.Duration) error {
	path := c.kvPath(ns, key)
	if ttl > 0 {
		path += "?expiration_ttl=" + strconv.FormatInt(int64(max(ttl, time.Minute)/time.Second), 10)
	}
	resp, err := c.do(ctx, http.MethodPut, path, bytes.NewReader(value), "application/octet-stream")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return apiErrorFrom(resp, raw)
	}
	return nil
}

// KVDelete removes a key. Deleting a missing key is not an error.
func (c *Client) KVDelete(ctx context.Context, ns, key string) error {
	resp, err := c.do(ctx, http.MethodDelete, c.kvPath(ns, key), nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return apiErrorFrom(resp, raw)
	}
	return nil
}
