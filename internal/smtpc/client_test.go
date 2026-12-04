package smtpc

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeServer struct {
	ln       net.Listener
	mu       sync.Mutex
	commands []string
	data     string
	rcptCode string
	ext      []string
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeServer{ln: ln, rcptCode: "250 2.1.5 ok", ext: []string{"SIZE 1000000", "8BITMIME", "SMTPUTF8"}}
	go f.serve()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeServer) setRcpt(code string) {
	f.mu.Lock()
	f.rcptCode = code
	f.mu.Unlock()
}

func (f *fakeServer) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

func (f *fakeServer) handle(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	w := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
	w("220 fake ready")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		f.mu.Lock()
		f.commands = append(f.commands, line)
		f.mu.Unlock()
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		switch {
		case verb == "EHLO" || verb == "LHLO":
			w("250-fake.test greets you")
			for _, e := range f.ext {
				w("250-" + e)
			}
			w("250 HELP")
		case strings.HasPrefix(strings.ToUpper(line), "MAIL FROM:"):
			w("250 2.1.0 ok")
		case strings.HasPrefix(strings.ToUpper(line), "RCPT TO:"):
			f.mu.Lock()
			code := f.rcptCode
			f.mu.Unlock()
			w(code)
		case verb == "DATA":
			w("354 go ahead")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			f.mu.Lock()
			f.data = b.String()
			f.mu.Unlock()
			w("250 2.0.0 queued")
		case verb == "QUIT":
			w("221 bye")
			return
		default:
			w("500 unknown")
		}
	}
}

func TestDeliverSMTP(t *testing.T) {
	f := newFakeServer(t)
	cfg := Config{Addr: f.ln.Addr().String(), Helo: "relay.test", Timeout: 5 * time.Second}
	msg := "Subject: x\n\n.leading dot\nbody\n"
	if err := Deliver(context.Background(), cfg, "", "alice@example.com", int64(len(msg)), strings.NewReader(msg)); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	want := []string{"EHLO relay.test", fmt.Sprintf("MAIL FROM:<> SIZE=%d BODY=8BITMIME", len(msg)), "RCPT TO:<alice@example.com>", "DATA", "QUIT"}
	if strings.Join(f.commands, "|") != strings.Join(want, "|") {
		t.Fatalf("commands:\n got %q\nwant %q", f.commands, want)
	}
	if f.data != "Subject: x\r\n\r\n..leading dot\r\nbody\r\n" {
		t.Fatalf("data not CRLF/dot-stuffed: %q", f.data)
	}
}

func TestDeliverLMTPAndUTF8(t *testing.T) {
	f := newFakeServer(t)
	cfg := Config{Addr: f.ln.Addr().String(), LMTP: true, Helo: "relay.test", Timeout: 5 * time.Second}
	if err := Deliver(context.Background(), cfg, "a@x", "用户@example.com", 0, strings.NewReader("x\r\n")); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commands[0] != "LHLO relay.test" || f.commands[1] != "MAIL FROM:<a@x> BODY=8BITMIME SMTPUTF8" {
		t.Fatalf("commands %q", f.commands)
	}
}

func TestDeliverClassifiesErrors(t *testing.T) {
	f := newFakeServer(t)
	cfg := Config{Addr: f.ln.Addr().String(), Timeout: 5 * time.Second}

	f.setRcpt("550 5.1.1 no such user")
	err := Deliver(context.Background(), cfg, "a@x", "b@y", 1, strings.NewReader("x"))
	if !IsPermanent(err) || !strings.Contains(err.Error(), "rcpt: 550") {
		t.Fatalf("want permanent rcpt error, got %v", err)
	}

	f.setRcpt("451 4.3.0 try later")
	err = Deliver(context.Background(), cfg, "a@x", "b@y", 1, strings.NewReader("x"))
	if err == nil || IsPermanent(err) {
		t.Fatalf("want temporary error, got %v", err)
	}

	f.ln.Close()
	err = Deliver(context.Background(), cfg, "a@x", "b@y", 1, strings.NewReader("x"))
	if err == nil || IsPermanent(err) {
		t.Fatalf("connection refused must be temporary, got %v", err)
	}
}
