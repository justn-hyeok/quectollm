package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGatewayPolicyEndToEnd(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), `"model":"small"`) || !strings.Contains(string(b), "[redacted]") || strings.Contains(string(b), "example.org") {
			t.Error("wrong target or unmasked data")
		}
		const result = `{"usage":{"prompt_tokens":8,"completion_tokens":2}}`
		if strings.Contains(string(b), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: "+result+"\n\ndata: [DONE]\n\n")
		} else {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, result)
		}
	}))
	defer up.Close()
	file := filepath.Join(t.TempDir(), "usage.db")
	logs, err := openLogs(file, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.db.Close()
	keys, _ := openKeys("")
	var current catalogStore
	current.Store(&catalog{targets: []Target{{Provider: "command", Model: "hidden", Base: up.URL}, {Provider: "go", Model: "unknown", Tier: 1, Base: up.URL}, {Provider: "go", Model: "capped", Tier: 1, Base: up.URL}, {Provider: "go", Model: "small", Tier: 1, Base: up.URL}}})
	h := current.routes("", remoteOptions{keys: keys, logs: logs})
	var issued struct{ Secret string }
	call := func(path, body string, want int) string {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, "http://localhost/"+path, strings.NewReader(body))
		if strings.HasPrefix(path, "admin/") {
			r.Header.Set("X-Quecto-Admin", "1")
		} else {
			r.Header.Set("X-Api-Key", issued.Secret)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s got %d want %d", path, w.Code, want)
		}
		return w.Body.String()
	}
	var p gatewayPolicy
	if json.Unmarshal([]byte(call("admin/policy", "", 200)), &p) != nil {
		t.Fatal("defaults")
	}
	save := func(want int) { b, _ := json.Marshal(p); call("admin/policy", string(b), want) }
	p.Groups = []modelGroup{{Name: "work", Models: []string{"command/hidden", "go/unknown", "go/capped", "go/small"}}}
	p.Rates = []priceRule{{"go/capped", 1, 2, 0}, {"go/small", 1, 2, 0}}
	p.SharedBudgets = map[string]sharedBudget{"dev": {Tokens: 1000}}
	p.Privacy = "block"
	p.Patterns = []string{"["}
	save(400)
	p.Patterns = []string{"privateword"}
	save(200)
	call("admin/keys", `{"name":"bad","shared_budget":"missing"}`, 400)
	call("admin/keys", `{"name":"bad","model_limits":{"go/capped":{"rpm":-1}}}`, 400)
	call("admin/keys", `{"name":"bad","extra_tokens":10,"daily_tokens":50}`, 400)
	if json.Unmarshal([]byte(call("admin/keys", `{"name":"test","providers":["go"],"shared_budget":"dev","model_limits":{"go/capped":{"tpm":1}},"daily_usd":1,"daily_tokens":100,"privacy":"off"}`, 201)), &issued) != nil {
		t.Fatal("issue")
	}
	models := call("v1/models", "", 200)
	if strings.Contains(models, "hidden") || !strings.Contains(models, "group/work") {
		t.Fatal("model scope")
	}
	const path = "v1/chat/completions"
	const body = `{"model":"group/work","max_tokens":5,"messages":[{"content":"a\u0040example.org"}]}`
	call(path, body, 403)
	p.Privacy = "mask"
	save(200)
	call(path, body, 200)
	call(path, strings.Replace(body, `"max_tokens"`, `"stream":true,"max_tokens"`, 1), 200)
	call(path, strings.Replace(body, ":5", ":100", 1), 429)
	var list []virtualKey
	if json.Unmarshal([]byte(call("admin/keys", "", 200)), &list) != nil || len(list) != 1 {
		t.Fatal("keys")
	}
	var usage struct {
		Day struct {
			Tokens int
			USD    float64
		}
	}
	if json.Unmarshal([]byte(call("admin/budgets/"+list[0].ID, "", 200)), &usage) != nil || usage.Day.Tokens != 20 || usage.Day.USD != 0.000024 {
		t.Fatalf("settlement %+v", usage)
	}
	slow := int64(6000)
	for range p.ErrorCount {
		logs.policy.observe(event{Provider: "go", Status: 503, FirstMS: &slow})
	}
	audit := call("admin/audit", "", 200)
	if strings.Contains(audit, "example.org") || !strings.Contains(audit, "budget_blocked") || !strings.Contains(audit, "privacy_block") || strings.Count(audit, "장애") != 1 || strings.Count(audit, "지연") != 1 {
		t.Error("audit")
	}
	reopened, err := openPolicy(logs.db)
	if err != nil || reopened.snapshot().Privacy != "mask" || len(reopened.snapshot().rules) != 1 {
		t.Fatal("saved settings")
	}
}

func TestStrategyAndReserve(t *testing.T) {
	p := *baseline
	p.ProviderPools = map[string]int64{"go": 1000}
	k := p.effective(virtualKey{ID: "client", SharePct: map[string]float64{"go": 25}, ReservePct: map[string]float64{"go": 10}})
	if k.ProviderTokens["go"] != 250 {
		t.Fatal("share")
	}
	a := Target{Provider: "go", Model: "a", Tier: 1, rates: &rates{input: 2}}
	b := Target{Provider: "synthetic", Model: "b", Tier: 1, rates: &rates{input: 1}}
	s := &policyStore{}
	for _, limit := range []*quota{nil, {Remaining: 9}, {Remaining: 80}} {
		a.rank.limit = limit
		a.quotaAt = time.Now().Add(-time.Hour)
		if _, code := s.hold(&p, k, a, estimate{1, 1}); code != 429 {
			t.Fatal("missing or stale")
		}
	}
	a.quotaAt = time.Now()
	a.rank.limit = &quota{Remaining: 10}
	if _, code := s.hold(&p, k, a, estimate{1, 1}); code != 429 {
		t.Fatal("floor")
	}
	j := &journal{}
	ms := int64(5)
	const path = "chat/completions"
	for range 3 {
		j.history = append(j.history, event{Provider: "synthetic", Model: "b", Status: 200, Tier: 1, Endpoint: path, Time: time.Now().Format(time.RFC3339Nano), FirstMS: &ms, Session: "same", KeyID: k.ID})
	}
	for _, strategy := range []string{"speed", "cost", "cache"} {
		k.Strategy = strategy
		list := p.candidates([]Target{a, b}, "auto", path, j, k, estimate{1, 1}, "same")
		if list[0].Model != "b" {
			t.Error(strategy)
		}
	}
}

func TestPlanCapacityWindows(t *testing.T) {
	w := []quota{{Name: "5시간", Remaining: 90}, {Name: "주간", Remaining: 20}, {Name: "월간", Remaining: 2}}
	if remainingShare("go", w) != .02 || remainingShare("command", w[:2]) != .1 || remainingShare("go", w[:2]) != 0 || remainingShare("synthetic", []quota{{Name: "구독", Remaining: 60}}) != .14 {
		t.Fatal("incorrect or incomplete quota windows")
	}
	c := planCapacity{Monthly: 100, Peak: 50}
	for _, tc := range []struct {
		date string
		want float64
	}{
		{"2026-12-21T10:00:00+09:00", 50}, {"2026-12-21T04:00:00Z", 100}, {"2026-12-21T06:00:00Z", 50}, {"2026-12-21T10:00:00Z", 100}, {"2026-12-20T02:00:00Z", 100},
	} {
		at, err := time.Parse(time.RFC3339, tc.date)
		if err != nil || c.at(at) != tc.want {
			t.Fatal(tc.date)
		}
	}
}

func TestGroupPlanCapacity(t *testing.T) {
	p := *baseline
	caps := map[string]planCapacity{"go/m": {Monthly: 100}, "synthetic/hf:m": {Monthly: 500}}
	p.Groups = []modelGroup{{Name: "m", Models: []string{"go/m", "synthetic/hf:m"}, Capacity: caps}}
	if err := p.prepare(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	all := []Target{
		{Provider: "go", Model: "m", Tier: 1, planShare: .2, quotaAt: now, rank: routeRank{limit: &quota{Remaining: 100}}},
		{Provider: "synthetic", Model: "hf:m", Tier: 2, planShare: .1, quotaAt: now, rank: routeRank{limit: &quota{Remaining: 43}}},
	}
	check := func(model, want string) {
		t.Helper()
		list := p.candidates(all, model, chat, nil, virtualKey{}, estimate{}, "")
		if len(list) == 0 || list[0].Provider != want {
			t.Fatal(model, want)
		}
		if want == "synthetic" && !strings.Contains(list[0].rankReason(), "50.00M") {
			t.Fatal(list[0].rankReason())
		}
	}
	check("group/m", "synthetic")
	check("auto", "go")
	check("go/m", "go")
	all[1].outage = true
	check("group/m", "go")
	all[1].outage = false
	all[1].quotaAt = now.Add(-time.Hour)
	check("group/m", "go")
	if all[1].available != 0 {
		t.Fatal("modified catalog")
	}
	for _, bad := range []planCapacity{{Monthly: -1}, {Monthly: 1, Peak: 2}, {Monthly: 0}, {Monthly: 1, Peak: -1}} {
		caps["go/m"] = bad
		if p.prepare() == nil {
			t.Fatal("accepted invalid capacity")
		}
	}
	delete(caps, "go/m")
	caps["go/other"] = planCapacity{Monthly: 10}
	if p.prepare() == nil {
		t.Fatal("accepted non-member capacity")
	}
}
