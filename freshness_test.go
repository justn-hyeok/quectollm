package main

import (
	"fmt"
	"testing"
	"time"
)

func TestServiceFreshness(t *testing.T) {
	now := time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC)
	goReport := func(age time.Duration, stale bool) string {
		return fmt.Sprintf(`{"updatedAt":%d,"stale":%t,"components":[{"service":"go","status":"outage"}]}`, now.Add(-age).UnixMilli(), stale)
	}
	const chatPage = `{"components":[{"components":[{"name":"Chat (/api/v1/chat/completions)","status":"operational"}]}]}`
	for _, tc := range []struct {
		id, data, age, want string
		stale               bool
	}{
		{"command", "status: up\nlastUpdated: 2026-11-01T01:33:42.832Z\n", "", "unknown", true},
		{"command", "status: down\nlastUpdated: 2026-12-21T01:55:00Z\n", "", "outage", false},
		{"command", "status: up", "", "unknown", false},
		{"go", goReport(3*time.Minute, false), "", "outage", false},
		{"go", goReport(6*time.Minute, false), "", "unknown", true},
		{"go", goReport(-2*time.Minute, false), "", "unknown", true},
		{"go", goReport(0, true), "", "unknown", true},
		{"openrouter", chatPage, "301", "unknown", true},
		{"openrouter", chatPage, "300", "operational", false},
		{"openrouter", chatPage, "", "operational", false},
		{"openrouter", chatPage, "-1", "unknown", false},
	} {
		status, checked, stale := observedStatus(tc.id, []byte(tc.data), tc.age, now, 5*time.Minute)
		if status != tc.want || stale != tc.stale || (stale || status != "unknown") && checked.IsZero() {
			t.Errorf("%s data=%q age=%q got status=%s checked=%v stale=%v", tc.id, tc.data, tc.age, status, checked, stale)
		}
	}
	status, checked, stale := observedStatus("go", []byte(goReport(6*time.Minute, false)), "", now, 7*time.Minute)
	if status != "outage" || stale || !checked.Equal(now.Add(-6*time.Minute)) {
		t.Fatal("custom freshness window ignored")
	}
}

func TestServiceTransitions(t *testing.T) {
	up := provider{ServiceStatus: "operational"}
	down := provider{ServiceStatus: "outage"}
	stale := provider{ServiceStatus: "unknown", ServiceStale: true}
	unknown := provider{ServiceStatus: "unknown"}
	for _, tc := range []struct {
		old, next provider
		want      string
	}{
		{provider{}, up, ""}, {up, down, "공식 장애"}, {down, down, ""}, {down, up, "공식 장애 복구"},
		{up, stale, "공식 상태 정보 만료"}, {stale, stale, ""}, {stale, unknown, "공식 상태 확인 실패"},
		{unknown, up, "공식 상태 확인 재개"}, {down, provider{}, ""},
	} {
		if got := serviceTransition(tc.old, tc.next); got != tc.want {
			t.Errorf("got %q want %q", got, tc.want)
		}
	}
}
