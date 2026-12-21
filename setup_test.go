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
	"time"
)

func TestSetup(t *testing.T) {
	var c catalogStore
	c.Store(newCatalog())
	for _, spec := range sources {
		t.Setenv(spec.env, "")
		if spec.alias != "" {
			t.Setenv(spec.alias, "")
		}
	}
	adminSecret, clipboard := rand.Text(), rand.Text()
	reads, clears, saves := 0, 0, 0
	valid := false
	svc := &setupService{current: &c, clipboard: func(source) (string, func()) {
		reads++
		return clipboard, func() { clears++ }
	}, verify: func(spec source, k string) string {
		if valid && k == clipboard {
			return ""
		}
		return "failed"
	}, save: func(id, k string) bool { saves++; return k == clipboard }}
	keys, _ := openKeys("")
	h := c.routes(adminSecret, remoteOptions{keys: keys, setup: svc})
	var device, control string
	call := func(path string, body any, want int) string {
		t.Helper()
		data, _ := json.Marshal(body)
		method := "POST"
		if body == nil {
			method = "GET"
		}
		r := httptest.NewRequest(method, "http://127.0.0.1:8787"+path, bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(path, "/admin/") {
			r.Header.Set("X-Quecto-Admin", "1")
			r.SetBasicAuth("local", adminSecret)
		} else if device != "" {
			r.Header.Set("X-Quecto-Device", device)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: got %d, want %d", path, w.Code, want)
		}
		if strings.Contains(w.Body.String(), clipboard) || strings.Contains(w.Body.String(), adminSecret) {
			t.Fatal("secret leaked")
		}
		return w.Body.String()
	}
	act := func(action, id string, status int) string {
		return call("/admin/setup/"+action, map[string]string{"control": control, "provider": id}, status)
	}
	start := func() string {
		raw := call("/admin/setup/start", map[string][]string{"providers": {"go", "synthetic"}}, 200)
		var v struct {
			Control string
			Session pairing
		}
		if json.Unmarshal([]byte(raw), &v) != nil || v.Control == "" || !strings.Contains(v.Session.Prompt, svc.session.code) {
			t.Fatal("no pairing prompt")
		}
		control = v.Control
		return svc.session.code
	}
	claim := func(code string) {
		var v struct{ Device, Match string }
		raw := call("/setup/device", map[string]string{"code": code}, 200)
		if json.Unmarshal([]byte(raw), &v) != nil || v.Device == "" || v.Match == "" || !strings.Contains(act("status", "", 200), v.Match) {
			t.Fatal("missing confirmation")
		}
		device = v.Device
	}
	call("/setup/agent.md", nil, 200)
	call("/admin/setup/start", map[string][]string{"providers": {"unknown"}}, 400)
	code := start()
	for range 5 {
		call("/setup/device", map[string]string{"code": "wrong"}, 403)
	}
	call("/setup/device", map[string]string{"code": code}, 410)
	code = start()
	svc.session.Expires = time.Now().Add(-time.Second)
	call("/setup/device", map[string]string{"code": code}, 410)
	code = start()
	act("approve", "", 409)
	claim(code)
	call("/setup/device", map[string]string{"code": code}, 410)
	call("/setup/status", nil, 202)
	call("/status", nil, 401)
	act("import", "go", 403)
	act("approve", "", 200)
	guide := call("/setup/status", nil, 200)
	if !strings.Contains(guide, "OpenCode") || strings.Contains(guide, "OpenRouter") || strings.Contains(guide, control) {
		t.Fatal("wrong guide scope")
	}
	act("import", "command", 403)
	if reads != 0 {
		t.Fatal("unauthorized clipboard read")
	}
	act("import", "go", 502)
	if saves != 0 || clears != 0 {
		t.Fatal("invalid key stored or cleared")
	}
	valid = true
	act("import", "go", 200)
	act("import", "go", 403)
	if strings.Contains(call("/setup/status", nil, 200), "OpenCode") {
		t.Fatal("stale provider")
	}
	if strings.TrimSpace(act("import", "synthetic", 200)) != "null" || saves != 2 || clears != 2 || c.credential(sourceFor("go")) != clipboard {
		t.Fatal("import failed")
	}
	call("/setup/status", nil, 410)
	act("status", "", 410)
	call("/admin/setup/start", map[string][]string{"providers": {"go"}}, 400)
	c.saved.Clear()
	claim(start())
	act("approve", "", 200)
	svc.verify = func(source, string) string { act("cancel", "", 200); return "" }
	act("import", "go", 410)
	if saves != 2 || clears != 2 {
		t.Fatal("revocation ignored")
	}
	call("/setup/status", nil, 410)
}

func TestSetupClientRejectsRemote(t *testing.T) {
	for _, address := range []string{"http://example.org:8080", "http://localhost.example.org:8787", "http://localhost:8787/setup", "https://127.0.0.1:8787"} {
		if setupClient([]string{address}) == nil {
			t.Fatal("accepted nonlocal address")
		}
	}
}

type setupTransport func(*http.Request) (*http.Response, error)

func (f setupTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVerifyProvider(t *testing.T) {
	prev := http.DefaultTransport
	defer func() { http.DefaultTransport = prev }()
	key := rand.Text()
	t.Setenv("WORKBUDDY_GATEWAY_URL", "http://127.0.0.1:18796/v1")
	for _, spec := range sources {
		address := spec.quotaURL
		if spec.id == "openrouter" {
			address = openRouterBase + "/key"
		}
		if spec.id == "workbuddy" {
			address = spec.catalogBase() + "/models"
		}
		data := map[string]string{
			"command":    `{"windowLimits":{"weekly":{"used":1,"cap":10}}}`,
			"go":         `{"usage":{"weekly":{"percent":10}}}`,
			"openrouter": `{"data":{"label":"test"}}`,
			"synthetic":  `{"subscription":{"requests":1,"limit":10}}`,
			"workbuddy":  `{"object":"list","data":[{"id":"fast-model"}]}`,
		}[spec.id]
		for _, status := range []int{200, 401, 307} {
			http.DefaultTransport = setupTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" || r.URL.String() != address || r.Header.Get("Authorization") != "Bearer "+key {
					t.Fatal("unexpected credential destination")
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://example.invalid/"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
			})
			if (verifyProvider(spec, key) == "") != (status == 200) {
				t.Errorf("verification %s status %d", spec.id, status)
			}
		}
	}
}

func TestCommandNoWindows(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	for body, valid := range map[string]bool{`{"windowLimits":{},"credits":0}`: true, `{"error":"denied","credits":0}`: false, `{}`: false, `<html>`: false} {
		http.DefaultTransport = setupTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		if (verifyProvider(sourceFor("command"), rand.Text()) == "") != valid {
			t.Fatal("unexpected validation result")
		}
	}
}

func TestSavedKeyApproval(t *testing.T) {
	var c catalogStore
	c.Store(newCatalog())
	for _, spec := range sources {
		t.Setenv(spec.env, "")
		if spec.alias != "" {
			t.Setenv(spec.alias, "")
		}
	}
	value := rand.Text()
	allow, reloaded := false, false
	prompts := 0
	svc := &setupService{current: &c, reload: func() { reloaded = true }, readKey: func(id string, interactive bool) (string, bool) {
		if interactive {
			prompts++
		}
		if id != "command" {
			return "", false
		}
		if !interactive || !allow {
			return "", true
		}
		return value, false
	}}
	svc.loadSaved()
	keys, _ := openKeys("")
	h := c.routes("", remoteOptions{keys: keys, setup: svc})
	check := func(id string, admin bool, status int) {
		t.Helper()
		r := httptest.NewRequest("POST", "http://localhost/admin/keychain/"+id, nil)
		if admin {
			r.Header.Set("X-Quecto-Admin", "1")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status || strings.Contains(w.Body.String(), value) {
			t.Fatalf("%s: HTTP %d", id, w.Code)
		}
	}
	check("command", false, 403)
	check("go", true, 404)
	if prompts != 0 {
		t.Fatal("unexpected prompt")
	}
	check("command", true, 403)
	if reloaded {
		t.Fatal("denial was ignored")
	}
	allow = true
	check("command", true, 200)
	check("command", true, 404)
	if prompts != 2 || !reloaded || c.credential(sourceFor("command")) != value {
		t.Fatal("unlock failed")
	}
}
