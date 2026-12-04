// Command cf-email-relay delivers mail from a Cloudflare Queue to Stalwart
// over SMTP or LMTP.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/kwfcfc/cf-email-relay/internal/cfapi"
	"github.com/kwfcfc/cf-email-relay/internal/config"
	"github.com/kwfcfc/cf-email-relay/internal/relay"
	"github.com/kwfcfc/cf-email-relay/internal/rules"
	"github.com/kwfcfc/cf-email-relay/internal/smtpc"
	"github.com/kwfcfc/cf-email-relay/internal/spool"
	"github.com/kwfcfc/cf-email-relay/internal/stalwart"
)

var version = "dev"

const usage = `cf-email-relay — Cloudflare Queue -> Stalwart inbound relay

Usage:
  cf-email-relay [--env-file FILE] <command> [args]

Commands:
  run                      run the relay (default)
  check                    verify Cloudflare, Stalwart and SMTP settings
  rules build              print the rules document that would be pushed
  rules push [--force]     push rules to KV now (--force: even if unchanged/empty)
  rules show               print the rules document currently in KV
  spool list [--failed]    list queued (or failed) messages
  spool retry ID...|--all  move failed messages back to the queue
  health                   exit 0 if the running relay is healthy (for Docker)
  version                  print the version

Configuration is read from RELAY_* environment variables; see deploy/relay.env.example.
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	global := flag.NewFlagSet("cf-email-relay", flag.ContinueOnError)
	global.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	var envFiles multiFlag
	global.Var(&envFiles, "env-file", "KEY=VALUE file to load (repeatable; real env wins)")
	if err := global.Parse(args); err != nil {
		return 2
	}
	for _, f := range envFiles {
		if err := config.LoadEnvFile(f); err != nil {
			fmt.Fprintln(os.Stderr, "env file:", err)
			return 2
		}
	}
	rest := global.Args()
	cmd := "run"
	if len(rest) > 0 {
		cmd, rest = rest[0], rest[1:]
	}
	if cmd == "version" || cmd == "--version" {
		fmt.Println(version)
		return 0
	}
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		fmt.Print(usage)
		return 0
	}

	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "configuration error:\n"+err.Error())
		return 2
	}
	log := newLogger(cfg)
	relay.Version = version

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "run":
		err = cmdRun(ctx, cfg, log)
	case "check":
		err = cmdCheck(ctx, cfg, log)
	case "rules":
		err = cmdRules(ctx, cfg, log, rest)
	case "spool":
		err = cmdSpool(cfg, rest)
	case "health":
		err = cmdHealth(cfg)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	return 0
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func newLogger(cfg config.Config) *slog.Logger {
	var level slog.Level
	_ = level.UnmarshalText([]byte(cfg.LogLevel))
	opts := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}

func cfClient(cfg config.Config) *cfapi.Client {
	return &cfapi.Client{
		BaseURL:   cfg.APIBase,
		AccountID: cfg.AccountID,
		Token:     cfg.APIToken,
		HTTP:      &http.Client{Timeout: 2 * time.Minute},
		UserAgent: "cf-email-relay/" + version,
	}
}

func smtpConfig(cfg config.Config) smtpc.Config {
	var tc *tls.Config
	if cfg.SMTPTLS != "none" {
		host := cfg.SMTPTLSServerName
		if host == "" {
			host, _, _ = strings.Cut(cfg.SMTPAddr, ":")
		}
		tc = &tls.Config{ServerName: host, InsecureSkipVerify: cfg.SMTPTLSSkipVerify, MinVersion: tls.VersionTLS12} //nolint:gosec // opt-in for internal self-signed certs
	}
	return smtpc.Config{
		Addr:      cfg.SMTPAddr,
		LMTP:      cfg.SMTPProtocol == "lmtp",
		TLS:       cfg.SMTPTLS,
		TLSConfig: tc,
		Helo:      cfg.SMTPHelo,
		Timeout:   cfg.SMTPTimeout,
	}
}

func rulesSyncer(cfg config.Config, cf *cfapi.Client, log *slog.Logger) *relay.RulesSyncer {
	if !cfg.RulesSourceConfigured() {
		return nil
	}
	rs := &relay.RulesSyncer{
		CF: cf, Namespace: cfg.KVNamespace, Key: cfg.RulesKey,
		File: cfg.RulesFile, IncludeMasked: cfg.StalwartIncludeMasked, Log: log,
	}
	if cfg.StalwartURL != "" {
		rs.Stalwart = &stalwart.Client{
			URL: cfg.StalwartURL, Token: cfg.StalwartToken,
			Username: cfg.StalwartUsername, Password: cfg.StalwartPassword,
			Logger: log,
		}
	}
	return rs
}

func cmdRun(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	if err := cfg.ValidateRun(); err != nil {
		return err
	}
	sp, err := spool.Open(cfg.SpoolDir)
	if err != nil {
		return err
	}
	defer sp.Close()
	cf := cfClient(cfg)
	rs := rulesSyncer(cfg, cf, log)
	if rs == nil {
		log.Warn("no rules source configured (RELAY_STALWART_URL / RELAY_RULES_FILE); manage the KV 'rules' key manually")
	}
	return relay.New(cfg, cf, sp, rs, smtpConfig(cfg), log).Run(ctx)
}

func cmdCheck(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	var failed []string
	report := func(name string, err error, detail string) {
		if err != nil {
			failed = append(failed, name)
			fmt.Printf("FAIL  %-10s %v\n", name, err)
			return
		}
		fmt.Printf("ok    %-10s %s\n", name, detail)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	if err := cfg.ValidateRun(); err != nil {
		report("config", err, "")
		return errors.New("configuration incomplete")
	}
	report("config", nil, "required settings present")
	cf := cfClient(cfg)

	q, err := cf.GetQueue(ctx, cfg.QueueID)
	detail := ""
	if err == nil {
		pull := false
		for _, c := range q.Consumers {
			pull = pull || c.Type == "http_pull"
		}
		detail = fmt.Sprintf("queue %q", q.Name)
		if !pull {
			err = fmt.Errorf("queue %q has no HTTP pull consumer; run: wrangler queues consumer http add %s", q.Name, q.Name)
		}
	}
	report("queue", err, detail)

	_, err = cf.KVGet(ctx, cfg.KVNamespace, cfg.RulesKey)
	switch {
	case err == nil:
		report("kv", nil, fmt.Sprintf("namespace readable, %q present", cfg.RulesKey))
	case errors.Is(err, cfapi.ErrNotFound):
		report("kv", nil, fmt.Sprintf("namespace readable, %q not set yet (Worker applies MISSING_RULES_ACTION)", cfg.RulesKey))
	default:
		report("kv", err, "")
	}

	exts, err := smtpc.Probe(ctx, smtpConfig(cfg))
	report("smtp", err, fmt.Sprintf("%s (%s) extensions: %s", cfg.SMTPAddr, cfg.SMTPProtocol, strings.Join(exts, " ")))

	if rs := rulesSyncer(cfg, cf, log); rs != nil {
		r, err := rs.Build(ctx)
		report("rules", err, fmt.Sprintf("%d recipients, %d domains (source: %s)", len(r.Recipients), len(r.Domains), r.Source))
	} else {
		fmt.Println("skip  rules      no RELAY_STALWART_URL / RELAY_RULES_FILE")
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d check(s) failed: %s", len(failed), strings.Join(failed, ", "))
	}
	return nil
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func cmdRules(ctx context.Context, cfg config.Config, log *slog.Logger, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: rules build|push [--force]|show")
	}
	fs := flag.NewFlagSet("rules "+args[0], flag.ContinueOnError)
	force := fs.Bool("force", false, "push even if unchanged or accepting nobody")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	cf := cfClient(cfg)
	switch args[0] {
	case "show":
		if err := cfg.ValidateKV(); err != nil {
			return err
		}
		b, err := cf.KVGet(ctx, cfg.KVNamespace, cfg.RulesKey)
		if err != nil {
			return err
		}
		r, err := rules.Parse(b)
		if err != nil {
			return fmt.Errorf("stored rules are not valid JSON: %w", err)
		}
		return printJSON(os.Stdout, r)
	case "build", "push":
		if !cfg.RulesSourceConfigured() {
			return errors.New("no rules source: set RELAY_STALWART_URL and/or RELAY_RULES_FILE")
		}
		rs := rulesSyncer(cfg, cf, log)
		if args[0] == "build" {
			r, err := rs.Build(ctx)
			if err != nil {
				return err
			}
			return printJSON(os.Stdout, r.Normalize())
		}
		if err := cfg.ValidateRules(); err != nil {
			return err
		}
		res, err := rs.Sync(ctx, *force)
		if err != nil {
			return err
		}
		if res.Pushed {
			fmt.Printf("pushed %d recipients / %d domains to KV key %q\n", len(res.Rules.Recipients), len(res.Rules.Domains), cfg.RulesKey)
		} else {
			fmt.Println("rules unchanged; nothing written")
		}
		return nil
	default:
		return fmt.Errorf("unknown rules subcommand %q", args[0])
	}
}

func cmdSpool(cfg config.Config, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: spool list [--failed] | spool retry ID...|--all")
	}
	sp, err := spool.OpenReadOnly(cfg.SpoolDir)
	if err != nil {
		return fmt.Errorf("open spool %s: %w", cfg.SpoolDir, err)
	}
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("spool list", flag.ContinueOnError)
		showFailed := fs.Bool("failed", false, "list failed messages")
		asJSON := fs.Bool("json", false, "JSON output")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		kind := spool.Queued
		if *showFailed {
			kind = spool.Failed
		}
		entries, err := sp.List(kind)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(os.Stdout, entries)
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tTO\tFROM\tSIZE\tATTEMPTS\tNEXT/FAILED\tLAST ERROR")
		for _, e := range entries {
			when := e.NextAttempt
			if kind == spool.Failed {
				when = e.FailedAt
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\t%s\n", e.ID, e.To, e.From, e.Size, e.Attempts, when.Local().Format(time.DateTime), e.LastError)
		}
		return tw.Flush()
	case "retry":
		fs := flag.NewFlagSet("spool retry", flag.ContinueOnError)
		all := fs.Bool("all", false, "retry every failed message")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		ids := fs.Args()
		if *all {
			entries, err := sp.List(spool.Failed)
			if err != nil {
				return err
			}
			for _, e := range entries {
				ids = append(ids, e.ID)
			}
		}
		if len(ids) == 0 {
			return errors.New("nothing to retry: give IDs or --all")
		}
		for _, id := range ids {
			if err := sp.Requeue(id); err != nil {
				return fmt.Errorf("%s: %w", id, err)
			}
			fmt.Println("requeued", id)
		}
		return nil
	default:
		return fmt.Errorf("unknown spool subcommand %q", args[0])
	}
}

func cmdHealth(cfg config.Config) error {
	sp, err := spool.OpenReadOnly(cfg.SpoolDir)
	if err != nil {
		return err
	}
	st, err := relay.ReadStatus(sp)
	if err != nil {
		return fmt.Errorf("no status file (is the relay running?): %w", err)
	}
	if age := time.Since(st.UpdatedAt); age > 2*time.Minute {
		return fmt.Errorf("status is stale (%s old)", age.Round(time.Second))
	}
	if st.Paused {
		return errors.New("pulling is paused: spool is full")
	}
	limit := max(3*cfg.PullIntervalMax, 2*time.Minute)
	if st.LastPullOK.IsZero() || time.Since(st.LastPullOK) > limit {
		return fmt.Errorf("no successful pull within %s (last error: %s)", limit, st.LastPullError)
	}
	fmt.Printf("healthy: last pull %s ago, %d spooled\n", time.Since(st.LastPullOK).Round(time.Second), st.Spooled)
	return nil
}
