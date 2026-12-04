// Package smtpc delivers single-recipient messages over SMTP or LMTP.
package smtpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

// Config describes the delivery target.
type Config struct {
	Addr      string        // host:port
	LMTP      bool          // speak LMTP (LHLO) instead of SMTP (EHLO)
	TLS       string        // "none", "starttls" or "tls" (implicit)
	TLSConfig *tls.Config   // used for starttls / tls
	Helo      string        // our name in EHLO/LHLO
	Timeout   time.Duration // whole-transaction deadline
}

// Error is an SMTP-level failure.
type Error struct {
	Stage     string // connect, greeting, ehlo, starttls, mail, rcpt, data, body
	Code      int    // SMTP reply code, 0 for network/protocol errors
	Msg       string
	Permanent bool
}

func (e *Error) Error() string {
	if e.Code == 0 {
		return fmt.Sprintf("smtp %s: %s", e.Stage, e.Msg)
	}
	return fmt.Sprintf("smtp %s: %d %s", e.Stage, e.Code, e.Msg)
}

// IsPermanent reports whether err is a permanent (5xx) delivery failure.
func IsPermanent(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Permanent
}

func classify(stage string, err error) error {
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		return &Error{Stage: stage, Code: tpErr.Code, Msg: tpErr.Msg, Permanent: tpErr.Code >= 500 && tpErr.Code < 600}
	}
	return &Error{Stage: stage, Msg: err.Error()}
}

type session struct {
	conn net.Conn
	tp   *textproto.Conn
	ext  map[string]string
}

func (s *session) cmd(stage string, expect int, format string, args ...any) (string, error) {
	id, err := s.tp.Cmd(format, args...)
	if err != nil {
		return "", classify(stage, err)
	}
	s.tp.StartResponse(id)
	defer s.tp.EndResponse(id)
	_, msg, err := s.tp.ReadResponse(expect)
	if err != nil {
		return "", classify(stage, err)
	}
	return msg, nil
}

func (s *session) hello(cfg Config) error {
	verb := "EHLO"
	if cfg.LMTP {
		verb = "LHLO"
	}
	msg, err := s.cmd("ehlo", 250, "%s %s", verb, cfg.Helo)
	if err != nil {
		return err
	}
	s.ext = map[string]string{}
	lines := strings.Split(msg, "\n")
	for _, line := range lines[1:] {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		s.ext[strings.ToUpper(k)] = v
	}
	return nil
}

func needsUTF8(s ...string) bool {
	for _, v := range s {
		for i := 0; i < len(v); i++ {
			if v[i] >= 0x80 {
				return true
			}
		}
	}
	return false
}

func open(ctx context.Context, cfg Config) (*session, error) {
	var (
		conn net.Conn
		err  error
	)
	dialer := &net.Dialer{}
	switch cfg.TLS {
	case "tls":
		td := &tls.Dialer{NetDialer: dialer, Config: cfg.TLSConfig}
		conn, err = td.DialContext(ctx, "tcp", cfg.Addr)
	case "", "none", "starttls":
		conn, err = dialer.DialContext(ctx, "tcp", cfg.Addr)
	default:
		return nil, &Error{Stage: "connect", Msg: "unknown TLS mode " + cfg.TLS}
	}
	if err != nil {
		return nil, &Error{Stage: "connect", Msg: err.Error()}
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	s := &session{conn: conn, tp: textproto.NewConn(conn)}
	fail := func(e error) (*session, error) {
		s.tp.Close()
		return nil, e
	}
	if _, _, err := s.tp.ReadResponse(220); err != nil {
		return fail(classify("greeting", err))
	}
	if err := s.hello(cfg); err != nil {
		return fail(err)
	}
	if cfg.TLS == "starttls" {
		if _, ok := s.ext["STARTTLS"]; !ok {
			return fail(&Error{Stage: "starttls", Msg: "server does not offer STARTTLS"})
		}
		if _, err := s.cmd("starttls", 220, "STARTTLS"); err != nil {
			return fail(err)
		}
		tc := tls.Client(conn, cfg.TLSConfig)
		if err := tc.HandshakeContext(ctx); err != nil {
			return fail(&Error{Stage: "starttls", Msg: err.Error()})
		}
		s.conn = tc
		s.tp = textproto.NewConn(tc)
		if err := s.hello(cfg); err != nil {
			return fail(err)
		}
	}
	return s, nil
}

func defaults(cfg Config) Config {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Minute
	}
	if cfg.Helo == "" {
		cfg.Helo = "localhost"
	}
	return cfg
}

// Probe connects, greets and quits; it returns the advertised extensions.
func Probe(ctx context.Context, cfg Config) ([]string, error) {
	cfg = defaults(cfg)
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	s, err := open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer s.tp.Close()
	exts := make([]string, 0, len(s.ext))
	for k := range s.ext {
		exts = append(exts, k)
	}
	_, _ = s.cmd("quit", 221, "QUIT")
	return exts, nil
}

// Deliver sends one message. data is the complete RFC 5322 message; line
// endings are normalised to CRLF and dot-stuffing is applied.
func Deliver(ctx context.Context, cfg Config, from, to string, size int64, data io.Reader) (err error) {
	cfg = defaults(cfg)
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	s, err := open(ctx, cfg)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { s.conn.Close() })
	defer stop()
	defer func() {
		if err == nil {
			_, _ = s.cmd("quit", 221, "QUIT")
		}
		s.tp.Close()
	}()

	params := ""
	if _, ok := s.ext["SIZE"]; ok && size > 0 {
		params += " SIZE=" + strconv.FormatInt(size, 10)
	}
	if _, ok := s.ext["8BITMIME"]; ok {
		params += " BODY=8BITMIME"
	}
	if needsUTF8(from, to) {
		if _, ok := s.ext["SMTPUTF8"]; !ok {
			return &Error{Stage: "mail", Code: 553, Msg: "5.6.7 internationalised address but server lacks SMTPUTF8", Permanent: true}
		}
		params += " SMTPUTF8"
	}
	if from == "<>" {
		from = ""
	}
	if _, err := s.cmd("mail", 250, "MAIL FROM:<%s>%s", from, params); err != nil {
		return err
	}
	if _, err := s.cmd("rcpt", 25, "RCPT TO:<%s>", to); err != nil {
		return err
	}
	if _, err := s.cmd("data", 354, "DATA"); err != nil {
		return err
	}
	w := s.tp.DotWriter()
	if _, err := io.Copy(w, data); err != nil {
		w.Close()
		return &Error{Stage: "body", Msg: err.Error()}
	}
	if err := w.Close(); err != nil {
		return &Error{Stage: "body", Msg: err.Error()}
	}
	// SMTP: one reply for the transaction. LMTP: one reply per accepted
	// recipient, and we always send exactly one.
	if _, _, err := s.tp.ReadResponse(250); err != nil {
		return classify("data", err)
	}
	return nil
}
