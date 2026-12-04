package relay

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kwfcfc/cf-email-relay/internal/cfapi"
	"github.com/kwfcfc/cf-email-relay/internal/config"
	"github.com/kwfcfc/cf-email-relay/internal/envelope"
	"github.com/kwfcfc/cf-email-relay/internal/smtpc"
	"github.com/kwfcfc/cf-email-relay/internal/spool"
)

type fakeCloudflare struct {
	mu       sync.Mutex
	pending  []cfapi.Message
	leased   map[string]cfapi.Message
	acked    []string
	retried  []string
	kv       map[string][]byte
	kvDelete []string
	kvPuts   map[string]int
}

func (f *fakeCloudflare) enqueue(t *testing.T, h envelope.Header, raw []byte) {
	t.Helper()
	b, err := envelope.Encode(h, raw)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pending = append(f.pending, cfapi.Message{
		ID: "q-" + h.ID, Body: base64.StdEncoding.EncodeToString(b), Attempts: 1, LeaseID: "lease-" + h.ID,
		Metadata: map[string]any{"CF-Content-Type": "bytes"},
	})
}

func (f *fakeCloudflare) handler() http.Handler {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, result any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "errors": []any{}, "result": result})
	}
	mux.HandleFunc("POST /accounts/acc/queues/q/messages/pull", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		msgs := f.pending
		f.pending = nil
		for _, m := range msgs {
			f.leased[m.LeaseID] = m
		}
		f.mu.Unlock()
		if msgs == nil {
			msgs = []cfapi.Message{}
		}
		ok(w, map[string]any{"messages": msgs, "message_backlog_count": 0})
	})
	mux.HandleFunc("POST /accounts/acc/queues/q/messages/ack", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Acks []struct {
				LeaseID string `json:"lease_id"`
			} `json:"acks"`
			Retries []struct {
				LeaseID string `json:"lease_id"`
			} `json:"retries"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		for _, a := range in.Acks {
			f.acked = append(f.acked, a.LeaseID)
		}
		for _, a := range in.Retries {
			f.retried = append(f.retried, a.LeaseID)
		}
		f.mu.Unlock()
		ok(w, map[string]any{"ackCount": len(in.Acks)})
	})
	mux.HandleFunc("/accounts/acc/storage/kv/namespaces/ns/values/{key}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			v, found := f.kv[key]
			if !found {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":10009,"message":"key not found"}]}`)
				return
			}
			_, _ = w.Write(v)
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			f.kv[key] = b
			f.kvPuts[key]++
			ok(w, map[string]any{})
		case http.MethodDelete:
			delete(f.kv, key)
			f.kvDelete = append(f.kvDelete, key)
			ok(w, map[string]any{})
		}
	})
	return mux
}

// sinkSMTP records delivered messages and rejects unknown@ recipients.
type sinkSMTP struct {
	ln   net.Listener
	mu   sync.Mutex
	msgs []string
	rcpt []string
}

func newSink(t *testing.T) *sinkSMTP {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &sinkSMTP{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handle(c)
		}
	}()
	return s
}

func (s *sinkSMTP) handle(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	w := func(l string) { _, _ = io.WriteString(c, l+"\r\n") }
	w("220 sink")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		up := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(up, "EHLO"):
			w("250-sink")
			w("250 8BITMIME")
		case strings.HasPrefix(up, "MAIL"):
			w("250 ok")
		case strings.HasPrefix(up, "RCPT"):
			if strings.Contains(up, "UNKNOWN@") {
				w("550 5.1.1 unknown user")
				continue
			}
			s.mu.Lock()
			s.rcpt = append(s.rcpt, strings.TrimSpace(line))
			s.mu.Unlock()
			w("250 ok")
		case strings.HasPrefix(up, "DATA"):
			w("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil || l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			s.mu.Lock()
			s.msgs = append(s.msgs, b.String())
			s.mu.Unlock()
			w("250 queued")
		case strings.HasPrefix(up, "QUIT"):
			w("221 bye")
			return
		default:
			w("502 no")
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestEndToEnd(t *testing.T) {
	cf := &fakeCloudflare{leased: map[string]cfapi.Message{}, kv: map[string][]byte{}, kvPuts: map[string]int{}}
	api := httptest.NewServer(cf.handler())
	defer api.Close()
	sink := newSink(t)

	dir := t.TempDir()
	rulesFile := filepath.Join(dir, "rules.json")
	_ = os.WriteFile(rulesFile, []byte(`{"recipients":["alice@example.com"]}`), 0o600)

	cfg, err := config.Load(func(k string) (string, bool) {
		v, ok := map[string]string{
			"RELAY_CF_ACCOUNT_ID": "acc", "RELAY_CF_API_TOKEN": "tok", "RELAY_CF_QUEUE_ID": "q",
			"RELAY_CF_KV_NAMESPACE_ID": "ns", "RELAY_PULL_INTERVAL_MIN": "1s", "RELAY_PULL_INTERVAL_MAX": "1s",
			"RELAY_HEARTBEAT_INTERVAL": "1m",
		}[k]
		return v, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	sp, err := spool.Open(filepath.Join(dir, "spool"))
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()

	client := &cfapi.Client{BaseURL: api.URL, AccountID: "acc", Token: "tok"}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	rs := &RulesSyncer{CF: client, Namespace: "ns", Key: "rules", File: rulesFile, Log: log}
	r := New(cfg, client, sp, rs, smtpc.Config{Addr: sink.ln.Addr().String(), Helo: "relay.test", Timeout: 5 * time.Second}, log)

	small := []byte("Subject: small\r\n\r\nhello\r\n")
	big := []byte("Subject: big\r\n\r\n" + strings.Repeat("x", 70_000) + "\r\n")
	cf.kv["msg:big1"] = big
	cf.enqueue(t, envelope.Header{V: 1, ID: "small1", From: "bob@sender.test", To: "alice@example.com", Size: int64(len(small)), ReceivedAt: 1796186641000, Storage: envelope.Inline, MessageID: "<m1@sender.test>"}, small)
	// Same message re-run by Email Routing under a new envelope id.
	cf.enqueue(t, envelope.Header{V: 1, ID: "small1-retry", From: "bob@sender.test", To: "alice@example.com", Size: int64(len(small)), ReceivedAt: 1796186641500, Storage: envelope.Inline, MessageID: "<M1@sender.test>"}, small)
	cf.enqueue(t, envelope.Header{V: 1, ID: "big1", From: "", To: "alice@example.com", Size: int64(len(big)), ReceivedAt: 1796186642000, Storage: envelope.KV, KVKey: "msg:big1"}, nil)
	cf.enqueue(t, envelope.Header{V: 1, ID: "bad1", From: "x@y", To: "unknown@example.com", Size: 3, Storage: envelope.Inline}, []byte("x\r\n"))
	cf.mu.Lock()
	cf.pending = append(cf.pending, cfapi.Message{ID: "poison", Body: base64.StdEncoding.EncodeToString([]byte("garbage")), LeaseID: "lease-poison"})
	cf.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = r.Run(ctx); close(done) }()

	waitFor(t, "two deliveries", func() bool { sink.mu.Lock(); defer sink.mu.Unlock(); return len(sink.msgs) == 2 })
	waitFor(t, "failed entry", func() bool { l, _ := sp.List(spool.Failed); return len(l) == 1 })
	waitFor(t, "heartbeat and rules", func() bool {
		cf.mu.Lock()
		defer cf.mu.Unlock()
		return cf.kvPuts["relay:heartbeat"] >= 1 && cf.kvPuts["rules"] == 1
	})

	// A redelivery of an already-delivered message must be acked, not re-sent.
	cf.enqueue(t, envelope.Header{V: 1, ID: "small1", From: "bob@sender.test", To: "alice@example.com", Size: int64(len(small)), Storage: envelope.Inline}, small)
	waitFor(t, "duplicate ack", func() bool {
		cf.mu.Lock()
		defer cf.mu.Unlock()
		n := 0
		for _, a := range cf.acked {
			if a == "lease-small1" {
				n++
			}
		}
		return n == 2
	})
	cancel()
	<-done

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.msgs) != 2 {
		t.Fatalf("duplicate was re-delivered: %d messages", len(sink.msgs))
	}
	joined := strings.Join(sink.msgs, "\n---\n")
	if !strings.Contains(joined, "Received: from cloudflare-email-routing") || !strings.Contains(joined, "id small1\r\n\tfor <alice@example.com>") {
		t.Fatalf("missing Received header:\n%.400s", joined)
	}
	if !strings.Contains(joined, strings.Repeat("x", 70_000)) {
		t.Fatal("KV-stored message body not delivered")
	}

	cf.mu.Lock()
	defer cf.mu.Unlock()
	if len(cf.kvDelete) != 1 || cf.kvDelete[0] != "msg:big1" {
		t.Fatalf("kv deletes %v", cf.kvDelete)
	}
	for _, lease := range []string{"lease-small1", "lease-small1-retry", "lease-big1", "lease-bad1", "lease-poison"} {
		found := false
		for _, a := range cf.acked {
			found = found || a == lease
		}
		if !found {
			t.Errorf("%s not acked (acked=%v)", lease, cf.acked)
		}
	}
	if !strings.Contains(string(cf.kv["rules"]), `"alice@example.com"`) {
		t.Fatalf("rules not pushed: %s", cf.kv["rules"])
	}
	if poison, _ := filepath.Glob(filepath.Join(dir, "spool", "failed", "poison-*.bin")); len(poison) != 1 {
		t.Fatalf("poison message not kept: %v", poison)
	}
	st, err := ReadStatus(sp)
	if err != nil || st.LastPullOK.IsZero() || st.LastDelivered.IsZero() {
		t.Fatalf("status %+v %v", st, err)
	}
}

func TestRulesSyncSkipsUnchanged(t *testing.T) {
	cf := &fakeCloudflare{leased: map[string]cfapi.Message{}, kv: map[string][]byte{}, kvPuts: map[string]int{}}
	api := httptest.NewServer(cf.handler())
	defer api.Close()
	dir := t.TempDir()
	file := filepath.Join(dir, "rules.json")
	_ = os.WriteFile(file, []byte(`{"recipients":["b@x.test","a@x.test"]}`), 0o600)
	rs := &RulesSyncer{CF: &cfapi.Client{BaseURL: api.URL, AccountID: "acc", Token: "tok"}, Namespace: "ns", Key: "rules", File: file}
	ctx := context.Background()

	for i, want := range []bool{true, false, false} {
		res, err := rs.Sync(ctx, false)
		if err != nil || res.Pushed != want {
			t.Fatalf("sync %d: pushed=%v err=%v", i, res.Pushed, err)
		}
	}
	// Manual drift in KV is corrected on the next sync.
	cf.mu.Lock()
	cf.kv["rules"] = []byte(`{"version":1,"recipients":["other@x.test"]}`)
	cf.mu.Unlock()
	if res, _ := rs.Sync(ctx, false); !res.Pushed {
		t.Fatal("drifted rules should be rewritten")
	}

	_ = os.WriteFile(file, []byte(`{"recipients":[]}`), 0o600)
	if _, err := rs.Sync(ctx, false); err == nil {
		t.Fatal("empty rules must not be pushed without force")
	}
	if cf.kvPuts["rules"] != 2 {
		t.Fatalf("kv writes %d", cf.kvPuts["rules"])
	}
}

func TestBackoff(t *testing.T) {
	for n, base := range map[int]time.Duration{1: time.Minute, 2: 2 * time.Minute, 4: 8 * time.Minute, 20: time.Hour} {
		d := Backoff(n)
		if d < base*9/10 || d > base*11/10 {
			t.Errorf("Backoff(%d) = %s, want ~%s", n, d, base)
		}
	}
}
