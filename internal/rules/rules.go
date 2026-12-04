// Package rules defines the recipient rules document the Worker reads from KV.
package rules

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

type DomainRule struct {
	CatchAll      bool  `json:"catch_all,omitempty"`
	Subaddressing *bool `json:"subaddressing,omitempty"`
}

// Rules is the JSON document stored in KV. The Worker parses the same schema.
type Rules struct {
	Version             int                   `json:"version"`
	GeneratedAt         string                `json:"generated_at,omitempty"`
	Source              string                `json:"source,omitempty"`
	Recipients          []string              `json:"recipients,omitempty"`
	Domains             map[string]DomainRule `json:"domains,omitempty"`
	SubaddressSeparator *string               `json:"subaddress_separator,omitempty"`
	DenySenders         []string              `json:"deny_senders,omitempty"`
	DenyRecipients      []string              `json:"deny_recipients,omitempty"`
}

// ErrAcceptsNothing guards against pushing rules that reject every recipient,
// for example after Stalwart returns an empty directory.
var ErrAcceptsNothing = errors.New("rules accept no recipient (no recipients and no catch-all domain)")

// Load reads a rules file. Missing "version" defaults to 1.
func Load(path string) (Rules, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Rules{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var r Rules
	if err := dec.Decode(&r); err != nil {
		return Rules{}, fmt.Errorf("%s: %w", path, err)
	}
	if r.Version == 0 {
		r.Version = 1
	}
	return r, r.Validate()
}

func normList(in []string) []string {
	set := map[string]struct{}{}
	for _, s := range in {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" {
			set[s] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// Normalize lowercases, trims, de-duplicates and sorts all lists.
func (r Rules) Normalize() Rules {
	out := r
	if out.Version == 0 {
		out.Version = 1
	}
	out.Recipients = normList(r.Recipients)
	out.DenySenders = normList(r.DenySenders)
	out.DenyRecipients = normList(r.DenyRecipients)
	if len(r.Domains) > 0 {
		out.Domains = make(map[string]DomainRule, len(r.Domains))
		for d, rule := range r.Domains {
			d = strings.ToLower(strings.TrimSpace(d))
			if d == "" {
				continue
			}
			prev := out.Domains[d]
			prev.CatchAll = prev.CatchAll || rule.CatchAll
			if rule.Subaddressing != nil {
				v := *rule.Subaddressing
				prev.Subaddressing = &v
			}
			out.Domains[d] = prev
		}
	}
	return out
}

// Validate checks the document the same way the Worker does.
func (r Rules) Validate() error {
	if r.Version != 1 {
		return fmt.Errorf("unsupported rules version %d", r.Version)
	}
	for _, a := range r.Recipients {
		at := strings.LastIndexByte(a, '@')
		if at <= 0 || at == len(a)-1 {
			return fmt.Errorf("invalid recipient address %q", a)
		}
	}
	for d := range r.Domains {
		if strings.TrimSpace(d) == "" || strings.Contains(d, "@") {
			return fmt.Errorf("invalid domain %q", d)
		}
	}
	for _, s := range r.DenySenders {
		if strings.TrimSpace(s) == "@" {
			return errors.New("deny_senders entry '@' has no domain")
		}
	}
	return nil
}

// AcceptsSomething reports whether at least one address can be accepted.
func (r Rules) AcceptsSomething() bool {
	if len(r.Recipients) > 0 {
		return true
	}
	for _, d := range r.Domains {
		if d.CatchAll {
			return true
		}
	}
	return false
}

// Merge overlays o onto r: lists are unioned, domain settings from o win,
// and scalar fields from o win when set.
func Merge(r, o Rules) Rules {
	out := Rules{
		Version:        1,
		Recipients:     append(slices.Clone(r.Recipients), o.Recipients...),
		DenySenders:    append(slices.Clone(r.DenySenders), o.DenySenders...),
		DenyRecipients: append(slices.Clone(r.DenyRecipients), o.DenyRecipients...),
		Domains:        map[string]DomainRule{},
	}
	for _, src := range []map[string]DomainRule{r.Domains, o.Domains} {
		for d, rule := range src {
			d = strings.ToLower(strings.TrimSpace(d))
			prev, seen := out.Domains[d]
			if !seen {
				out.Domains[d] = rule
				continue
			}
			prev.CatchAll = prev.CatchAll || rule.CatchAll
			if rule.Subaddressing != nil {
				prev.Subaddressing = rule.Subaddressing
			}
			out.Domains[d] = prev
		}
	}
	out.SubaddressSeparator = r.SubaddressSeparator
	if o.SubaddressSeparator != nil {
		out.SubaddressSeparator = o.SubaddressSeparator
	}
	var sources []string
	for _, s := range []string{r.Source, o.Source} {
		if s != "" {
			sources = append(sources, s)
		}
	}
	out.Source = strings.Join(sources, "+")
	return out.Normalize()
}

// Hash returns a stable digest of the content, ignoring generated_at.
func (r Rules) Hash() (string, error) {
	c := r.Normalize()
	c.GeneratedAt = ""
	b, err := json.Marshal(c) // map keys are marshalled in sorted order
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Marshal renders the document pushed to KV.
func (r Rules) Marshal() ([]byte, error) {
	return json.Marshal(r.Normalize())
}

// Parse decodes a document read back from KV.
func Parse(b []byte) (Rules, error) {
	var r Rules
	if err := json.Unmarshal(b, &r); err != nil {
		return Rules{}, err
	}
	return r, nil
}
