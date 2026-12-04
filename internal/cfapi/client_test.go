package cfapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPullAckAndKV(t *testing.T) {
	var gotAck map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("POST /accounts/acc/queues/q1/messages/pull", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["batch_size"].(float64) != 7 || in["visibility_timeout_ms"].(float64) != 90000 {
			t.Errorf("pull body %v", in)
		}
		_, _ = io.WriteString(w, `{"success":true,"errors":[],"messages":[],"result":{"message_backlog_count":3,"messages":[
			{"body":"`+base64.StdEncoding.EncodeToString([]byte("hi\n"))+`","id":"m1","timestamp_ms":1,"attempts":1,"lease_id":"L1","metadata":{"CF-Content-Type":"bytes"}}]}}`)
	})
	mux.HandleFunc("POST /accounts/acc/queues/q1/messages/ack", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotAck)
		_, _ = io.WriteString(w, `{"success":true,"errors":[],"result":{"ackCount":1,"retryCount":1}}`)
	})
	mux.HandleFunc("GET /accounts/acc/storage/kv/namespaces/ns/values/{key}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("key") != "msg:a b" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":10009,"message":"key not found"}]}`)
			return
		}
		_, _ = io.WriteString(w, "RAW")
	})
	mux.HandleFunc("PUT /accounts/acc/storage/kv/namespaces/ns/values/{key}", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("expiration_ttl") != "3600" {
			t.Errorf("ttl %q", r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, `{"success":true,"errors":[],"result":{}}`)
	})
	mux.HandleFunc("DELETE /accounts/acc/storage/kv/namespaces/ns/values/{key}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":10000,"message":"slow down"}]}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, AccountID: "acc", Token: "tok"}
	ctx := context.Background()

	res, err := c.Pull(ctx, "q1", 7, 90*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Backlog != 3 || len(res.Messages) != 1 || res.Messages[0].LeaseID != "L1" {
		t.Fatalf("pull result %+v", res)
	}
	body, err := res.Messages[0].DecodeBody()
	if err != nil || string(body) != "hi\n" {
		t.Fatalf("body %q %v", body, err)
	}

	if err := c.Ack(ctx, "q1", []string{"L1"}, []Retry{{LeaseID: "L2", DelaySeconds: 30}}); err != nil {
		t.Fatal(err)
	}
	acks := gotAck["acks"].([]any)
	retries := gotAck["retries"].([]any)
	if acks[0].(map[string]any)["lease_id"] != "L1" || retries[0].(map[string]any)["delay_seconds"].(float64) != 30 {
		t.Fatalf("ack body %v", gotAck)
	}

	v, err := c.KVGet(ctx, "ns", "msg:a b")
	if err != nil || string(v) != "RAW" {
		t.Fatalf("kv get %q %v", v, err)
	}
	if _, err := c.KVGet(ctx, "ns", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if err := c.KVPut(ctx, "ns", "rules", []byte("{}"), time.Hour); err != nil {
		t.Fatal(err)
	}
	err = c.KVDelete(ctx, "ns", "x")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !apiErr.Temporary() || apiErr.RetryAfter != 5*time.Second {
		t.Fatalf("want temporary APIError, got %v", err)
	}
}
