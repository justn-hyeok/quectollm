package main

import (
	"testing"
	"time"
)

func TestInsightsTotals(t *testing.T) {
	var s stats
	price := 0.25
	s.add(event{MS: 200, Status: 200, Cost: &price, Usage: &usage{Output: 20}})
	s.add(event{MS: 100, Status: 200, Usage: &usage{Output: 10}})
	s.add(event{MS: 150, Status: 200, Cost: &price})
	s.add(event{MS: 1200, Status: 503})
	s.finish()
	if *s.P50 != 150 || *s.P95 != 200 || *s.SuccessPct != 75 || *s.TPS != 100 || s.MissingCost != 1 || s.Cost != nil {
		t.Fatalf("wrong analytics: %+v", s)
	}
}

func TestInsightsSelection(t *testing.T) {
	p := *baseline
	p.Strategy = "measured"
	p.MinSamples = 2
	if err := p.prepare(); err != nil {
		t.Fatal(err)
	}
	k := p.effective(virtualKey{})
	targets := []Target{}
	for _, name := range []string{"failed", "untested", "flaky", "slow", "fast", "fastest"} {
		targets = append(targets, Target{Model: name, Provider: "go", Tier: 1})
	}
	j := &journal{}
	now := time.Now()
	for _, item := range targets {
		e := event{Provider: item.Provider, Model: item.Model, Tier: 1, Time: now.Format(time.RFC3339Nano), Endpoint: chat, Status: 200, MS: 100, Usage: &usage{Output: 10}}
		switch e.Model {
		case "untested":
			j.history = append(j.history, e)
			e.CacheHit = true
			j.history = append(j.history, e)
			e.CacheHit = false
			e.Time = now.Add(-2 * time.Hour).Format(time.RFC3339Nano)
			j.history = append(j.history, e)
			e.Time = now.Format(time.RFC3339Nano)
			e.Endpoint = "messages"
			j.history = append(j.history, e)
			e.Endpoint = chat
			e.Provider = "synthetic"
		case "failed":
			e.Status = 503
		case "flaky":
			j.history = append(j.history, e)
			e.Status = 429
		case "slow":
			e.MS = 200
		case "fastest":
			e.Usage.Output = 20
		}
		j.history = append(j.history, e, e)
	}
	got := p.candidates(targets, "quality", chat, j, k, estimate{}, "")
	for i, want := range []string{"fastest", "fast", "slow", "flaky", "untested", "failed"} {
		if got[i].Model != want {
			t.Fatalf("position %d got %s want %s", i, got[i].Model, want)
		}
	}
	if got[4].rank.measured != nil || targets[0].rank.measured != nil {
		t.Fatal("invalid samples or mutated catalog")
	}
	if fixed := p.candidates(targets, "go/failed", chat, j, k, estimate{}, ""); len(fixed) != 1 || fixed[0].Model != "failed" {
		t.Fatal("explicit model changed")
	}
	p.MinSamples = 101
	if p.prepare() == nil {
		t.Fatal("invalid minimum")
	}
}

func TestQuotaObservations(t *testing.T) {
	start := time.Now()
	previous := []quota{{Name: "weekly", Remaining: 70}}
	p := provider{QuotaChecked: start}
	step := func(minutes int, left float64, reset string) quotaChange {
		at := start.Add(time.Duration(minutes) * time.Minute)
		current := []quota{{Name: "weekly", Remaining: left, Reset: reset}}
		p.QuotaChanges = quotaChanges(p, previous, current, at)
		previous = current
		p.QuotaChecked = at
		return p.QuotaChanges["weekly"]
	}
	if c := step(1, 60, ""); c.Spent != 10 || !c.Since.Equal(start) {
		t.Fatal(c)
	}
	if c := step(2, 62, ""); !c.Next.IsZero() {
		t.Fatal("premature forecast")
	}
	if c := step(4, 64, ""); c.Spent != 10 || c.Recovered != 4 || !c.Next.Equal(start.Add(6*time.Minute)) {
		t.Fatal(c)
	}
	if c := step(5, 64, start.Add(time.Hour).Format(time.RFC3339)); !c.Next.IsZero() {
		t.Fatal("reported reset must win")
	}
}
