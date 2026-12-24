package main

import (
	"slices"
	"testing"
)

func TestParseQuota(t *testing.T) {
	for _, tc := range []struct {
		id, body string
		want     []quota
	}{
		{"go", `{"usage":{"rolling":{"percent":25,"status":"ok","resetsAt":"2026-12-20T12:00:00+09:00"},"weekly":{"percent":100,"status":"rate-limited"},"monthly":{"percent":0}}}`, []quota{{"5시간", 75, "2026-12-20T03:00:00Z"}, {"주간", 0, ""}, {"월간", 100, ""}}},
		{"synthetic", `{"subscription":{"requests":1,"limit":8,"renewsAt":"2026-12-21T00:00:00Z"}}`, []quota{{"구독", 87.5, "2026-12-21T00:00:00Z"}}},
		{"command", `{"windowLimits":{"limited":false,"reason":null,"fiveHour":{"used":1,"cap":4},"weekly":{"used":2,"cap":10,"resetAt":1704067200000}}}`, []quota{{"5시간", 75, ""}, {"주간", 80, "2024-01-01T00:00:00Z"}}},
		{"command", `{"windowLimits":{"fiveHour":{"used":1.5,"cap":3,"resetAt":1704067200000},"weekly":{"used":8,"cap":5}}}`, []quota{{"5시간", 50, "2024-01-01T00:00:00Z"}, {"주간", 0, ""}}},
		{"go", `{"usage":{"rolling":{},"weekly":{"percent":101},"monthly":{"percent":-1}}}`, nil},
		{"synthetic", `{"subscription":{"limit":20}}`, nil},
		{"synthetic", `{"subscription":{"requests":0,"limit":8},"planWeeklyLimit":{"percentRemaining":12.5,"nextRegenPercent":2,"nextRegenAt":"2026-12-21T00:00:00Z"}}`, []quota{{"구독", 12.5, ""}}},
		{"synthetic", `{"subscription":{"requests":0,"limit":8},"planWeeklyLimit":{"percentRemaining":0}}`, []quota{{"구독", 0, ""}}},
		{"synthetic", `{"subscription":{"requests":0,"limit":8},"planWeeklyLimit":{}}`, nil},
		{"command", `{"windowLimits":{"fiveHour":{"used":0,"cap":0},"weekly":{"cap":5}}}`, nil},
		{"go", `{"usage":`, nil},
		{"unknown", `{}`, nil},
	} {
		if got := parseQuota(tc.id, []byte(tc.body)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.id, got, tc.want)
		}
	}
}
