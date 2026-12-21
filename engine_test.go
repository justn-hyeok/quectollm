package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTierFallbackAndCooldown(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("CommandCode-Session-Id") != "test-room" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("incorrect upstream request")
		}
		var p struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		switch p.Model {
		case "small":
			hits.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
		case "big":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte("data: ok\n\n"))
		default:
			t.Error("unexpected model")
		}
	}))
	defer upstream.Close()
	list := []Target{
		{Provider: "command", Base: upstream.URL + "/v1", Model: "big", Tier: 1, Key: "test"},
		{Provider: "command", Base: upstream.URL + "/v1", Model: "small", Key: "test"},
	}
	h := NewEngine(func() []Target { return list }, nil)
	call := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","stream":true}`))
		req.Header.Set("X-Session-Id", "test-room")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, model := range []string{"quality", "auto", "auto", "command/big", "big"} {
		rec := call(model)
		if rec.Code != 200 || !rec.Flushed || rec.Body.String() != "data: ok\n\n" {
			t.Fatalf("%s: %d %s", model, rec.Code, rec.Body.String())
		}
	}
	if rec := call("free"); rec.Code != 503 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("free leaked to paid route: %d", rec.Code)
	}
	if hits.Load() != 1 || list[0].Tier != 1 {
		t.Fatal("incorrect cooldown or shared catalog mutation")
	}
}

func TestConversationAffinity(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/messages", nil)
	id := func(messages string) string {
		return conversation(r, payload{"messages": json.RawMessage(messages)}, []byte("test"))
	}
	a := id(`[{"role":"user","content":"hi"}]`)
	if a == "" || a != id(`[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]`) || a == id(`[{"role":"user","content":"other"}]`) {
		t.Fatal("invalid session affinity")
	}
}

func TestRouteScope(t *testing.T) {
	target := Target{Provider: "one", Model: "small", Endpoints: []string{"responses"}}
	if target.accepts("auto", "messages") || target.accepts("other/small", "responses") || !target.accepts("free", "responses") {
		t.Fatal("endpoint or explicit target mismatch")
	}
}

func TestAutoUsesRemainingFreeRouteBeforeSubscription(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/first/") {
			w.WriteHeader(429)
		}
	}))
	defer up.Close()
	list := []Target{
		{Provider: "command", Model: "first", Base: up.URL + "/first"},
		{Provider: "command", Model: "second", Base: up.URL + "/second"},
		{Provider: "synthetic", Model: "paid", Tier: 2, Base: up.URL + "/paid"},
	}
	h := NewEngine(func() []Target { return list }, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto"}`)))
	if got := w.Header().Get("X-Quecto-Model"); got != "command/second" {
		t.Fatalf("expected second free route, got %q", got)
	}
}

func TestGoSessionAndStream(t *testing.T) {
	const body = "data: {\"usage\":{\"prompt_tokens\":32,\"completion_tokens\":8}}\n\ndata: [DONE]\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-OpenCode-Session") != "test-room" || r.UserAgent() != "QuectoLLM" {
			t.Error("missing Go session or client")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(body))
	}))
	defer up.Close()
	j := &journal{}
	h := NewEngine(func() []Target { return []Target{{Provider: "go", Model: "flash", Base: up.URL}} }, j)
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":true}`))
	r.Header.Set("X-OpenCode-Session", "test-room")
	h.ServeHTTP(w, r)
	if w.Body.String() != body || len(j.history) != 1 || j.history[0].Usage == nil || j.history[0].Usage.Output != 8 || j.history[0].FirstMS == nil {
		t.Fatal("stream changed or usage missing")
	}
}

func TestFlushBeforeUpstreamFinishes(t *testing.T) {
	const first = "data: first\n\n"
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, first)
		http.NewResponseController(w).Flush()
		select {
		case <-release:
			io.WriteString(w, "data: [DONE]\n\n")
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	srv := httptest.NewServer(NewEngine(func() []Target {
		return []Target{{Provider: "go", Base: up.URL, Model: "test"}}
	}, nil))
	defer srv.Close()
	defer close(release)
	client := srv.Client()
	client.Timeout = 3 * time.Second
	res, err := client.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"test","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	buf := make([]byte, len(first))
	if _, err := io.ReadFull(res.Body, buf); err != nil || string(buf) != first {
		t.Fatalf("first chunk %q, %v", buf, err)
	}
}
