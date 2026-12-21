package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOfflineReplay(t *testing.T) {
	var current catalogStore
	current.Store(demoCatalog())
	h := current.routes("", remoteOptions{})
	for range 2 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "http://127.0.0.1/demo", nil))
		if w.Code != 200 || w.Header().Get("X-Quecto-Model") != "synthetic/syn:small:text" {
			t.Fatal(w.Code, w.Header())
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/status", nil))
	var state struct {
		Demo   bool
		Events []event
	}
	if json.Unmarshal(w.Body.Bytes(), &state) != nil || !state.Demo || len(state.Events) != 6 {
		t.Fatal(w.Body.String())
	}
	for i, e := range state.Events {
		if e.Status != []int{429, 503, 200}[i%3] {
			t.Fatal(e)
		}
		if e.Status == 200 && (e.FirstMS == nil || e.Usage == nil || *e.Usage != (usage{Input: 1280, Output: 216, Cached: 768, CacheKnown: true})) {
			t.Fatal(e)
		}
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "http://127.0.0.1/v1/chat/completions", nil))
	if w.Code != 404 {
		t.Fatal("demo must not proxy")
	}
}

func TestQuotaOrderingAndFreeOnly(t *testing.T) {
	for _, free := range []bool{false, true} {
		c := newCatalog()
		c.freeOnly = free
		c.quotas["go"] = []quota{{Remaining: 90}, {Remaining: 0}}
		c.quotas["synthetic"] = []quota{{Remaining: 44}}
		c.quotas["command"] = []quota{{Remaining: 95}, {Remaining: 20}}
		for i := range c.providers {
			p := &c.providers[i]
			p.Models = []Target{{Provider: p.ID, Model: "paid", Tier: 2}}
			if p.ID == "go" {
				p.Models = append(p.Models, Target{Provider: p.ID, Model: "free-model"})
			}
		}
		c.prepare()
		if c.targets[0].Model != "free-model" {
			t.Fatal(c.targets)
		}
		if free {
			if len(c.targets) != 1 {
				t.Fatal("paid route in free-only mode")
			}
		} else if len(c.targets) != 5 || c.targets[1].Provider != "synthetic" || c.targets[2].Provider != "command" || c.targets[3].Provider != "openrouter" || c.targets[4].Provider != "workbuddy" {
			t.Fatal(c.targets)
		}
	}
}

func TestFreeOnlyRoutes(t *testing.T) {
	var current catalogStore
	c := newCatalog()
	c.freeOnly = true
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("paid request escaped") }))
	defer up.Close()
	c.providers[1].Models = []Target{{Provider: "go", Model: "paid", Tier: 2, Base: up.URL, Endpoints: []string{chat, "messages", "responses"}}, {Provider: "go", Model: "no-cost", Tier: 0, Base: up.URL}}
	c.prepare()
	current.Store(c)
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
		w := httptest.NewRecorder()
		current.routes("", remoteOptions{}).ServeHTTP(w, httptest.NewRequest("POST", "http://localhost"+path, strings.NewReader(`{"model":"go/paid"}`)))
		if w.Code != 404 {
			t.Fatal(path, w.Code)
		}
	}
	w := httptest.NewRecorder()
	current.routes("", remoteOptions{}).ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/v1/models", nil))
	if strings.Contains(w.Body.String(), "paid") || strings.Contains(w.Body.String(), "quality") {
		t.Fatal(w.Body.String())
	}
}
