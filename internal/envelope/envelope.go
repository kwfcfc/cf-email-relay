// Package envelope encodes and decodes queue messages:
//
//	<header JSON>\n<raw message, only when storage is "inline">
package envelope

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Version is the only envelope version this relay understands.
const Version = 1

// Storage says where the raw message lives.
type Storage string

const (
	Inline Storage = "inline"
	KV     Storage = "kv"
)

// Header is the JSON line at the start of every queue message.
type Header struct {
	V          int     `json:"v"`
	ID         string  `json:"id"`
	From       string  `json:"from"`
	To         string  `json:"to"`
	Size       int64   `json:"size"`
	ReceivedAt int64   `json:"received_at"` // unix milliseconds
	Storage    Storage `json:"storage"`
	KVKey      string  `json:"kv_key,omitempty"`
	MessageID  string  `json:"message_id,omitempty"`
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// ErrMalformed marks messages that can never be processed (poison messages).
var ErrMalformed = errors.New("malformed envelope")

// Decode splits a queue message body into header and inline raw bytes.
func Decode(body []byte) (Header, []byte, error) {
	nl := bytes.IndexByte(body, '\n')
	if nl < 0 {
		return Header{}, nil, fmt.Errorf("%w: no header terminator", ErrMalformed)
	}
	var h Header
	if err := json.Unmarshal(body[:nl], &h); err != nil {
		return Header{}, nil, fmt.Errorf("%w: header: %v", ErrMalformed, err)
	}
	if err := h.Validate(); err != nil {
		return h, nil, err
	}
	raw := body[nl+1:]
	if h.Storage == Inline && int64(len(raw)) != h.Size {
		return h, nil, fmt.Errorf("%w: inline size %d != header size %d", ErrMalformed, len(raw), h.Size)
	}
	if h.Storage == KV && len(raw) != 0 {
		return h, nil, fmt.Errorf("%w: kv envelope carries %d inline bytes", ErrMalformed, len(raw))
	}
	return h, raw, nil
}

// Encode is the inverse of Decode.
func Encode(h Header, raw []byte) ([]byte, error) {
	head, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(head)+1+len(raw))
	out = append(out, head...)
	out = append(out, '\n')
	if h.Storage == Inline {
		out = append(out, raw...)
	}
	return out, nil
}

// Validate rejects envelopes that are unsafe to put on an SMTP command line
// or into a file name.
func (h Header) Validate() error {
	if h.V != Version {
		return fmt.Errorf("%w: unsupported version %d", ErrMalformed, h.V)
	}
	if !idPattern.MatchString(h.ID) {
		return fmt.Errorf("%w: bad id %q", ErrMalformed, h.ID)
	}
	if err := checkAddress(h.From, true); err != nil {
		return fmt.Errorf("%w: from: %v", ErrMalformed, err)
	}
	if err := checkAddress(h.To, false); err != nil {
		return fmt.Errorf("%w: to: %v", ErrMalformed, err)
	}
	if len(h.MessageID) > 2048 {
		return fmt.Errorf("%w: message_id too long", ErrMalformed)
	}
	if h.Size < 0 {
		return fmt.Errorf("%w: negative size", ErrMalformed)
	}
	switch h.Storage {
	case Inline:
	case KV:
		if !strings.HasPrefix(h.KVKey, "msg:") || len(h.KVKey) > 512 {
			return fmt.Errorf("%w: bad kv_key %q", ErrMalformed, h.KVKey)
		}
	default:
		return fmt.Errorf("%w: unknown storage %q", ErrMalformed, h.Storage)
	}
	return nil
}

// DedupKey identifies a (Message-ID, recipient) pair, which stays the same
// when Email Routing retries a message under a new envelope id. It is empty
// when the message has no Message-ID.
func (h Header) DedupKey() string {
	mid := strings.ToLower(strings.TrimSpace(h.MessageID))
	if mid == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(mid + "\n" + strings.ToLower(h.To)))
	return "mid-" + hex.EncodeToString(sum[:16])
}

// NullSender reports whether the envelope sender is the null reverse-path.
func (h Header) NullSender() bool {
	return h.From == "" || h.From == "<>"
}

func checkAddress(a string, allowEmpty bool) error {
	if a == "" || a == "<>" {
		if allowEmpty {
			return nil
		}
		return errors.New("empty address")
	}
	if len(a) > 512 {
		return errors.New("address too long")
	}
	if strings.ContainsAny(a, "\r\n\x00<> \t") {
		return errors.New("address contains forbidden characters")
	}
	if !strings.Contains(a, "@") {
		return errors.New("address has no domain")
	}
	return nil
}
