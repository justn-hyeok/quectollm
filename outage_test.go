package main

import (
	"context"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestOutageOrder(t *testing.T) {
	targets := []Target{
		{Provider: "a", Model: "same", Tier: 2, outage: true},
		{Provider: "b", Model: "same", Tier: 2},
		{Provider: "b", Model: "other", Tier: 2},
		{Provider: "a", Model: "cheap", Tier: 1, outage: true},
		{Provider: "a", Model: "free1", outage: true},
		{Provider: "b", Model: "free2"},
	}
	for mode, want := range map[string][]string{
		"auto":    {"b/free2", "a/free1", "a/cheap", "b/same", "b/other", "a/same"},
		"quality": {"b/same", "b/other", "a/same", "a/cheap"},
		"free":    {"b/free2", "a/free1"},
		"same":    {"a/same", "b/same"},
		"a/same":  {"a/same"},
	} {
		var got []string
		for _, target := range routeCandidates(targets, mode, chat, nil) {
			got = append(got, target.Provider+"/"+target.Model)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", mode, got, want)
		}
	}
}

func TestOutageScheduleAndFallback(t *testing.T) {
	targets := []Target{
		{Provider: "command", Model: "first", Tier: 2, Base: "https://command.invalid", outage: true},
		{Provider: "go", Model: "second", Tier: 2, Base: "https://go.invalid"},
	}
	j := &journal{}
	h := engine(func() []Target { return targets }, j, demoTransport{})
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"quality"}`))
	ctx := context.WithValue(r.Context(), scheduledProvider{}, "command")
	h.ServeHTTP(httptest.NewRecorder(), r.WithContext(ctx))
	history := j.recentEvents()
	if len(history) != 2 || history[0].Provider != "go" || history[1].Provider != "command" ||
		!strings.Contains(history[1].Reason, "HTTP 503 이후 전환") || !strings.Contains(history[1].Reason, "공식 장애") {
		t.Fatal("outage promoted or fallback reason lost")
	}
}

func TestOfficialStatus(t *testing.T) {
	const monitor = `{"type":"status_page_resource","attributes":{"status_page_section_id":295315,"status":"downtime"}}`
	for _, tc := range []struct{ id, data, want string }{
		{"go", `{"stale":true,"components":[{"service":"go","status":"outage"}]}`, "unknown"},
		{"go", `{"components":[{"service":"console","status":"outage"},{"service":"go","status":"operational"}]}`, "operational"},
		{"command", `[{"slug":"command-code","status":"down"}]`, "outage"},
		{"command", `<html>down</html>`, "unknown"},
		{"openrouter", `{"components":[{"components":[{"name":"Chat (/api/v1/chat/completions)","status":"major_outage"}]}]}`, "outage"},
		{"openrouter", `{"maintenances":[{"status":"major_outage"}]}`, "unknown"},
		{"synthetic", `{"included":[` + monitor + `], "history":[]}`, "outage"},
		{"synthetic", `{"included":[` + monitor + "," + strings.Replace(monitor, "downtime", "operational", 1) + "]}", "degraded"},
	} {
		if got := parseServiceStatus(tc.id, []byte(tc.data)); got != tc.want {
			t.Errorf("%s got %s want %s", tc.id, got, tc.want)
		}
	}
}

func TestStatusRecoveryOnReusedModels(t *testing.T) {
	models := []Target{{Provider: "go", Tier: 2}}
	for _, state := range []string{"outage", "operational", "outage", "unknown"} {
		c := catalog{providers: []provider{{ID: "go", Models: models, ServiceStatus: state}}}
		c.prepare()
		if c.targets[0].outage != (state == "outage") {
			t.Fatal(state)
		}
	}
}
