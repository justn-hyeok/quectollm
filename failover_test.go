package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// Serve each target from a fake provider that answers with the status named by its model.
func failover(t *testing.T, body string, model string, targets ...Target) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var calls []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct{ Model string }
		json.NewDecoder(r.Body).Decode(&p)
		calls = append(calls, p.Model)
		code, _ := strconv.Atoi(p.Model[:3])
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(code)
		io.WriteString(w, strings.ReplaceAll(body, "MODEL", p.Model))
	}))
	defer up.Close()
	for i := range targets {
		targets[i].Provider, targets[i].Base, targets[i].Key = "p"+strconv.Itoa(i), up.URL, "plain/provider-key"
	}
	w := httptest.NewRecorder()
	h := NewEngine(func() []Target { return targets }, nil)
	h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`"}`)))
	return w, strings.Join(calls, " ")
}

func TestFailoverScope(t *testing.T) {
	for _, tc := range []struct {
		name, calls string
		status      int
		targets     []Target
	}{
		{"retired model reaches a paid route", "404 410 200", 200, []Target{{Model: "404"}, {Model: "410", Tier: 1}, {Model: "200", Tier: 2}}},
		{"bad request tries free routes only", "400 200", 200, []Target{{Model: "400"}, {Model: "200"}, {Model: "200paid", Tier: 1}}},
		{"bad request never reaches a paid route", "400 429", 400, []Target{{Model: "400"}, {Model: "429"}, {Model: "200", Tier: 1}}},
		{"oversized request stops", "413", 413, []Target{{Model: "413"}, {Model: "200", Tier: 1}}},
		{"unprocessable request stops", "422", 422, []Target{{Model: "422"}, {Model: "200"}}},
		{"last provider error wins", "429 404", 404, []Target{{Model: "429"}, {Model: "404", Tier: 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, calls := failover(t, `{"error":{"message":"from MODEL","code":"kept"}}`, "auto", tc.targets...)
			want := `{"error":{"message":"from ` + strconv.Itoa(tc.status) + `","code":"kept"}}`
			if w.Code != tc.status || calls != tc.calls || w.Body.String() != want {
				t.Fatal(w.Code, calls, w.Body.String())
			}
		})
	}
}

func TestProviderErrorBody(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"error":{"message":"bad key plain/provider-key","type":"auth"}}`, `{"error":{"message":"bad key [redacted]","type":"auth"}}`},
		{`{"error":{"message":"used sk-other-secret1 by me@example.com"}}`, `{"error":{"message":"used [redacted] by [redacted]"}}`},
		{`<script>x</script> plain/provider-key`, `{"error":{"message":"\u003cscript\u003ex\u003c/script\u003e [redacted]"}}`},
		{``, `{"error":{"message":"` + noRoute + `"}}`},
		{`null`, `{"error":{"message":"null"}}`},
	} {
		w, _ := failover(t, tc.body, "404", Target{Model: "404"})
		if w.Code != 404 || w.Header().Get("Content-Type") != "application/json" || w.Body.String() != tc.want {
			t.Error(w.Code, w.Header(), w.Body.String())
		}
	}
}
