package stalwart

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const fakePageLimit = 2

func fakeJMAP(t *testing.T, objects map[string][]map[string]any, forbidden map[string]bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jmap/" || r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "nope", http.StatusUnauthorized)
			return
		}
		var req struct {
			Using       []string             `json:"using"`
			MethodCalls [][3]json.RawMessage `json:"methodCalls"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		var name, id string
		_ = json.Unmarshal(req.MethodCalls[0][0], &name)
		_ = json.Unmarshal(req.MethodCalls[0][2], &id)
		typ, verb, _ := strings.Cut(name, "/")
		if forbidden[typ] {
			_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{"error", map[string]any{"type": "forbidden"}, id}}})
			return
		}
		objs := objects[typ]
		var resp any
		switch verb {
		case "query":
			var args struct{ Position int }
			_ = json.Unmarshal(req.MethodCalls[0][1], &args)
			ids := []string{}
			for i := args.Position; i < len(objs) && i < args.Position+fakePageLimit; i++ {
				ids = append(ids, objs[i]["id"].(string))
			}
			resp = map[string]any{"ids": ids, "position": args.Position, "limit": fakePageLimit}
		case "get":
			var args struct{ IDs []string }
			_ = json.Unmarshal(req.MethodCalls[0][1], &args)
			list := []any{}
			for _, o := range objs {
				for _, want := range args.IDs {
					if o["id"] == want {
						list = append(list, o)
					}
				}
			}
			resp = map[string]any{"list": list}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{name, resp, id}}})
	}))
}

func TestRulesFromDirectory(t *testing.T) {
	srv := fakeJMAP(t, map[string][]map[string]any{
		"x:Domain": {
			{"id": "d1", "name": "example.com", "aliases": map[string]any{"example.net": true}, "subAddressing": map[string]any{"@type": "Enabled"}},
			{"id": "d2", "name": "catch.test", "catchAllAddress": "admin@example.com", "subAddressing": map[string]any{"@type": "Disabled"}},
			{"id": "d3", "name": "off.test", "enable": false},
		},
		"x:Account": {
			{"id": "a1", "name": "alice", "domainId": "d1", "emailAddress": "alice@example.com",
				"aliases": map[string]any{
					"0": map[string]any{"name": "al", "domainId": "d1"},
					"1": map[string]any{"name": "old", "domainId": "d1", "enable": false},
				}},
			{"id": "a2", "name": "bob", "domainId": "d2"},
			{"id": "a3", "name": "carol", "domainId": "d3"},
		},
		"x:MailingList": {
			{"id": "l1", "name": "team", "domainId": "d1", "aliases": []any{}},
		},
	}, map[string]bool{"x:MaskedEmail": true})
	defer srv.Close()

	c := &Client{URL: srv.URL, Token: "secret"}
	r, err := c.Rules(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	want := "al@example.com,al@example.net,alice@example.com,alice@example.net,bob@catch.test,team@example.com,team@example.net"
	if got := strings.Join(r.Recipients, ","); got != want {
		t.Fatalf("recipients:\n got %s\nwant %s", got, want)
	}
	if !r.Domains["catch.test"].CatchAll || r.Domains["catch.test"].Subaddressing == nil || *r.Domains["catch.test"].Subaddressing {
		t.Fatalf("catch.test rule %+v", r.Domains["catch.test"])
	}
	if _, ok := r.Domains["off.test"]; ok {
		t.Fatal("disabled domain must be skipped")
	}
	if _, ok := r.Domains["example.net"]; !ok {
		t.Fatal("domain alias must be listed")
	}
}

func TestRulesAuthFailure(t *testing.T) {
	srv := fakeJMAP(t, nil, nil)
	defer srv.Close()
	c := &Client{URL: srv.URL + "/jmap", Token: "wrong"}
	_, err := c.Rules(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("want 401 error, got %v", err)
	}
}
