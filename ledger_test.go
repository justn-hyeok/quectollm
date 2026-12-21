package main

import (
	"math"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testLedger(t *testing.T, path string, now *time.Time) *ledger {
	t.Helper()
	store, err := openLogs(path, path == ":memory:", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.db.Close() })
	l, err := newLedger(store.db)
	if err != nil {
		t.Fatal(err)
	}
	l.now = func() time.Time { return *now }
	return l
}

func TestLedgerLimits(t *testing.T) {
	now := time.Now()
	l := testLedger(t, ":memory:", &now)
	key := virtualKey{ID: "a"}
	settle, status := l.reserve(key, "go", 10, 0.1, false)
	if status != 200 {
		t.Fatal(status)
	}
	settle(7, 0.2)
	settle(0, 0)
	for _, k := range []virtualKey{
		{ID: "a", TPM: 7}, {ID: "a", DailyTokens: 7}, {ID: "a", WeeklyTokens: 7}, {ID: "a", MonthlyTokens: 7},
		{ID: "a", DailyUSD: 0.25}, {ID: "a", WeeklyUSD: 0.25}, {ID: "a", MonthlyUSD: 0.25},
		{ID: "a", ProviderTokens: map[string]int64{"go": 7}},
	} {
		if _, status := l.reserve(k, "go", 1, 0.1, false); status != 429 {
			t.Errorf("got %d for %+v", status, k)
		}
	}
	usage, err := l.usage("a")
	if err != nil || usage["day"].(map[string]any)["usd"] != 0.2 || usage["providers"].(map[string]int64)["go"] != 7 {
		t.Fatal(usage, err)
	}
	key.DailyUSD = 0.2
	if _, status := l.reserve(key, "go", 1, 0, true); status != 429 {
		t.Fatal("free route requires opt-in after budget exhaustion")
	}
	key.DailyUSD, key.MonthlyTokens, key.Overflow = 0.1, 6, "free"
	hold, status := l.reserve(key, "go", 2, 0, true, 9)
	if status != 200 {
		t.Fatal(status)
	}
	hold(-1, -1)
	if _, status := l.reserve(key, "go", 1, 0, true, 9); status != 429 {
		t.Fatal(status)
	}
	key.TPM = 9
	if _, status := l.reserve(key, "go", 1, 0, true); status != 429 {
		t.Fatal(status)
	}
	if _, status := l.reserve(key, "go", 1, math.NaN(), false); status != 503 {
		t.Fatal(status)
	}
}

func TestLedgerBoundaries(t *testing.T) {
	now := time.Date(2027, 1, 31, 23, 59, 59, 0, time.FixedZone("KST", 9*3600))
	l := testLedger(t, ":memory:", &now)
	k := virtualKey{ID: "key", WarnPct: 80, MonthlyTokens: 100}
	var warnings []string
	l.notify = func(action, id string) { warnings = append(warnings, action) }
	settle, status := l.reserve(k, "go", 80, 0.5, false)
	if status != 200 || len(warnings) != 1 || warnings[0] != "budget_warning" {
		t.Fatal(status, warnings)
	}
	now = now.Add(time.Second)
	settle(20, 0.1)
	usage, err := l.usage(k.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"minute", "day", "week", "month"} {
		if usage[scope].(map[string]any)["tokens"] != int64(0) {
			t.Fatal(usage)
		}
	}
	if len(usage["pools"].(map[string]int64)) != 0 {
		t.Fatal(usage)
	}
	settle, status = l.reserve(k, "go", 30, 0.2, false)
	if status != 200 {
		t.Fatal(status)
	}
	l.db.Close()
	settle(0, 0)
	if len(warnings) != 2 || warnings[1] != "budget_settlement_failed" {
		t.Fatal(warnings)
	}
	if _, status = l.reserve(k, "go", 1, 0, false); status != 503 {
		t.Fatal(status)
	}
}

func TestLedgerPoolConcurrentRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	now := time.Now()
	l := testLedger(t, path, &now)
	var wg sync.WaitGroup
	var count atomic.Int64
	for i := range 20 {
		wg.Go(func() {
			_, status := l.reserve(virtualKey{ID: string(rune('a' + i))}, "go", 3, 0, false, 15)
			if status == 200 {
				count.Add(1)
			} else if status != 429 {
				t.Errorf("reserve: %d", status)
			}
		})
	}
	wg.Wait()
	if count.Load() != 5 {
		t.Fatal(count.Load())
	}
	l.db.Close()
	l = testLedger(t, path, &now)
	if _, status := l.reserve(virtualKey{ID: "other"}, "go", 1, 0, false, 15); status != 429 {
		t.Fatal(status)
	}
	settle, status := l.reserve(virtualKey{ID: "other"}, "command", 1, 0, false, 15)
	if status != 200 {
		t.Fatal(status)
	}
	settle(0, 0)
	v, err := l.usage("other")
	if err != nil || v["pools"].(map[string]int64)["go"] != 15 || v["month"].(map[string]any)["tokens"] != int64(0) {
		t.Fatal(v, err)
	}
}
