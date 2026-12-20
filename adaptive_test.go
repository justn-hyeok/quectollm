package main

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAdaptiveLimits(t *testing.T) {
	now := time.Now()
	soon := now.Add(time.Hour).Format(time.RFC3339)
	later := now.Add(2 * time.Hour).Format(time.RFC3339)
	for _, tc := range []struct{ reset, tied, want string }{
		{soon, soon, "b"}, {soon, later, "a"}, {later, soon, "a"}, {soon, "", "a"}, {"", soon, "a"},
		{now.Format(time.RFC3339), now.Format(time.RFC3339), "a"},
	} {
		c := catalog{
			quotas: map[string][]quota{
				"a": {{Remaining: 63, Reset: later}},
				"b": {{Remaining: 95, Reset: soon}, {Remaining: 60, Reset: tc.reset}, {Remaining: 60, Reset: tc.tied}},
			},
			providers: []provider{
				{ID: "b", Models: []Target{{Provider: "b", Tier: 2}, {Provider: "b", Tier: 0}}},
				{ID: "a", Models: []Target{{Provider: "a", Tier: 2}}},
				{ID: "unknown", Models: []Target{{Provider: "unknown", Tier: 2}}},
			},
		}
		c.prepare()
		ranked := routeCandidates(c.targets, "auto", chat, nil)
		if ranked[0].rank.summary() != "" || ranked[1].Provider != tc.want || ranked[3].Provider != "unknown" || c.targets[1].Provider != "a" {
			t.Fatalf("unexpected rank or catalog mutation for %+v", tc)
		}
		if tc.want == "b" && ranked[1].rank.summary() != "잔여 60% · 1시간 내 갱신" {
			t.Fatal(ranked[1].rank.summary())
		}
	}
}

func TestAdaptiveSignals(t *testing.T) {
	now := time.Now()
	sample := func(ms, input, cached int64) event {
		return event{Provider: "b", Tier: 2, Endpoint: chat, Time: now.Format(time.RFC3339Nano), Status: 200, FirstMS: &ms, Usage: &usage{CacheKnown: true, Input: input, Cached: cached}}
	}
	targets := []Target{
		{Provider: "a", Tier: 2, rank: routeRank{limit: &quota{Remaining: 62}}},
		{Provider: "b", Tier: 2, rank: routeRank{limit: &quota{Remaining: 60}}},
	}
	fast := sample(200, 10, 5)
	slow := sample(5000, 10, 5)
	neutral := sample(1000, 10, 0)
	hot := sample(1000, 80, 80)
	old, bad, other, tier, future, missing := fast, fast, fast, fast, fast, fast
	old.Time = now.Add(-61 * time.Minute).Format(time.RFC3339Nano)
	future.Time = now.Add(time.Minute).Format(time.RFC3339Nano)
	bad.Status = 503
	other.Endpoint = "messages"
	tier.Tier = 1
	missing.Usage = &usage{Input: 10, Cached: 10}
	missing.FirstMS = nil
	for _, tc := range []struct {
		events []event
		want   string
		score  float64
	}{
		{[]event{fast, fast, old, bad, other, tier, future, missing}, "a", 60},
		{[]event{fast, slow, fast}, "b", 64},
		{[]event{slow, slow, slow}, "a", 55},
		{[]event{hot, neutral, neutral}, "b", 63},
		{[]event{neutral, neutral, neutral}, "a", 55},
		{[]event{fast, fast, slow, slow}, "a", 55},
	} {
		ranked := routeCandidates(targets, "auto", chat, &journal{history: tc.events})
		b := ranked[0]
		if b.Provider != "b" {
			b = ranked[1]
		}
		if ranked[0].Provider != tc.want || b.rank.score() != tc.score {
			t.Errorf("want %s, b score %v, got %s %v %s", tc.want, tc.score, ranked[0].Provider, b.rank.score(), b.rank.summary())
		}
	}
	unknown := []Target{{Provider: "a", Tier: 2}, {Provider: "b", Tier: 2}, {Provider: "c", Tier: 2, rank: routeRank{limit: &quota{Remaining: 1}}}}
	ranked := routeCandidates(unknown, "auto", chat, &journal{history: []event{fast, fast, fast}})
	if ranked[0].Provider != "c" || ranked[1].Provider != "b" || !strings.Contains(ranked[1].rankReason(), "잔여량 미확인 · 첫 응답 200ms") {
		t.Fatal("unknown quota ordering")
	}
	if targets[1].rank.summary() != "잔여 60%" {
		t.Fatal("changed original targets")
	}
}

func TestAdaptiveEngine(t *testing.T) {
	c := demoCatalog()
	for _, tc := range []struct{ model, preferred, scope, want, reason string }{
		{"auto", "", "", "openrouter", "우선순위"},
		{"quality", "", "", "go", "잔여 61%"},
		{"quality", "command", "", "command", "시간대 우선"},
		{"quality", "go", "synthetic", "synthetic", "잔여 54%"},
		{"free", "command", "", "openrouter", "우선순위"},
		{"command/moonshotai/Kimi-K3.1-Pro", "go", "", "command", "지정 모델"},
	} {
		j := &journal{}
		h := engine(func() []Target { return c.targets }, j, demoTransport{})
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+tc.model+`"}`))
		ctx := context.WithValue(r.Context(), scheduledProvider{}, tc.preferred)
		if tc.scope != "" {
			ctx = context.WithValue(ctx, keyScope{}, virtualKey{Providers: []string{tc.scope}})
		}
		h.ServeHTTP(httptest.NewRecorder(), r.WithContext(ctx))
		history := j.recentEvents()
		if len(history) == 0 || history[0].Provider != tc.want || !strings.Contains(history[0].Reason, tc.reason) {
			t.Fatalf("unexpected first attempt for %+v", tc)
		}
		if tc.model == "quality" && history[0].Tier != 2 {
			t.Fatal("tier missing from history")
		}
		if len(history) > 1 && !strings.HasPrefix(history[1].Reason, "HTTP ") {
			t.Fatal("fallback reason lost")
		}
	}
}
