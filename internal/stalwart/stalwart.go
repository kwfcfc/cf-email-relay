// Package stalwart lists deliverable addresses through Stalwart's JMAP
// management API.
package stalwart

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kwfcfc/cf-email-relay/internal/rules"
)

var using = []string{"urn:ietf:params:jmap:core", "urn:stalwart:jmap"}

const maxPages = 100_000

// Client queries one Stalwart server.
type Client struct {
	URL      string // base URL (http://stalwart:8080) or the full /jmap/ endpoint
	Token    string // Bearer token (OAuth access token / API key)
	Username string // Basic auth, used when Token is empty
	Password string
	HTTP     *http.Client
	PageSize int
	Logger   *slog.Logger
}

// MethodError is a JMAP method-level error response.
type MethodError struct {
	Method      string
	Type        string `json:"type"`
	Description string `json:"description"`
}

func (e *MethodError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("jmap %s: %s: %s", e.Method, e.Type, e.Description)
	}
	return fmt.Sprintf("jmap %s: %s", e.Method, e.Type)
}

func (c *Client) endpoint() string {
	u := strings.TrimRight(c.URL, "/")
	if strings.HasSuffix(u, "/jmap") {
		return u + "/"
	}
	return u + "/jmap/"
}

func (c *Client) logger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

type invocation struct {
	Name string
	Args json.RawMessage
	ID   string
}

func (i *invocation) UnmarshalJSON(b []byte) error {
	var parts []json.RawMessage
	if err := json.Unmarshal(b, &parts); err != nil {
		return err
	}
	if len(parts) != 3 {
		return fmt.Errorf("jmap: invocation has %d elements", len(parts))
	}
	if err := json.Unmarshal(parts[0], &i.Name); err != nil {
		return err
	}
	i.Args = parts[1]
	return json.Unmarshal(parts[2], &i.ID)
}

// call runs a single method and decodes its arguments into out.
func (c *Client) call(ctx context.Context, method string, args, out any) error {
	reqBody, err := json.Marshal(map[string]any{
		"using":       using,
		"methodCalls": []any{[]any{method, args, "c0"}},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(reqBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	} else if c.Username != "" {
		req.SetBasicAuth(c.Username, c.Password)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		snippet := string(body)
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return fmt.Errorf("jmap %s: HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(snippet))
	}
	var env struct {
		MethodResponses []invocation `json:"methodResponses"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("jmap %s: decode response: %w", method, err)
	}
	if len(env.MethodResponses) == 0 {
		return fmt.Errorf("jmap %s: empty response", method)
	}
	r := env.MethodResponses[0]
	if r.Name == "error" {
		me := &MethodError{Method: method}
		_ = json.Unmarshal(r.Args, me)
		return me
	}
	return json.Unmarshal(r.Args, out)
}

// fetchAll pages through <typ>/query and loads every object with <typ>/get.
func (c *Client) fetchAll(ctx context.Context, typ string, properties []string) ([]json.RawMessage, error) {
	page := c.PageSize
	if page <= 0 {
		page = 100
	}
	var out []json.RawMessage
	position := 0
	for range maxPages {
		var q struct {
			IDs   []string `json:"ids"`
			Total *int     `json:"total"`
			Limit *int     `json:"limit"`
		}
		if err := c.call(ctx, typ+"/query", map[string]any{"position": position, "limit": page}, &q); err != nil {
			return nil, err
		}
		if len(q.IDs) > 0 {
			var g struct {
				List []json.RawMessage `json:"list"`
			}
			if err := c.call(ctx, typ+"/get", map[string]any{"ids": q.IDs, "properties": properties}, &g); err != nil {
				return nil, err
			}
			out = append(out, g.List...)
		}
		position += len(q.IDs)
		limit := page
		if q.Limit != nil && *q.Limit > 0 {
			limit = *q.Limit
		}
		if len(q.IDs) == 0 || len(q.IDs) < limit || (q.Total != nil && position >= *q.Total) {
			return out, nil
		}
	}
	return nil, fmt.Errorf("jmap %s: too many pages", typ)
}

// setMembers decodes a Stalwart Set<String>, encoded as {"member": true},
// or a plain JSON array.
func setMembers(raw json.RawMessage) []string {
	var arr []string
	if json.Unmarshal(raw, &arr) == nil {
		return arr
	}
	var set map[string]bool
	if json.Unmarshal(raw, &set) == nil {
		var out []string
		for k, v := range set {
			if v {
				out = append(out, k)
			}
		}
		slices.Sort(out)
		return out
	}
	return nil
}

// listItems decodes a Stalwart List<T>, encoded as {"0": {...}, "1": ...},
// or a plain JSON array.
func listItems(raw json.RawMessage) []json.RawMessage {
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) == nil {
		return arr
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		ai, aerr := strconv.Atoi(a)
		bi, berr := strconv.Atoi(b)
		if aerr == nil && berr == nil {
			return ai - bi
		}
		return strings.Compare(a, b)
	})
	out := make([]json.RawMessage, 0, len(keys))
	for _, k := range keys {
		if string(obj[k]) != "null" {
			out = append(out, obj[k])
		}
	}
	return out
}

type domain struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	Aliases         json.RawMessage `json:"aliases"`
	Enable          *bool           `json:"enable"`
	CatchAllAddress *string         `json:"catchAllAddress"`
	SubAddressing   json.RawMessage `json:"subAddressing"`
}

type alias struct {
	Enable   *bool  `json:"enable"`
	Name     string `json:"name"`
	DomainID string `json:"domainId"`
}

type addressable struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	DomainID     string          `json:"domainId"`
	EmailAddress string          `json:"emailAddress"`
	Aliases      json.RawMessage `json:"aliases"`
}

type masked struct {
	Email     string  `json:"email"`
	Enable    *bool   `json:"enable"`
	ExpiresAt *string `json:"expiresAt"`
}

func enabled(b *bool) bool { return b == nil || *b }

// Rules builds a rules document from the Stalwart directory.
func (c *Client) Rules(ctx context.Context, includeMasked bool) (rules.Rules, error) {
	out := rules.Rules{Version: 1, Source: "stalwart", Domains: map[string]rules.DomainRule{}}

	rawDomains, err := c.fetchAll(ctx, "x:Domain", []string{"id", "name", "aliases", "enable", "catchAllAddress", "subAddressing"})
	if err != nil {
		return out, fmt.Errorf("list domains: %w", err)
	}
	namesByDomainID := map[string][]string{}
	for _, raw := range rawDomains {
		var d domain
		if err := json.Unmarshal(raw, &d); err != nil {
			return out, fmt.Errorf("decode domain: %w", err)
		}
		if !enabled(d.Enable) || d.Name == "" {
			continue
		}
		rule := rules.DomainRule{CatchAll: d.CatchAllAddress != nil && *d.CatchAllAddress != ""}
		var sub struct {
			Type string `json:"@type"`
		}
		if json.Unmarshal(d.SubAddressing, &sub) == nil && strings.EqualFold(sub.Type, "Disabled") {
			f := false
			rule.Subaddressing = &f
		}
		all := append([]string{d.Name}, setMembers(d.Aliases)...)
		namesByDomainID[d.ID] = all
		for _, n := range all {
			out.Domains[strings.ToLower(n)] = rule
		}
	}

	add := func(local, domainID, fallback string) {
		if local != "" && domainID != "" {
			for _, n := range namesByDomainID[domainID] {
				out.Recipients = append(out.Recipients, local+"@"+n)
			}
			return
		}
		if fallback != "" {
			out.Recipients = append(out.Recipients, fallback)
		}
	}
	addAll := func(objs []json.RawMessage, what string) error {
		for _, raw := range objs {
			var a addressable
			if err := json.Unmarshal(raw, &a); err != nil {
				return fmt.Errorf("decode %s: %w", what, err)
			}
			add(a.Name, a.DomainID, a.EmailAddress)
			for _, ar := range listItems(a.Aliases) {
				var al alias
				if json.Unmarshal(ar, &al) == nil && enabled(al.Enable) {
					add(al.Name, al.DomainID, "")
				}
			}
		}
		return nil
	}

	props := []string{"id", "name", "domainId", "emailAddress", "aliases"}
	accounts, err := c.fetchAll(ctx, "x:Account", props)
	if err != nil {
		return out, fmt.Errorf("list accounts: %w", err)
	}
	if err := addAll(accounts, "account"); err != nil {
		return out, err
	}

	lists, err := c.fetchAll(ctx, "x:MailingList", props)
	if err != nil {
		c.logger().Warn("stalwart: skipping mailing lists", "err", err)
	} else if err := addAll(lists, "mailing list"); err != nil {
		return out, err
	}

	if includeMasked {
		ms, err := c.fetchAll(ctx, "x:MaskedEmail", []string{"email", "enable", "expiresAt"})
		if err != nil {
			c.logger().Warn("stalwart: skipping masked emails", "err", err)
		}
		now := time.Now()
		for _, raw := range ms {
			var m masked
			if json.Unmarshal(raw, &m) != nil || m.Email == "" || !enabled(m.Enable) {
				continue
			}
			if m.ExpiresAt != nil {
				if t, err := time.Parse(time.RFC3339, *m.ExpiresAt); err == nil && t.Before(now) {
					continue
				}
			}
			out.Recipients = append(out.Recipients, m.Email)
		}
	}

	out = out.Normalize()
	if len(out.Domains) == 0 {
		return out, errors.New("stalwart returned no enabled domains")
	}
	return out, nil
}
