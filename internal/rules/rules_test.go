package rules

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func TestMergeAndHash(t *testing.T) {
	stalwart := Rules{
		Version:    1,
		Source:     "stalwart",
		Recipients: []string{"Alice@Example.com", "bob@example.com", "alice@example.com"},
		Domains:    map[string]DomainRule{"example.com": {}, "Example.ORG": {CatchAll: true}},
	}
	file := Rules{
		Version:     1,
		Source:      "file",
		Recipients:  []string{"extra@example.com"},
		Domains:     map[string]DomainRule{"example.com": {Subaddressing: ptr(false)}},
		DenySenders: []string{"@spam.test"},
	}
	m := Merge(stalwart, file)
	if strings.Join(m.Recipients, ",") != "alice@example.com,bob@example.com,extra@example.com" {
		t.Fatalf("recipients %v", m.Recipients)
	}
	if d := m.Domains["example.com"]; d.Subaddressing == nil || *d.Subaddressing {
		t.Fatalf("file should disable subaddressing: %+v", d)
	}
	if !m.Domains["example.org"].CatchAll || m.Source != "stalwart+file" {
		t.Fatalf("merged %+v", m)
	}

	h1, _ := m.Hash()
	m.GeneratedAt = "2026-12-01T00:00:00Z"
	h2, _ := m.Hash()
	reordered := Merge(file, stalwart)
	reordered.Source = m.Source
	h3, _ := reordered.Hash()
	if h1 != h2 || h1 != h3 {
		t.Fatalf("hash must ignore generated_at and order: %s %s %s", h1, h2, h3)
	}
}

func TestAcceptsSomething(t *testing.T) {
	if (Rules{Version: 1}).AcceptsSomething() {
		t.Fatal("empty rules must not accept")
	}
	if !(Rules{Version: 1, Domains: map[string]DomainRule{"x.test": {CatchAll: true}}}).AcceptsSomething() {
		t.Fatal("catch-all accepts")
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "rules.json")
	_ = os.WriteFile(p, []byte(`{"recipients":["a@b.test"],"recipient":["typo@b.test"]}`), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("unknown field should be an error")
	}
	_ = os.WriteFile(p, []byte(`{"recipients":["a@b.test"],"subaddress_separator":"+-"}`), 0o600)
	r, err := Load(p)
	if err != nil || r.Version != 1 || *r.SubaddressSeparator != "+-" {
		t.Fatalf("load %+v %v", r, err)
	}
}
