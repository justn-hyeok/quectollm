package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStreamOutcome(t *testing.T) {
	for _, tc := range []struct{ endpoint, data, want string }{
		{"chat/completions", "data: [DONE]\r\n\r\n", "complete"},
		{"chat/completions", "data: [DONE]\n", "interrupted"},
		{"chat/completions", "data: {\"content\":\"[DONE]\"}\n\n", "interrupted"},
		{"responses", "data: {\"type\":\"response.completed\"}\n\n", "complete"},
		{"messages", "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", "complete"},
		{"messages", "event: message_stop\n\n", "interrupted"},
		{"messages", "data: [DONE]\n\n", "interrupted"},
		{"messages", "data: {\"text\":\"message_stop\"}\n\n", "interrupted"},
	} {
		r := newUsageReader("text/event-stream; charset=utf-8")
		for i := 0; i < len(tc.data); i++ {
			r.Feed([]byte(tc.data[i : i+1]))
		}
		if got := r.outcome(tc.endpoint, 200); got != tc.want {
			t.Errorf("%s %q: %s", tc.endpoint, tc.data, got)
		}
		if r.outcome(tc.endpoint, 499) != "" || r.outcome(tc.endpoint, 502) != "interrupted" {
			t.Fatal("transport error attribution")
		}
	}
	r := newUsageReader("text/event-stream")
	r.Feed([]byte(strings.Repeat("a", maxUsageBytes+1) + "\n\n"))
	if r.outcome("responses", 200) != "unknown" {
		t.Fatal("oversized event counted as interrupted")
	}
}

func TestStreamMissingTerminalEvent(t *testing.T) {
	const body = "data: {\"usage\":{\"completion_tokens\":7}}\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, body)
	}))
	defer up.Close()
	j := &journal{}
	h := NewEngine(func() []Target {
		return []Target{{Provider: "go", Model: "one", Base: up.URL}, {Provider: "go", Model: "two", Base: up.URL}}
	}, j)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":true}`)))
	if w.Code != 200 || w.Body.String() != body || len(j.history) != 1 {
		t.Fatal("response changed or retried")
	}
	e := j.history[0]
	if e.Status != 502 || e.StreamOutcome != "interrupted" || e.Usage == nil || e.Usage.Output != 7 {
		t.Fatalf("bad event: %+v", e)
	}
	providers := groups{}
	for _, row := range []event{e, {Provider: "go", Status: 200, StreamOutcome: "complete"}, {Provider: "go", Status: 200}, {Provider: "go", Status: 499}, {Provider: "other", Status: 200, StreamOutcome: "complete"}} {
		providers.add(row.Provider, stats{Provider: row.Provider}, row)
	}
	for _, s := range providers.list() {
		if s.Provider == "go" && (s.Streams != 2 || s.Interrupted != 1 || s.InterruptedPct == nil || *s.InterruptedPct != 50 || s.Success != 2) {
			t.Fatalf("bad stats: %+v", s)
		}
	}
}
