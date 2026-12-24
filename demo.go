package main

import (
	"io"
	"net/http"
	"strings"
	"time"
)

func demoCatalog() *catalog {
	c := newCatalog()
	c.demo = true
	now := time.Now()
	window := func(name string, left float64, hours int) quota {
		return quota{name, left, now.Add(time.Duration(hours) * time.Hour).Format(time.RFC3339)}
	}
	c.quotas["go"] = []quota{window("5시간", 83, 2), window("주간", 72, 42), window("월간", 61, 260)}
	c.quotas["command"] = []quota{window("5시간", 8, 1), window("주간", 45, 60)}
	c.quotas["synthetic"] = []quota{window("구독", 54, 3)}
	for i := range c.providers {
		p := &c.providers[i]
		if p.ID == "devin" {
			continue
		}
		p.Note = "모의 구독"
		t := Target{Provider: p.ID, Model: "deepseek-v4.1-flash", Tier: 2, Base: "https://" + p.ID + ".invalid/v1", Endpoints: []string{chat}}
		switch p.ID {
		case "openrouter":
			p.Note = "모의 무료 모델"
			t.Model, t.Tier = "openrouter/free", 0
		case "command":
			t.Model = "moonshotai/Kimi-K3.1-Pro"
		case "synthetic":
			t.Model = "syn:small:text"
		}
		p.Models = []Target{t}
	}
	c.prepare()
	return c
}

type demoTransport struct{}

func (demoTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r.Body.Close()
	status := http.StatusOK
	body := `{"choices":[{"message":{"role":"assistant","content":"연결됨"}}],"usage":{"prompt_tokens":1280,"completion_tokens":216,"prompt_tokens_details":{"cached_tokens":768}}}`
	switch r.URL.Hostname() {
	case "openrouter.invalid":
		status, body = 429, ""
	case "go.invalid":
		status, body = 503, ""
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func replay(w http.ResponseWriter, r *http.Request, j *journal, targets []Target) {
	// Each run starts with fresh cooldowns and can only use the in-memory transport.
	h := engine(func() []Target { return targets }, j, demoTransport{})
	req, _ := http.NewRequestWithContext(r.Context(), "POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"연결 시험"}]}`))
	h.ServeHTTP(w, req)
}
