package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lookupFrom(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestDefaultsAndValidation(t *testing.T) {
	c, err := Load(lookupFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.PullBatch != 10 || c.SMTPAddr != "127.0.0.1:2525" || c.SpoolMaxBytes != 1<<30 || c.HeartbeatInterval != time.Hour {
		t.Fatalf("defaults: %+v", c)
	}
	if err := c.ValidateRun(); err == nil || !strings.Contains(err.Error(), "RELAY_CF_ACCOUNT_ID") {
		t.Fatalf("ValidateRun should list missing settings, got %v", err)
	}
}

func TestSecretFileAndErrors(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "token")
	_ = os.WriteFile(tok, []byte("s3cret\n"), 0o600)
	c, err := Load(lookupFrom(map[string]string{
		"RELAY_CF_API_TOKEN_FILE":  tok,
		"RELAY_SPOOL_MAX_BYTES":    "512MiB",
		"RELAY_SMTP_PROTOCOL":      "LMTP",
		"RELAY_HEARTBEAT_INTERVAL": "0",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.APIToken != "s3cret" || c.SpoolMaxBytes != 512<<20 || c.SMTPProtocol != "lmtp" || c.HeartbeatInterval != 0 {
		t.Fatalf("parsed: %+v", c)
	}

	_, err = Load(lookupFrom(map[string]string{
		"RELAY_PULL_BATCH_SIZE": "500",
		"RELAY_SMTP_TLS":        "maybe",
		"RELAY_SMTP_TIMEOUT":    "soon",
	}))
	if err == nil || strings.Count(err.Error(), "\n") != 2 {
		t.Fatalf("want 3 joined errors, got %v", err)
	}
}

func TestLoadEnvFileDoesNotOverride(t *testing.T) {
	p := filepath.Join(t.TempDir(), "relay.env")
	_ = os.WriteFile(p, []byte("# comment\nRELAY_TEST_A=\"from file\"\nexport RELAY_TEST_B=b\n"), 0o600)
	t.Setenv("RELAY_TEST_B", "from env")
	os.Unsetenv("RELAY_TEST_A")
	t.Cleanup(func() { os.Unsetenv("RELAY_TEST_A") })
	if err := LoadEnvFile(p); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("RELAY_TEST_A") != "from file" || os.Getenv("RELAY_TEST_B") != "from env" {
		t.Fatalf("A=%q B=%q", os.Getenv("RELAY_TEST_A"), os.Getenv("RELAY_TEST_B"))
	}
}
