package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
)

func TestCompatibleLifecycle(t *testing.T) {
	dir := t.TempDir()
	owner, secret := rand.Text(), rand.Text()
	logs, err := openLogs(filepath.Join(dir, "usage.sqlite"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.db.Close()
	policy := *baseline
	policy.CacheSeconds = 60
	if err := policy.prepare(); err != nil {
		t.Fatal(err)
	}
	logs.policy.current.Store(&policy)
	var calls atomic.Int32
	schedule, err := openSchedule(logs)
	if err != nil {
		t.Fatal(err)
	}
	var handler http.Handler
	var current *catalogStore
	restart := func(free bool) {
		keys, err := openKeys(filepath.Join(dir, "private", "keys.json"))
		if err != nil {
			t.Fatal(err)
		}
		store, err := openConnections(dir)
		if err != nil {
			t.Fatal(err)
		}
		current = &catalogStore{connections: store, policy: logs.policy}
		c := newCatalog()
		c.freeOnly = free
		current.publish(c)
		handler = current.routes(owner, remoteOptions{keys: keys, logs: logs, schedule: schedule})
	}
	restart(false)
	call := func(method, path, token string, body any, want int) []byte {
		t.Helper()
		data, _ := json.Marshal(body)
		req := httptest.NewRequest(method, "http://localhost"+path, bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Quecto-Admin", "1")
		req.Header.Set("X-Quecto-Cache", "use")
		req.Header.Set("X-Session-Id", "same")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if bytes.Contains(w.Body.Bytes(), []byte(secret)) {
			t.Fatal("exposed credential")
		}
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d", method, path, w.Code, want)
		}
		return w.Body.Bytes()
	}
	const admin = "/admin/connections"
	call("GET", admin, "", nil, 401)
	req := httptest.NewRequest("GET", "http://localhost"+admin, nil)
	req.SetBasicAuth("local", owner)
	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, req)
	if denied.Code != 403 {
		t.Fatal("admin header missing")
	}
	trap := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed redirect") }))
	defer trap.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/anthropic/") {
			if r.Header.Get("X-Api-Key") != secret || r.Header.Get("Anthropic-Version") == "" || r.Header.Get("Authorization") != "" {
				t.Error("anthropic headers")
			}
		} else if strings.HasPrefix(r.URL.Path, "/local/") {
			if apiKey(r) != "" {
				t.Error("unexpected key")
			}
		} else if r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("X-Api-Key") != "" {
			t.Error("openai headers")
		}
		switch r.URL.Path {
		case "/redirect/models", "/fail/chat/completions":
			http.Redirect(w, r, trap.URL, 307)
		case "/bad/models":
			http.Error(w, secret, 401)
		case "/local/models":
			w.WriteHeader(405)
		case "/local/chat/completions":
			b, _ := io.ReadAll(r.Body)
			if string(b) != "{}" {
				t.Error("billable probe")
			}
			http.Error(w, `{"error":"missing model"}`, 400)
		case "/v1/models", "/anthropic/models", "/fail/models":
			io.WriteString(w, `{"data":[{"id":"small"}]}`)
		case "/v1/chat/completions", "/anthropic/messages":
			var in struct{ Model string }
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Model != "small" {
				t.Error("incorrect model")
			}
			calls.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"model": "small", "text": secret, "choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": "hello"}}}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 5}})
		default:
			t.Error("unexpected endpoint")
			w.WriteHeader(404)
		}
	}))
	defer upstream.Close()
	for _, path := range []string{"/redirect", "/bad"} {
		call("POST", admin, owner, map[string]any{"kind": "openai", "base": upstream.URL + path, "key": secret, "models": []string{"small"}}, 422)
	}
	if len(current.Load().targets) != 0 {
		t.Fatal("failed registration published")
	}
	add := func(kind, path string, priority int) {
		call("POST", admin, owner, map[string]any{"kind": kind, "base": upstream.URL + path, "key": secret, "priority": priority}, 204)
	}
	add("openai", "", 0)
	add("anthropic", "/anthropic", 0)
	add("openai", "/fail", 5)
	data, err := os.ReadFile(current.connections.file)
	if err != nil || bytes.Contains(data, []byte(secret)) {
		t.Fatal("unsafe storage")
	}
	restart(true)
	if len(current.Load().targets) != 0 {
		t.Fatal("unknown price treated as free")
	}
	restart(false)
	var rows []connection
	if json.Unmarshal(call("GET", admin, owner, nil, 200), &rows) != nil || len(rows) != 3 {
		t.Fatal("restart")
	}
	id := rows[0].ID
	auto := map[string]any{"model": "auto", "messages": []any{map[string]string{"role": "user", "content": "hello"}}}
	call("POST", "/v1/messages", owner, auto, 200)
	call("POST", "/v1/chat/completions", owner, auto, 200)
	status := call("GET", "/status", owner, nil, 200)
	if !bytes.Contains(status, []byte(`"status":502`)) {
		t.Fatal("missing failover")
	}
	issue := func(usd int) string {
		var issued struct{ Secret string }
		if json.Unmarshal(call("POST", "/admin/keys", owner, map[string]any{"name": "restricted", "providers": []string{id}, "models": []string{id + "/small"}, "daily_usd": usd}, 201), &issued) != nil || issued.Secret == "" {
			t.Fatal("issue")
		}
		return issued.Secret
	}
	restricted := issue(1)
	call("GET", admin, restricted, nil, 404)
	call("POST", "/v1/messages", restricted, auto, 404)
	call("POST", "/v1/chat/completions", restricted, auto, 429)
	call("PUT", admin+"/"+id, owner, map[string]any{"kind": "openai", "base": trap.URL}, 400)
	call("PUT", admin+"/"+id, owner, map[string]any{"kind": "openai", "base": upstream.URL, "input": 1, "output": 2}, 204)
	call("POST", "/v1/chat/completions", restricted, auto, 200)
	before := calls.Load()
	call("POST", "/v1/chat/completions", restricted, auto, 200)
	if calls.Load() != before {
		t.Fatal("missed cache")
	}
	call("PUT", admin+"/"+id, owner, map[string]any{"kind": "openai", "base": upstream.URL, "input": 1, "output": 2}, 204)
	call("POST", "/v1/chat/completions", restricted, auto, 200)
	if calls.Load() != before+1 {
		t.Fatal("replayed stale cache")
	}
	for _, path := range []string{"/admin/backup", "/admin/logs", "/admin/logs?format=csv", "/status"} {
		call("GET", path, owner, nil, 200)
	}
	call("DELETE", admin+"/"+id, owner, nil, 204)
	restart(false)
	if bytes.Contains(call("GET", "/v1/models", restricted, nil, 200), []byte(id)) {
		t.Fatal("deleted route restored")
	}
	manual := map[string]any{"kind": "openai", "base": upstream.URL + "/local"}
	call("POST", admin, owner, manual, 422)
	manual["models"] = []string{"manual"}
	call("POST", admin, owner, manual, 204)
}

func TestCompatibleSafety(t *testing.T) {
	for _, raw := range []string{"http://example.org", "https://user@example.org", "https://example.org/?q", "https://example.org/#", "https://example.org/../x", "http://localhost.example.org"} {
		if base, _ := compatibleBase(raw); base != "" {
			t.Fatal("accepted unsafe base")
		}
	}
	key := rand.Text()
	filter := &echoFilter{ReadCloser: io.NopCloser(iotest.OneByteReader(strings.NewReader("a" + key + "z"))), key: []byte(key)}
	data, err := io.ReadAll(filter)
	if err != nil || string(data) != "a[redacted]z" {
		t.Fatal("split credential")
	}
}
