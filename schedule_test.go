package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestScheduleMidnight(t *testing.T) {
	rules := dailyRules{{"22:00", "06:00", "go"}, {"06:00", "08:00", "command"}}
	if !rules.valid() {
		t.Fatal("adjacent rules rejected")
	}
	for clock, want := range map[string]string{"21:59": "", "22:00": "go", "23:59": "go", "00:00": "go", "05:59": "go", "06:00": "command", "08:00": ""} {
		if got := rules.active(clock); got != want {
			t.Errorf("%s: %s, want %s", clock, got, want)
		}
	}
	for _, bad := range []dailyRule{
		{"21:30", "22:01", "go"}, {"05:00", "13:00", "go"}, {"23:00", "01:00", "command"},
		{"10:00", "10:00", "go"}, {"8:00", "08:30", "go"}, {"24:00", "15:30", "go"},
		{"09:00", "10:60", "go"}, {"10:00", "11:00", "unknown"},
	} {
		if append(rules, bad).valid() {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestScheduleAPI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	open := func() (*logStore, http.Handler) {
		logs, err := openLogs(path, false, false)
		if err != nil {
			t.Fatal(err)
		}
		s, err := openSchedule(logs)
		if err != nil {
			t.Fatal(err)
		}
		var current catalogStore
		current.Store(demoCatalog())
		return logs, current.routes("", remoteOptions{logs: logs, schedule: s})
	}
	const endpoint = "/admin/schedule"
	logs, h := open()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost"+endpoint, nil))
	if w.Code != 403 {
		t.Fatal("admin header required")
	}
	if !strings.Contains(logged(h, "GET", endpoint, "").Body.String(), `"rules":[]`) {
		t.Fatal("expected empty schedule")
	}
	const allDay = `{"rules":[{"start":"00:00","end":"12:00","provider":"command"},{"start":"12:00","end":"00:00","provider":"command"}]}`
	if w := logged(h, "POST", endpoint, allDay); w.Code != 200 || !strings.Contains(w.Body.String(), `"active":"command"`) {
		t.Fatal(w.Code, w.Body)
	}
	for _, data := range []string{`{}`, `{"rules":null}`, `{"rules":[{"start":"23:00","end":"02:00","provider":"bad"}]}`, `{"rules":[],"extra":1}`} {
		if logged(h, "POST", endpoint, data).Code != 400 {
			t.Fatal("bad update accepted")
		}
	}
	if err := logs.db.Close(); err != nil {
		t.Fatal(err)
	}
	logs, h = open()
	defer logs.db.Close()
	if !strings.Contains(logged(h, "GET", endpoint, "").Body.String(), `"active":"command"`) {
		t.Fatal("schedule lost")
	}
	if w := logged(h, "POST", "/demo", ""); !strings.HasPrefix(w.Header().Get("X-Quecto-Model"), "command/") {
		t.Fatal("demo ignored schedule")
	}
	if w := logged(h, "POST", endpoint, `{"rules":[]}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"active":""`) {
		t.Fatal("clear failed")
	}
	if w := logged(h, "POST", "/demo", ""); !strings.HasPrefix(w.Header().Get("X-Quecto-Model"), "synthetic/") {
		t.Fatal("schedule still applied")
	}
}

func TestScheduleRouting(t *testing.T) {
	for _, tc := range []struct{ model, provider, scope, order string }{
		{"auto", "command", "", "command"},
		{"quality", "command", "", "command"},
		{"auto", "go", "", "go openrouter synthetic"},
		{"auto", "command", "synthetic", "synthetic"},
		{"free", "command", "", "openrouter"},
		{"synthetic/syn:small:text", "command", "", "synthetic"},
	} {
		j := &journal{}
		h := engine(func() []Target { return demoCatalog().targets }, j, demoTransport{})
		body, _ := json.Marshal(map[string]string{"model": tc.model})
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(body)))
		ctx := context.WithValue(req.Context(), scheduledProvider{}, tc.provider)
		if tc.scope != "" {
			ctx = context.WithValue(ctx, keyScope{}, virtualKey{Providers: []string{tc.scope}})
		}
		h.ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx))
		var order []string
		for _, e := range j.history {
			order = append(order, e.Provider)
		}
		if strings.Join(order, " ") != tc.order {
			t.Fatalf("%+v got %v", tc, order)
		}
		if strings.Contains(j.history[0].Reason, "시간대") != (order[0] == tc.provider) {
			t.Error("unexpected reason", tc)
		}
	}
}
