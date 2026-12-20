package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fakeLocalClient(t *testing.T, handler http.HandlerFunc) *localClient {
	t.Helper()
	token := rand.Text()
	t.Setenv("QUECTO_TOKEN", token)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("missing authorization")
		}
		if strings.HasPrefix(r.URL.Path, "/admin/") && r.Header.Get("X-Quecto-Admin") != "1" {
			t.Error("missing admin header")
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := newLocalClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.http.CloseIdleConnections)
	return c
}

func TestLocalClientBoundaries(t *testing.T) {
	for _, raw := range []string{"http://example.org:8787", "http://127.0.0.1.example.org:8787", "http://user@localhost:8787", "http://localhost:8787/a", "http://localhost:8787/?foo", "http://localhost", "file:///tmp"} {
		if _, err := newLocalClient(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	c := fakeLocalClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			t.Error("followed redirect")
		}
		http.Redirect(w, r, "/unexpected", 302)
	})
	if _, err := c.read("status", clientFilter{}); err == nil {
		t.Error("accepted redirect")
	}
	for _, f := range []clientFilter{{From: "yesterday"}, {Key: "../keys"}, {Key: virtualPrefix + rand.Text()}, {Limit: -1}, {Limit: 501}} {
		if _, err := f.query("logs"); err == nil {
			t.Error("accepted invalid filter")
		}
	}
}

func TestLocalClientMCP(t *testing.T) {
	c := fakeLocalClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("MCP wrote to server")
		}
		switch r.URL.Path {
		case "/admin/logs":
			if r.URL.Query().Get("limit") != "4" || r.URL.Query().Get("key") != "public" {
				t.Error("bad logs filter")
			}
			io.WriteString(w, `{"count":1,"events":[{"model":"fast","prompt":"private","usage":{"input":12,"output":"private","raw":"private"},"response":"private","key":"private"}]}`)
		case "/admin/analytics":
			if r.URL.Query().Get("from") != "2026-11-01T00:00:00+09:00" {
				t.Error("bad usage filter")
			}
			io.WriteString(w, `{"total":{"cached":77,"input":"private","body":"private"},"keys":[{"key_id":"public","secret":"private","model":{"name":"private"}}]}`)
		case "/status":
			io.WriteString(w, `{"providers":[{"id":"local","note":"private","enabled":true}],"events":[{"prompt":"private"}],"quotas":{"local":[{"name":"week","remaining":53,"secret":"private"}]}}`)
		case "/v1/models":
			io.WriteString(w, `{"data":[{"id":"local/fast","secret":"private"}]}`)
		default:
			t.Error("unexpected endpoint")
			http.Error(w, "private", 500)
		}
	})
	input := `{"jsonrpc":"2.0","id":9007199254740997,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":"tools","method":"tools/list"}
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"logs","arguments":{"limit":4,"key":"public"}}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"usage","arguments":{"from":"2026-11-01T00:00:00+09:00"}}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"quota"}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"status"}}
{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"models"}}
{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"keys"}}
{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"logs","arguments":{"body":true}}}
{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"logs","arguments":{"limit":0}}}
{"jsonrpc":"2.0","id":9,"method":"write"}
{
{"jsonrpc":"2.0","id":10,"method":"ping"}
`
	var out bytes.Buffer
	if err := c.mcp(strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 13 || strings.Contains(out.String(), "private") {
		t.Fatal("unexpected output or sensitive data")
	}
	for i, match := range []string{"9007199254740997", "readOnlyHint", "input", "cached", "remaining", "enabled", "local/fast", "-32602", "-32602", "-32602", "-32601", "-32700", `"result":{}`} {
		if !json.Valid([]byte(lines[i])) || !strings.Contains(lines[i], match) {
			t.Errorf("response %d missing %q", i, match)
		}
	}
}

func TestLocalClientKeys(t *testing.T) {
	c := fakeLocalClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /admin/keys":
			io.WriteString(w, `[{"id":"public","secret":"private"}]`)
		case "PATCH /admin/keys/public", "PATCH /admin/keys/other":
			var p struct{ Paused *bool }
			if json.NewDecoder(r.Body).Decode(&p) != nil || p.Paused == nil || *p.Paused != (r.URL.Path == "/admin/keys/public") {
				t.Error("bad pause flag")
			}
		case "DELETE /admin/keys/public":
			w.WriteHeader(204)
		default:
			t.Error("unexpected key operation")
		}
	})
	for _, args := range [][]string{{"list"}, {"pause", "public"}, {"resume", "other"}, {"revoke", "public"}} {
		v, err := c.keys(args)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(v)
		if bytes.Contains(data, []byte("private")) {
			t.Fatal("key leak")
		}
	}
	if _, err := c.keys([]string{"revoke", "../other"}); err == nil {
		t.Fatal("accepted invalid key ID")
	}
}

func TestLocalClientFollow(t *testing.T) {
	var out bytes.Buffer
	err := followEvents(strings.NewReader(": heartbeat\n\ndata: {\"status\":200,\"prompt\":\"private\"}\n\n"), &out)
	if err != nil || out.String() != "{\"status\":200}\n" {
		t.Fatal("unexpected stream output")
	}
}
