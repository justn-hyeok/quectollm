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
	for _, p := range plans {
		t.Setenv(p.poolEnv, "")
	}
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
	for _, name := range []string{"CMD_API_KEY", "COMMAND_CODE_API_KEY", "OPENCODE_GO_API_KEY", "OPENROUTER_API_KEY", "ZAI_API_KEY", "DASHSCOPE_API_KEY", "QUECTO_ALLOW_PAYG"} {
		t.Setenv(name, "")
	}
	t.Setenv("ALIBABA_CODING_KEY", "dummy")
	t.Setenv("ZAI_CODING_KEY", "dummy")
	t.Setenv("ALIBABA_TOKEN_PLAN_KEY", "dummy")
	refresh()
	if len(current.Load().targets) != 0 {
		t.Fatal("subscription entered pool")
	}
	t.Setenv("DASHSCOPE_API_KEY", "dummy")
	refresh()
	if len(current.Load().targets) != 0 {
		t.Fatal("payg without consent")
	}
	t.Setenv("QUECTO_ALLOW_PAYG", "1")
	t.Setenv("ZAI_API_KEY", "dummy")
	refresh()
	if len(current.Load().targets) != 4 {
		t.Fatal("expected 2+2 general models")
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
	for _, id := range []string{"command", "go", "openrouter"} {
		url := commandBase
		if id == "go" {
			url = goBase + "/v1"
		} else if id == "openrouter" {
			url = openRouterBase
		}
		rows, err := fetch(url)
		if err != nil {
			t.Fatal(err)
		}
		p := provider{ID: id}
		dynamic(&p, "", rows, time.Now())
		counts := [3]int{}
		for _, m := range p.Models {
			counts[m.Tier]++
		}
		t.Log(id, counts)
		if id == "openrouter" {
			if counts[0] == 0 || counts[0] != len(p.Models) {
				t.Fatal("expected only free OpenRouter models")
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
	current.Store(&catalog{providers: []provider{{Models: []Target{m}}}, targets: []Target{m}})
	s := httptest.NewServer(routes(""))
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
		r := httptest.NewRequest("GET", "/status", nil)
		if code == 200 {
			r.SetBasicAuth("local", "dummy")
		}
		w := httptest.NewRecorder()
		routes("dummy").ServeHTTP(w, r)
		if w.Code != code {
			t.Fatal(w.Code)
		}
	}
}

func TestFallbackCodes(t *testing.T) {
	for _, code := range []int{400, 401, 403, 429, 502, 503} {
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

func TestSubscriptionPool(t *testing.T) {
	for _, env := range []string{"COMMAND_CODE_API_KEY", "CMD_API_KEY", "OPENCODE_GO_API_KEY", "OPENROUTER_API_KEY", "ZAI_API_KEY", "DASHSCOPE_API_KEY"} {
		t.Setenv(env, "")
	}
	for id, p := range plans {
		t.Setenv(p.variable, "dummy-"+id)
		t.Setenv(p.poolEnv, " "+p.model+","+p.model)
	}
	refresh()
	list := current.Load().targets
	if len(list) != 3 {
		t.Fatal("expected three distinct subscriptions")
	}
	for _, target := range list {
		id := strings.TrimPrefix(target.Provider, "plan-")
		spec := plans[id]
		if target.accepts("free", chat) || target.accepts("auto", "responses") != (id == "token") || target.endpoint(chat) != spec.openAI+"/"+chat || target.endpoint("messages") != spec.base+"/v1/messages" {
			t.Fatal(id)
		}
	}
	for i := 0; i < 9; i++ {
		extra := list[0]
		extra.Model = fmt.Sprintf("low-%d", i)
		extra.Tier = 1
		list = append(list, extra)
	}
	var calls []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		id := strings.TrimPrefix(r.URL.Path, "/")
		id, _, _ = strings.Cut(id, "/")
		if r.Header.Get("Authorization") != "Bearer dummy-"+id {
			t.Error("crossed credentials")
		}
		if id != "token" {
			w.WriteHeader(429)
			return
		}
		fmt.Fprint(w, "{}")
	}))
	defer up.Close()
	for i := range list {
		list[i].Base = up.URL + "/" + strings.TrimPrefix(list[i].Provider, "plan-")
	}
	h := NewEngine(func() []Target { return list }, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[]}`)))
	up.Close()
	if w.Code != 200 || strings.Join(calls, ",") != "/zai/chat/completions,/coding/chat/completions,/token/chat/completions" {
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
