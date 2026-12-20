package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestValidation(t *testing.T) {
	for _, body := range []string{`null`, `[]`, `{}`, `{"model":null}`, `{"model":42}`, `{"model":""}`, `{"model":"a",}`, `{"model":"a"} true`, `{"model":"a"}x`, `{"model":"a","mo\u0064el":"b"}`, `{"model":"a","x":{"a":1,"a":2}}`, `{"model":"a","x":[`} {
		if _, ok := parseRequest([]byte(body)); ok {
			t.Errorf("accepted %s", body)
		}
	}
	for _, name := range []string{`mod\u0065ls`, `plug\u0069ns`, `pre\u0073et`} {
		p, ok := parseRequest([]byte(`{"model":"auto","` + name + `":null}`))
		if !ok || (Target{Provider: "openrouter"}).allowed(p.fields) {
			t.Errorf("missed restricted field %s", name)
		}
	}
}

func TestRequestRewrite(t *testing.T) {
	const before = `  {"input":[{"role":"system","content":0},{"content":[1, "hello"],"role":"us\u0065r"}],"mo\u0064el" :  `
	const after = ` , "config":{"model":"auto","raw":"<&>"}}  `
	const original = before + `"au\u0074o"` + after
	body := []byte(original)
	p, ok := parseRequest(body)
	if !ok || p.model != "auto" || string(openingContent(p.fields["input"])) != `[1, "hello"]` {
		t.Fatal("invalid request or opening turn")
	}
	for _, tc := range []struct{ model, encoded string }{{"one", `"one"`}, {`two"\`, `"two\"\\"`}} {
		reader, n := p.withModel(tc.model)
		raw, err := io.ReadAll(reader)
		if err != nil || int64(len(raw)) != n || string(raw) != before+tc.encoded+after || string(body) != original {
			t.Fatalf("bad rewrite %q", raw)
		}
	}
}

func TestRequestFallbackBytes(t *testing.T) {
	const body = `{"model":"auto", "messages":[{"role":"user","content":"auto"}], "extra":"<original>"}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		model := strings.Split(r.URL.Path, "/")[1]
		if err != nil || r.ContentLength != int64(len(raw)) || string(raw) != strings.Replace(body, "auto", model, 1) {
			t.Error("incorrect upstream body or length")
		}
		if model == "first" {
			w.WriteHeader(503)
		}
	}))
	defer up.Close()
	h := NewEngine(func() []Target {
		return []Target{{Provider: "go", Model: "first", Base: up.URL + "/first"}, {Provider: "command", Model: "second", Base: up.URL + "/second"}}
	}, nil)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	r.ContentLength = -1
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || w.Header().Get("X-Quecto-Model") != "command/second" {
		t.Fatal("no successful fallback")
	}
	r = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.ContentLength = (32 << 20) + 1
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 413 {
		t.Fatal("oversized length accepted")
	}
}
