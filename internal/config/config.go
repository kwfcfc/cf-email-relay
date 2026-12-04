// Package config loads relay settings from RELAY_* environment variables.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds every relay setting.
type Config struct {
	// Cloudflare
	AccountID   string
	APIToken    string
	QueueID     string
	KVNamespace string
	APIBase     string

	// Queue pulling
	PullBatch       int
	PullVisibility  time.Duration
	PullIntervalMin time.Duration
	PullIntervalMax time.Duration

	// Delivery to Stalwart
	SMTPAddr          string
	SMTPProtocol      string // smtp | lmtp
	SMTPTLS           string // none | starttls | tls
	SMTPTLSSkipVerify bool
	SMTPTLSServerName string
	SMTPHelo          string
	SMTPTimeout       time.Duration
	DeliveryWorkers   int
	DeliveryMaxAge    time.Duration
	AddReceived       bool

	// Local spool
	SpoolDir         string
	SpoolMaxMessages int
	SpoolMaxBytes    int64
	DoneRetention    time.Duration

	// Rules sync
	RulesFile             string
	RulesSyncInterval     time.Duration
	RulesKey              string
	StalwartURL           string
	StalwartToken         string
	StalwartUsername      string
	StalwartPassword      string
	StalwartIncludeMasked bool

	HeartbeatInterval time.Duration
	HeartbeatKey      string

	LogLevel  string
	LogFormat string
}

type loader struct {
	lookup func(string) (string, bool)
	errs   []error
}

func (l *loader) str(name, def string) string {
	if v, ok := l.lookup(name); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

// secret reads NAME, or the file named by NAME_FILE.
func (l *loader) secret(name string) string {
	if v := l.str(name, ""); v != "" {
		return v
	}
	path := l.str(name+"_FILE", "")
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		l.errs = append(l.errs, fmt.Errorf("%s_FILE: %w", name, err))
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (l *loader) int(name string, def, minV, maxV int) int {
	s := l.str(name, "")
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < minV || n > maxV {
		l.errs = append(l.errs, fmt.Errorf("%s=%q: want an integer in [%d, %d]", name, s, minV, maxV))
		return def
	}
	return n
}

func (l *loader) bool(name string, def bool) bool {
	s := l.str(name, "")
	if s == "" {
		return def
	}
	b, err := strconv.ParseBool(s)
	if err != nil {
		l.errs = append(l.errs, fmt.Errorf("%s=%q: want true or false", name, s))
		return def
	}
	return b
}

func (l *loader) dur(name string, def, minV time.Duration) time.Duration {
	s := l.str(name, "")
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 || (d != 0 && d < minV) {
		l.errs = append(l.errs, fmt.Errorf("%s=%q: want a duration like 30s, 10m, 2h (0 or >= %s)", name, s, minV))
		return def
	}
	return d
}

func (l *loader) size(name string, def int64) int64 {
	s := l.str(name, "")
	if s == "" {
		return def
	}
	n, err := ParseSize(s)
	if err != nil {
		l.errs = append(l.errs, fmt.Errorf("%s=%q: %w", name, s, err))
		return def
	}
	return n
}

func (l *loader) oneOf(name, def string, allowed ...string) string {
	v := strings.ToLower(l.str(name, def))
	for _, a := range allowed {
		if v == a {
			return v
		}
	}
	l.errs = append(l.errs, fmt.Errorf("%s=%q: want one of %s", name, v, strings.Join(allowed, "|")))
	return def
}

// ParseSize parses "1048576", "512KiB", "100MiB", "1GiB", "10MB", ...
func ParseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	units := []struct {
		suffix string
		mult   int64
	}{
		{"KIB", 1 << 10}, {"MIB", 1 << 20}, {"GIB", 1 << 30},
		{"KB", 1000}, {"MB", 1000 * 1000}, {"GB", 1000 * 1000 * 1000},
		{"B", 1},
	}
	upper := strings.ToUpper(s)
	mult := int64(1)
	for _, u := range units {
		if strings.HasSuffix(upper, u.suffix) {
			mult = u.mult
			s = strings.TrimSpace(s[:len(s)-len(u.suffix)])
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, errors.New("want a size like 1048576, 512MiB or 1GiB")
	}
	return n * mult, nil
}

// Load reads the configuration through lookup (normally os.LookupEnv).
func Load(lookup func(string) (string, bool)) (Config, error) {
	l := &loader{lookup: lookup}
	host, _ := os.Hostname()
	if host == "" {
		host = "localhost"
	}
	c := Config{
		AccountID:   l.str("RELAY_CF_ACCOUNT_ID", ""),
		APIToken:    l.secret("RELAY_CF_API_TOKEN"),
		QueueID:     l.str("RELAY_CF_QUEUE_ID", ""),
		KVNamespace: l.str("RELAY_CF_KV_NAMESPACE_ID", ""),
		APIBase:     l.str("RELAY_CF_API_BASE", "https://api.cloudflare.com/client/v4"),

		PullBatch:       l.int("RELAY_PULL_BATCH_SIZE", 10, 1, 100),
		PullVisibility:  l.dur("RELAY_PULL_VISIBILITY_TIMEOUT", 5*time.Minute, time.Second),
		PullIntervalMin: l.dur("RELAY_PULL_INTERVAL_MIN", 5*time.Second, time.Second),
		PullIntervalMax: l.dur("RELAY_PULL_INTERVAL_MAX", 30*time.Second, time.Second),

		SMTPAddr:          l.str("RELAY_SMTP_ADDR", "127.0.0.1:2525"),
		SMTPProtocol:      l.oneOf("RELAY_SMTP_PROTOCOL", "smtp", "smtp", "lmtp"),
		SMTPTLS:           l.oneOf("RELAY_SMTP_TLS", "none", "none", "starttls", "tls"),
		SMTPTLSSkipVerify: l.bool("RELAY_SMTP_TLS_SKIP_VERIFY", false),
		SMTPTLSServerName: l.str("RELAY_SMTP_TLS_SERVER_NAME", ""),
		SMTPHelo:          l.str("RELAY_SMTP_HELO", host),
		SMTPTimeout:       l.dur("RELAY_SMTP_TIMEOUT", 5*time.Minute, time.Second),
		DeliveryWorkers:   l.int("RELAY_DELIVERY_WORKERS", 2, 1, 64),
		DeliveryMaxAge:    l.dur("RELAY_DELIVERY_MAX_AGE", 5*24*time.Hour, time.Minute),
		AddReceived:       l.bool("RELAY_ADD_RECEIVED_HEADER", true),

		SpoolDir:         l.str("RELAY_SPOOL_DIR", "./spool"),
		SpoolMaxMessages: l.int("RELAY_SPOOL_MAX_MESSAGES", 1000, 1, 10_000_000),
		SpoolMaxBytes:    l.size("RELAY_SPOOL_MAX_BYTES", 1<<30),
		DoneRetention:    l.dur("RELAY_DONE_RETENTION", 72*time.Hour, time.Hour),

		RulesFile:             l.str("RELAY_RULES_FILE", ""),
		RulesSyncInterval:     l.dur("RELAY_RULES_SYNC_INTERVAL", 10*time.Minute, time.Minute),
		RulesKey:              l.str("RELAY_RULES_KV_KEY", "rules"),
		StalwartURL:           l.str("RELAY_STALWART_URL", ""),
		StalwartToken:         l.secret("RELAY_STALWART_TOKEN"),
		StalwartUsername:      l.str("RELAY_STALWART_USERNAME", ""),
		StalwartPassword:      l.secret("RELAY_STALWART_PASSWORD"),
		StalwartIncludeMasked: l.bool("RELAY_STALWART_INCLUDE_MASKED", true),

		HeartbeatInterval: l.dur("RELAY_HEARTBEAT_INTERVAL", time.Hour, time.Minute),
		HeartbeatKey:      l.str("RELAY_HEARTBEAT_KV_KEY", "relay:heartbeat"),

		LogLevel:  l.oneOf("RELAY_LOG_LEVEL", "info", "debug", "info", "warn", "error"),
		LogFormat: l.oneOf("RELAY_LOG_FORMAT", "text", "text", "json"),
	}
	if c.PullIntervalMax < c.PullIntervalMin {
		c.PullIntervalMax = c.PullIntervalMin
	}
	return c, errors.Join(l.errs...)
}

// RulesSourceConfigured reports whether a rules source exists.
func (c Config) RulesSourceConfigured() bool {
	return c.RulesFile != "" || c.StalwartURL != ""
}

func (c Config) requireCloudflare(needQueue bool) error {
	var missing []string
	if c.AccountID == "" {
		missing = append(missing, "RELAY_CF_ACCOUNT_ID")
	}
	if c.APIToken == "" {
		missing = append(missing, "RELAY_CF_API_TOKEN")
	}
	if needQueue && c.QueueID == "" {
		missing = append(missing, "RELAY_CF_QUEUE_ID")
	}
	if c.KVNamespace == "" {
		missing = append(missing, "RELAY_CF_KV_NAMESPACE_ID")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required settings: %s", strings.Join(missing, ", "))
	}
	return nil
}

// ValidateRun checks the settings needed by `run`.
func (c Config) ValidateRun() error {
	return c.requireCloudflare(true)
}

// ValidateKV checks the settings needed to read or write KV.
func (c Config) ValidateKV() error {
	return c.requireCloudflare(false)
}

// ValidateRules checks the settings needed by `rules push`.
func (c Config) ValidateRules() error {
	if err := c.requireCloudflare(false); err != nil {
		return err
	}
	if !c.RulesSourceConfigured() {
		return errors.New("no rules source: set RELAY_STALWART_URL and/or RELAY_RULES_FILE")
	}
	return nil
}

// LoadEnvFile sets variables from a KEY=VALUE file without overriding the
// existing environment. Values may be single- or double-quoted.
func LoadEnvFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		s := strings.TrimSpace(sc.Text())
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		s = strings.TrimPrefix(s, "export ")
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			return fmt.Errorf("%s:%d: expected KEY=VALUE", path, line)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		if _, exists := os.LookupEnv(k); !exists {
			if err := os.Setenv(k, v); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}
