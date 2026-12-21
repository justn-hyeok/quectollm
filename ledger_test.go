package main

import (
	"database/sql"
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
	settle, status := l.reserve(key, "go", 10, 0.1, false, ledgerLimits{})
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
		if _, status := l.reserve(k, "go", 1, 0.1, false, ledgerLimits{}); status != 429 {
			t.Errorf("got %d for %+v", status, k)
		}
	}
	usage, err := l.usage("a")
	if err != nil || usage["day"].(map[string]any)["usd"] != 0.2 || usage["providers"].(map[string]int64)["go"] != 7 {
		t.Fatal(usage, err)
	}
	key.DailyUSD = 0.2
	if _, status := l.reserve(key, "go", 1, 0, true, ledgerLimits{}); status != 429 {
		t.Fatal("free route requires opt-in after budget exhaustion")
	}
	key.DailyUSD, key.MonthlyTokens, key.Overflow = 0.1, 6, "free"
	hold, status := l.reserve(key, "go", 2, 0, true, ledgerLimits{pool: 9})
	if status != 200 {
		t.Fatal(status)
	}
	hold(-1, -1)
	if _, status := l.reserve(key, "go", 1, 0, true, ledgerLimits{pool: 9}); status != 429 {
		t.Fatal(status)
	}
	key.TPM = 9
	if _, status := l.reserve(key, "go", 1, 0, true, ledgerLimits{}); status != 429 {
		t.Fatal(status)
	}
	if _, status := l.reserve(key, "go", 1, math.NaN(), false, ledgerLimits{}); status != 503 {
		t.Fatal(status)
	}
}

func TestLedgerBoundaries(t *testing.T) {
	now := time.Date(2027, 1, 31, 23, 59, 59, 0, time.FixedZone("KST", 9*3600))
	l := testLedger(t, ":memory:", &now)
	k := virtualKey{ID: "key", WarnPct: 80, MonthlyTokens: 100}
	var warnings []string
	l.notify = func(action, id string) { warnings = append(warnings, action) }
	settle, status := l.reserve(k, "go", 80, 0.5, false, ledgerLimits{})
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
	settle, status = l.reserve(k, "go", 30, 0.2, false, ledgerLimits{})
	if status != 200 {
		t.Fatal(status)
	}
	l.db.Close()
	settle(0, 0)
	if len(warnings) != 2 || warnings[1] != "budget_settlement_failed" {
		t.Fatal(warnings)
	}
	if _, status = l.reserve(k, "go", 1, 0, false, ledgerLimits{}); status != 503 {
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
			_, status := l.reserve(virtualKey{ID: string(rune('a' + i))}, "go", 3, 0, false, ledgerLimits{pool: 15})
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
	if _, status := l.reserve(virtualKey{ID: "other"}, "go", 1, 0, false, ledgerLimits{pool: 15}); status != 429 {
		t.Fatal(status)
	}
	settle, status := l.reserve(virtualKey{ID: "other"}, "command", 1, 0, false, ledgerLimits{pool: 15})
	if status != 200 {
		t.Fatal(status)
	}
	settle(0, 0)
	v, err := l.usage("other")
	if err != nil || v["pools"].(map[string]int64)["go"] != 15 || v["month"].(map[string]any)["tokens"] != int64(0) {
		t.Fatal(v, err)
	}
}

func TestModelAndSharedLimits(t *testing.T) {
	now := time.Date(2027, 4, 1, 12, 0, 0, 0, time.UTC)
	l := testLedger(t, ":memory:", &now)
	k := virtualKey{ID: "a", SharedBudget: "team", ModelLimits: map[string]modelLimit{"go/x": {RPM: 2, TPM: 10, MonthlyTokens: 11}}}
	other := virtualKey{ID: "b", SharedBudget: "team", Overflow: "free"}
	hold := func(key virtualKey, path string, tokens int64, cost float64, want int) func(int64, float64) {
		t.Helper()
		settle, status := l.reserve(key, "go", tokens, cost, false, ledgerLimits{model: path, budget: sharedBudget{Tokens: 15, USD: 1}})
		if status != want {
			t.Fatalf("%s %s status %d want %d", key.ID, path, status, want)
		}
		return settle
	}
	first := hold(k, "go/x", 9, .8, 200)
	hold(k, "go/x", 2, 0, 429)
	hold(other, "go/x", 1, .3, 429)
	first(6, .6)
	hold(k, "go/x", 1, .1, 200)(0, 0)
	hold(k, "go/x", 1, 0, 429)
	hold(k, "go/y", 1, .1, 200)
	hold(other, "go/x", 9, .3, 429)
	hold(other, "go/x", 3, .3, 200)
	hold(other, "go/y", 1, .01, 429)
	v, err := l.usage("a")
	if err != nil || v["models"].(map[string]modelLimit)["go/x"] != (modelLimit{2, 6, 6}) || v["shared"].(map[string]sharedBudget)["team"] != (sharedBudget{10, 1}) {
		t.Fatal(v, err)
	}
	now = now.Add(time.Minute)
	k.SharedBudget = ""
	hold(k, "go/x", 6, 0, 429)
	hold(k, "go/x", 5, 0, 200)
	now = now.AddDate(0, 1, 0)
	hold(other, "go/x", 15, 1, 200)
}
func TestTemporaryExtraTokens(t *testing.T) {
	now := time.Date(2027, 4, 1, 12, 0, 0, 0, time.UTC)
	l := testLedger(t, ":memory:", &now)
	k := virtualKey{ID: "a", DailyTokens: 5, MonthlyTokens: 5, ExtraTokens: 4, ExtraUntil: now.Add(time.Minute).Format(time.RFC3339)}
	hold, status := l.reserve(k, "go", 9, 0, false, ledgerLimits{model: "go/x"})
	if status != 200 {
		t.Fatal(status)
	}
	hold(6, 0)
	now = now.Add(time.Minute)
	if _, status = l.reserve(k, "go", 1, 0, false, ledgerLimits{model: "go/x"}); status != 429 {
		t.Fatal(status)
	}
}
func TestMissingSharedPolicy(t *testing.T) {
	p := *baseline
	s := &policyStore{}
	key := virtualKey{ID: "x", SharedBudget: "a"}
	target := Target{Provider: "go", Tier: 1}
	if _, status := s.hold(&p, key, target, estimate{1, 1}); status != 429 {
		t.Fatal(status)
	}
	p.SharedBudgets = map[string]sharedBudget{"a": {USD: 1}}
	if err := p.prepare(); err != nil {
		t.Fatal(err)
	}
	if _, status := s.hold(&p, key, target, estimate{1, 1}); status != 429 {
		t.Fatal(status)
	}
	p.SharedBudgets["a"] = sharedBudget{}
	if p.prepare() == nil {
		t.Fatal("empty budget")
	}
}

func TestLedgerGroupIsolation(t *testing.T) {
	now := time.Now()
	l := testLedger(t, ":memory:", &now)
	k := virtualKey{ID: "a", DailyTokens: 7}
	change := func(n int64) *ledgerWrite {
		return &ledgerWrite{run: func(tx *sql.Tx) error {
			_, err := l.update(tx, k, "go", periodStarts(now), n, 0, false, ledgerLimits{model: "go/test"}, true)
			return err
		}}
	}
	bad := &ledgerWrite{run: func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO events VALUES(NULL,'','','','','')")
		return err
	}}
	batch := []*ledgerWrite{change(4), change(5), bad, change(3)}
	if err := l.commit(batch); err != nil {
		t.Fatal(err)
	}
	if batch[0].err != nil || batch[1].err != errBudgetExceeded || batch[2].err == nil || batch[3].err != nil {
		t.Fatal("group result mismatch")
	}
	usage, err := l.usage(k.ID)
	if err != nil || usage["models"].(map[string]modelLimit)["go/test"] != (modelLimit{RPM: 2, TPM: 7, MonthlyTokens: 7}) {
		t.Fatal("rejected charge leaked", usage, err)
	}
	rollback := &ledgerWrite{run: func(tx *sql.Tx) error {
		_, err := tx.Exec("ROLLBACK")
		return err
	}}
	k.DailyTokens = 0
	if err := l.commit([]*ledgerWrite{change(4), rollback}); err == nil {
		t.Fatal("failed transaction acknowledged")
	}
	usage, err = l.usage(k.ID)
	if err != nil || usage["day"].(map[string]any)["tokens"] != int64(7) {
		t.Fatal("transaction rollback failed", usage, err)
	}
}

func TestLedgerConcurrentEvents(t *testing.T) {
	s, err := openLogs(filepath.Join(t.TempDir(), "usage.sqlite"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	l := s.policy.ledger
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			k := virtualKey{ID: string(rune('a' + i)), MonthlyTokens: 5}
			n := int64(5 + i%2)
			settle, status := l.reserve(k, "go", n, 0, false, ledgerLimits{model: "go/one"})
			if n == 6 {
				if status != 429 {
					t.Errorf("limit: %d", status)
				}
				return
			}
			if status != 200 {
				t.Errorf("reserve: %d", status)
				return
			}
			settle(2, 0)
			if err := s.insert(event{Time: time.Now().Format(time.RFC3339Nano), RequestID: k.ID, KeyID: k.ID, Status: 200}, nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	usage, err := l.usage("a")
	if err != nil || usage["pools"].(map[string]int64)["go"] != 24 {
		t.Fatal("wrong pool total", usage, err)
	}
	var count int
	if err := s.db.QueryRow("SELECT count(*) FROM events").Scan(&count); err != nil || count != 12 {
		t.Fatal(count, err)
	}
}
