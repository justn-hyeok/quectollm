package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCatalogPolicy(t *testing.T) {
	rows := []model{{ID: "stealth/crux-alpha:free", Supported: []string{"/chat/completions", "/unsupported"}}, {ID: "claude-test", Supported: []string{"/messages"}}}
	p := provider{ID: "command"}
	dynamic(&p, "", rows, cruxExpiry.Add(-time.Second))
	if len(p.Models) != 1 || p.Models[0].Tier != 0 || len(p.Models[0].Endpoints) != 1 {
		t.Fatal(p)
	}
	p.Models = nil
	dynamic(&p, "", rows, cruxExpiry)
	if len(p.Models) != 0 {
		t.Fatal("expired promotion")
	}
	for _, spec := range sources {
		t.Setenv(spec.env, "")
		if spec.alias != "" {
			t.Setenv(spec.alias, "")
		}
	}
	var current catalogStore
	current.refresh(false)
	c := current.Load()
	if len(c.providers) != len(sources) || len(c.targets) != 0 {
		t.Fatal("expected all providers and no routes without keys")
	}
}

func TestGoModelAPIs(t *testing.T) {
	var rows []model
	err := json.Unmarshal([]byte(`[
		{"type":"chat","id":"one","api":{"chat-completions":{"base_url":"https://invalid.test"},"messages":null}},
		{"type":"chat","id":"two","api":{"messages":{},"responses":{}}},
		{"type":"chat","id":"unknown","api":{"other":{},"responses":false}},
		{"type":"chat","id":"missing"}
	]`), &rows)
	if err != nil {
		t.Fatal(err)
	}
	p := provider{ID: "go"}
	dynamic(&p, "", rows, time.Now())
	if len(p.Models) != 2 {
		t.Fatal(p.Models)
	}
	one, two := p.Models[0], p.Models[1]
	if !one.accepts("one", chat) || one.accepts("auto", "messages") || one.endpoint(chat) != goBase+"/openai/v1/"+chat {
		t.Fatal(one)
	}
	if two.accepts("auto", chat) || !two.accepts("two", "responses") || !two.accepts("auto", "messages") || two.endpoint("messages") != goBase+"/anthropic/v1/messages" {
		t.Fatal(two)
	}
}

func TestLiveCatalog(t *testing.T) {
	if os.Getenv("QUECTO_TEST_PUBLIC") != "1" {
		t.Skip("public metadata only")
	}
	t.Setenv("QUECTO_OPENROUTER_MODELS", "")
	for _, spec := range sources {
		id := spec.id
		key := os.Getenv(spec.env)
		if id == "workbuddy" && key == "" {
			key = workbuddyToken()
			if key == "" || !workbuddyHealthy("http://127.0.0.1:18796") && os.Getenv("WORKBUDDY_GATEWAY_URL") == "" {
				t.Log(id, "skipped: local gateway token is not available")
				continue
			}
		}
		rows, err := fetch(spec, key)
		if err != nil {
			t.Fatal(err)
		}
		p := provider{ID: id}
		dynamic(&p, key, rows, time.Now())
		counts := [3]int{}
		for _, m := range p.Models {
			counts[m.Tier]++
		}
		t.Log(id, counts)
		if id == "openrouter" {
			if counts[0] == 0 || counts[0] != len(p.Models) {
				t.Fatal("expected only free OpenRouter models")
			}
		} else if id == "synthetic" {
			if counts[2] == 0 || counts[2] != len(p.Models) {
				t.Fatal("expected non-free models")
			}
		} else if id == "workbuddy" {
			if counts[1]+counts[2] == 0 {
				t.Fatal("missing routes")
			}
		} else if counts[1] == 0 || counts[2] == 0 {
			t.Fatal("missing routes")
		}
	}
}

func TestServer(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "{}") }))
	defer upstream.Close()
	m := Target{Provider: "command", Model: "small", Base: upstream.URL, Key: "redaction-marker"}
	var current catalogStore
	current.Store(&catalog{providers: []provider{{Models: []Target{m}}}, targets: []Target{m}})
	s := httptest.NewServer(current.routes("", remoteOptions{}))
	defer s.Close()
	c := http.Client{Timeout: 3 * time.Second}
	stream, err := c.Get(s.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	resp, err := c.Post(s.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"free","messages":[{"role":"user","content":"private-marker"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal(resp.Status)
	}
	scan := bufio.NewScanner(stream.Body)
	var e event
	for scan.Scan() {
		if line, ok := strings.CutPrefix(scan.Text(), "data: "); ok {
			if json.Unmarshal([]byte(line), &e) != nil {
				t.Fatal("invalid event")
			}
			break
		}
	}
	if e.Model != "small" || e.Status != 200 {
		t.Fatal(e)
	}
	for _, path := range []string{"/", "/status", "/v1/models"} {
		res, err := c.Get(s.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || strings.Contains(string(b), "redaction-marker") || strings.Contains(string(b), "private-marker") {
			t.Fatal(path)
		}
	}
	for _, code := range []int{401, 200} {
		r := httptest.NewRequest("GET", "http://localhost/status", nil)
		if code == 200 {
			r.SetBasicAuth("local", "dummy")
		}
		w := httptest.NewRecorder()
		current.routes("dummy", remoteOptions{}).ServeHTTP(w, r)
		if w.Code != code {
			t.Fatal(w.Code)
		}
	}
}

func TestFallbackCodes(t *testing.T) {
	for _, code := range []int{400, 401, 402, 403, 429, 502, 503} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer first" {
				w.WriteHeader(code)
				return
			}
			w.WriteHeader(200)
		}))
		h := NewEngine(func() []Target {
			return []Target{{Provider: "a", Model: "one", Base: up.URL, Key: "first"}, {Provider: "b", Model: "two", Base: up.URL, Key: "second"}}
		}, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto"}`)))
		up.Close()
		if w.Code != 200 || w.Header().Get("X-Quecto-Model") != "b/two" {
			t.Fatal(code, w.Code)
		}
	}
}

func TestPassRouting(t *testing.T) {
	var list []Target
	for _, id := range []string{"synthetic", "command"} {
		p := provider{ID: id}
		rows := []model{{ID: "lab/model", Supported: []string{"/chat/completions"}, OutputModalities: []string{"text"}}, {ID: "image", OutputModalities: []string{"image"}}, {ID: "infinite:small", OutputModalities: []string{"text"}}}
		dynamic(&p, "dummy-"+id, rows, time.Now())
		if len(p.Models) != 1 || p.Models[0].accepts("free", chat) || !p.Models[0].accepts(id+"/lab/model", chat) || p.Models[0].accepts("auto", "responses") {
			t.Fatal(id)
		}
		list = append(list, p.Models[0])
	}
	if list[0].endpoint("messages") != "https://api.synthetic.new/anthropic/v1/messages" || !list[0].accepts("auto", "messages") || list[0].endpoint(chat) != "https://api.synthetic.new/openai/v1/chat/completions" || list[1].endpoint(chat) != commandBase+"/"+chat || list[1].accepts("auto", "messages") {
		t.Fatal("wrong protocol")
	}
	for i := 0; i < 9; i++ {
		extra := list[0]
		extra.Model = fmt.Sprintf("low-%d", i)
		extra.Tier = 2
		list = append([]Target{extra}, list...)
	}
	var calls []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		id := strings.TrimPrefix(r.URL.Path, "/")
		id, _, _ = strings.Cut(id, "/")
		if r.Header.Get("Authorization") != "Bearer dummy-"+id {
			t.Error("crossed credentials")
		}
		if id != "command" {
			w.WriteHeader(429)
			return
		}
		fmt.Fprint(w, "{}")
	}))
	defer up.Close()
	for i := range list {
		list[i].Base = up.URL + "/" + list[i].Provider
	}
	h := NewEngine(func() []Target { return list }, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[]}`)))
	up.Close()
	if w.Code != 200 || strings.Join(calls, ",") != "/synthetic/chat/completions,/command/chat/completions" {
		t.Fatal(w.Code, calls)
	}
}

func TestOpenRouter(t *testing.T) {
	var rows []model
	err := json.Unmarshal([]byte(`[
		{"id":"lab/a:free","architecture":{"output_modalities":["text"]},"pricing":{"prompt":"0","completion":"0"}},
		{"id":"lab/b:free","architecture":{"output_modalities":["text"]},"pricing":{"prompt":"0","completion":"0","request":"1"}},
		{"id":"lab/c:free","architecture":{"output_modalities":["text"]},"pricing":{"prompt":"0"}},
		{"id":"lab/d:free","architecture":{"output_modalities":["image"]},"pricing":{"prompt":"0","completion":"0"}},
		{"id":"lab/paid","architecture":{"output_modalities":["text"]},"pricing":{"prompt":"1","completion":"2","tiers":[]}}
	]`), &rows)
	if err != nil {
		t.Fatal(err)
	}
	p := provider{ID: "openrouter"}
	t.Setenv("QUECTO_OPENROUTER_MODELS", "")
	dynamic(&p, "marker", rows, time.Now())
	if len(p.Models) != 1 || p.Models[0].Model != "lab/a:free" || !p.Models[0].accepts("free", chat) || p.Models[0].endpoint(chat) != "https://openrouter.ai/api/v1/chat/completions" {
		t.Fatal("wrong free catalog")
	}
	t.Setenv("QUECTO_OPENROUTER_MODELS", "lab/b:free, lab/paid")
	p.Models = nil
	dynamic(&p, "marker", rows, time.Now())
	if len(p.Models) != 2 || !p.Models[1].accepts("openrouter/lab/paid", chat) || p.Models[1].accepts("free", chat) {
		t.Fatal("wrong paid selection")
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model  string
			Stream bool
		}
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer marker" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "lab/a:free" || !body.Stream {
			t.Error("incorrect OpenRouter request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	p.Models[0].Base = up.URL
	h := NewEngine(func() []Target { return p.Models }, nil)
	for _, extra := range []string{"", `,"models":["lab/paid"]`, `,"plugins":[]`, `,"preset":"other"`} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"free","stream":true`+extra+`}`)))
		if extra == "" && (w.Code != 200 || !w.Flushed || w.Body.String() != "data: [DONE]\n\n") || extra != "" && w.Code != 404 {
			t.Fatal(extra, w.Code)
		}
	}
}
