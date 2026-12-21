package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOperations(t *testing.T) {
	var calls atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"ok","role":"assistant"}}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`)
	}))
	defer up.Close()
	logs, err := openLogs(filepath.Join(t.TempDir(), "db"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.db.Close()
	keys, _ := openKeys("")
	schedule, err := openSchedule(logs)
	if err != nil {
		t.Fatal(err)
	}
	var current catalogStore
	current.Store(&catalog{targets: []Target{{Provider: "go", Model: "small", Base: up.URL}}})
	h := current.routes("", remoteOptions{keys: keys, logs: logs, schedule: schedule})
	call := func(path, body, secret, session string, want int) *httptest.ResponseRecorder {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, "http://localhost/"+path, strings.NewReader(body))
		req.Header.Set("X-Quecto-Admin", "1")
		req.Header.Set("X-Api-Key", secret)
		if session != "" {
			req.Header.Set("X-Session-Id", session)
			req.Header.Set("X-Quecto-Cache", "use")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s got %d want %d", path, w.Code, want)
		}
		return w
	}
	issue := func() string {
		var k struct{ Secret string }
		if json.Unmarshal(call("admin/keys", `{"name":"isolated-key"}`, "", "", 201).Body.Bytes(), &k) != nil || k.Secret == "" {
			t.Fatal("issue")
		}
		return k.Secret
	}
	a, b := issue(), issue()
	call("metrics", "", "", "", 404)
	backup := call("admin/backup", "", "", "", 200).Body.String()
	if strings.Contains(backup, "isolated-key") || strings.Contains(backup, a) {
		t.Fatal("private metadata exported")
	}
	call("admin/backup", "", a, "", 404)
	const path = "v1/chat/completions"
	const body = `{"model":"go/small","messages":[{"role":"user","content":"hello"}]}`
	if call(path, body, a, "s", 200).Header().Get("X-Quecto-Cache") != "" {
		t.Fatal("enabled by default")
	}
	p := *baseline
	p.Metrics = true
	p.CacheSeconds = 60
	plan := settingsArchive{1, &p, dailyRules{{"12:00", "14:00", "go"}}}
	data, _ := json.Marshal(plan)
	call("admin/backup", string(data), "", "", 204)
	call("admin/backup", strings.Replace(backup, `"rules":[]`, `"rules":[{}]`, 1), "", "", 400)
	if schedule.snapshot().active("13:00") != "go" || !logs.policy.snapshot().Metrics {
		t.Fatal("partial restore")
	}
	for _, test := range []struct{ key, session, body, result string }{
		{a, "s", body, "MISS"}, {a, "s", body, "HIT"}, {b, "s", body, "MISS"}, {a, "different", body, "MISS"}, {a, "", body, ""}, {a, "s", strings.Replace(body, "{", `{"tools":[],`, 1), ""},
	} {
		w := call(path, test.body, test.key, test.session, 200)
		if w.Header().Get("X-Quecto-Cache") != test.result || !strings.Contains(w.Body.String(), `"ok"`) {
			t.Fatal("response isolation", test.result)
		}
	}
	if calls.Load() != 6 {
		t.Fatalf("upstream %d", calls.Load())
	}
	metrics := call("metrics", "", "", "", 200).Body.String()
	if !strings.Contains(metrics, `quecto_response_cache_hits_total{provider="go"} 1`) || !strings.Contains(metrics, `quecto_input_tokens_total{provider="go"} 30`) || strings.Contains(metrics, "isolated-key") {
		t.Fatal("counter mismatch")
	}
	var result struct{ Total stats }
	if err := json.Unmarshal(call("admin/analytics", "", "", "", 200).Body.Bytes(), &result); err != nil || result.Total.LocalHits != 1 || result.Total.Input == nil || *result.Total.Input != 30 {
		t.Fatalf("unexpected cache usage: %+v", result.Total)
	}
	call("metrics", "", a, "", 404)
	call("admin/backup", backup, "", "", 204)
	call("metrics", "", "", "", 404)
	reopened, err := openSchedule(logs)
	if err != nil || len(reopened.snapshot()) != 0 {
		t.Fatal("restored schedule")
	}
}

func TestCacheExpiry(t *testing.T) {
	c := responseCache{entries: map[[32]byte]cachedResponse{{}: {time.Now().Add(-time.Second), []byte("stale")}}}
	c.expire()
	if c.lookup([32]byte{}) != nil || len(c.entries) != 0 {
		t.Error("expired response reused")
	}
}
