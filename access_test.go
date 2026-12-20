package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTunnelBoundary(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-marker" || r.Header.Get("X-Api-Key") != "" {
			t.Error("wrong upstream credential")
		}
		var body struct{ Model string }
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "small" {
			t.Error("wrong model")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	var current catalogStore
	current.Store(&catalog{targets: []Target{
		{Provider: "command", Model: "hidden", Base: up.URL},
		{Provider: "go", Model: "other", Base: up.URL},
		{Provider: "go", Model: "small", Base: up.URL, Key: "upstream-marker"},
	}})
	keys, _ := openKeys("")
	local := current.routes("owner", remoteOptions{keys: keys})
	admin := func(path, body string, header bool, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "http://localhost/admin/"+path, strings.NewReader(body))
		req.SetBasicAuth("local", "owner")
		if header {
			req.Header.Set("X-Quecto-Admin", "1")
		}
		local.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("admin %s: %d", path, w.Code)
		}
		return w.Body.String()
	}
	admin("keys", `{"name":"bad"}`, false, 403)
	var issued struct{ Secret string }
	if json.Unmarshal([]byte(admin("keys", `{"name":"work","providers":["go"],"models":["go/small"],"limit":2}`, true, 201)), &issued) != nil || issued.Secret == "" {
		t.Fatal("key creation")
	}
	var n struct{ Origin string }
	if json.Unmarshal([]byte(admin("network", `{"mode":"tunnel"}`, true, 200)), &n) != nil || !strings.HasPrefix(n.Origin, "http://127.0.0.1:") {
		t.Fatal("listener")
	}
	defer admin("network", `{"mode":"local"}`, true, 200)
	client := http.Client{Timeout: 3 * time.Second}
	call := func(path, secret, body string, want int) string {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req, err := http.NewRequest(method, n.Origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body == "" {
			req.Header.Set("X-Api-Key", secret)
		} else {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s: %d want %d", path, res.StatusCode, want)
		}
		data, _ := io.ReadAll(res.Body)
		return string(data)
	}
	for _, path := range []string{"/", "/status", "/events", "/admin/keys", "/admin/network", "/demo"} {
		call(path, issued.Secret, "", 404)
	}
	call("/v1/models", "", "", 401)
	call("/v1/models", "owner", "", 401)
	list := call("/v1/models", issued.Secret, "", 200)
	if !strings.Contains(list, "go/small") || strings.Contains(list, "other") || strings.Contains(list, "hidden") {
		t.Fatal("unscoped model list")
	}
	call("/v1/chat/completions", issued.Secret, `{"model":"go/other"}`, 404)
	if call("/v1/chat/completions", issued.Secret, `{"model":"auto"}`, 200) != "data: [DONE]\n\n" {
		t.Fatal("stream lost")
	}
	call("/v1/chat/completions", issued.Secret, `{"model":"auto"}`, 429)
}

func TestManagementIsolation(t *testing.T) {
	var current catalogStore
	current.Store(newCatalog())
	keys, _ := openKeys("")
	local := current.routes("", remoteOptions{keys: keys})
	headless := current.routes("owner", remoteOptions{headless: true})
	for _, tc := range []struct {
		h                            http.Handler
		path, host, token, forwarded string
		code                         int
	}{
		{local, "/admin/keys", "localhost", "", "", 200},
		{local, "/admin/keys", "outside.example", "", "", 403},
		{local, "/admin/keys", "localhost", "", "proxy", 403},
		{local, "/admin/keys", "localhost", virtualPrefix + "invalid", "", 404},
		{headless, "/admin/keys", "localhost", "owner", "", 404},
		{headless, "/status", "localhost", "owner", "", 404},
		{headless, "/v1/models", "localhost", "", "", 401},
		{headless, "/v1/models", "localhost", "owner", "", 200},
	} {
		r := httptest.NewRequest("GET", "http://"+tc.host+tc.path, nil)
		r.Header.Set("X-Quecto-Admin", "1")
		r.Header.Set("X-Forwarded-For", tc.forwarded)
		r.Header.Set("X-Api-Key", tc.token)
		w := httptest.NewRecorder()
		tc.h.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Fatalf("%s got %d, want %d", tc.path, w.Code, tc.code)
		}
	}
}
