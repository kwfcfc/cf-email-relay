package envelope

import (
	"bytes"
	"errors"
	"testing"
)

// Output of the Worker's encodeEnvelope.
const workerFixture = `{"v":1,"id":"424a0eab-f7f6-4c4e-9717-b1c9c485a5bc","from":"bob@sender.test","to":"alice@example.com","size":11,"received_at":1796186641000,"storage":"inline"}` + "\nHello\r\nAli\n"

func TestDecodeWorkerFixture(t *testing.T) {
	h, raw, err := Decode([]byte(workerFixture))
	if err != nil {
		t.Fatal(err)
	}
	if h.To != "alice@example.com" || h.Storage != Inline || string(raw) != "Hello\r\nAli\n" {
		t.Fatalf("unexpected decode: %+v %q", h, raw)
	}
}

func TestRoundTripKV(t *testing.T) {
	in := Header{V: 1, ID: "abc", From: "", To: "a@b", Size: 9000, Storage: KV, KVKey: "msg:abc"}
	b, err := Encode(in, []byte("ignored"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(b, []byte("}\n")) {
		t.Fatalf("kv envelope must have no body: %q", b)
	}
	h, raw, err := Decode(b)
	if err != nil || len(raw) != 0 || h != in || !h.NullSender() {
		t.Fatalf("round trip: %+v %q %v", h, raw, err)
	}
}

func TestDecodeRejectsUnsafe(t *testing.T) {
	cases := map[string]Header{
		"crlf in rcpt":  {V: 1, ID: "x", To: "a@b\r\nRCPT TO:<evil@x>", Storage: Inline},
		"angle in from": {V: 1, ID: "x", From: "a>@b", To: "a@b", Storage: Inline},
		"path id":       {V: 1, ID: "../etc", To: "a@b", Storage: Inline},
		"version":       {V: 2, ID: "x", To: "a@b", Storage: Inline},
		"kv key":        {V: 1, ID: "x", To: "a@b", Storage: KV, KVKey: "rules"},
		"no rcpt":       {V: 1, ID: "x", Storage: Inline},
	}
	for name, h := range cases {
		b, _ := Encode(h, nil)
		if _, _, err := Decode(b); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: want ErrMalformed, got %v", name, err)
		}
	}
	if _, _, err := Decode([]byte("no newline")); !errors.Is(err, ErrMalformed) {
		t.Errorf("missing newline: %v", err)
	}
	b, _ := Encode(Header{V: 1, ID: "x", To: "a@b", Size: 99, Storage: Inline}, []byte("short"))
	if _, _, err := Decode(b); !errors.Is(err, ErrMalformed) {
		t.Errorf("size mismatch: %v", err)
	}
}

func TestDedupKey(t *testing.T) {
	a := Header{To: "Alice@Example.com", MessageID: " <X@y> "}
	b := Header{To: "alice@example.com", MessageID: "<x@Y>"}
	c := Header{To: "bob@example.com", MessageID: "<x@y>"}
	if a.DedupKey() == "" || a.DedupKey() != b.DedupKey() || a.DedupKey() == c.DedupKey() {
		t.Fatalf("keys: %q %q %q", a.DedupKey(), b.DedupKey(), c.DedupKey())
	}
	if (Header{To: "a@b"}).DedupKey() != "" {
		t.Fatal("no Message-ID means no key")
	}
}
