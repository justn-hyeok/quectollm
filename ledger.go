package main

import (
	"database/sql"
	"errors"
	"math"
	"strings"
	"sync"
	"time"
)

// The empty owner is the shared monthly pool. Holds survive crashes and log expiry.
type ledger struct {
	db      *sql.DB
	mu      sync.Mutex
	purgeAt time.Time
	notify  func(action, id string)
	now     func() time.Time
}

func newLedger(db *sql.DB) (*ledger, error) {
	if db == nil {
		return nil, errors.New("missing budget database")
	}
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS budget_usage (
 owner TEXT NOT NULL, scope TEXT NOT NULL, start INTEGER NOT NULL,
 tokens INTEGER NOT NULL CHECK(tokens>=0), nanos INTEGER NOT NULL CHECK(nanos>=0),
 PRIMARY KEY(owner,scope,start)) STRICT, WITHOUT ROWID`)
	if err != nil {
		return nil, err
	}
	return &ledger{db: db, now: time.Now}, nil
}

type periods struct{ minute, day, week, month int64 }

func periodStarts(t time.Time) periods {
	y, m, d := t.Date()
	day := time.Date(y, m, d, 0, 0, 0, 0, t.Location())
	return periods{
		minute: t.Truncate(time.Minute).Unix(), day: day.Unix(),
		week:  day.AddDate(0, 0, -((int(t.Weekday()) + 6) % 7)).Unix(),
		month: time.Date(y, m, 1, 0, 0, 0, 0, t.Location()).Unix(),
	}
}

// Store nanodollars so releasing a hold never leaves a floating point remainder.
func nanoUSD(v float64) int64 {
	if v == 0 {
		return 0
	}
	if !(v > 0 && v*1e9 < math.MaxInt64) {
		return -1
	}
	return max(1, int64(math.Round(v*1e9)))
}

func (l *ledger) reserve(k virtualKey, provider string, tokens int64, usd float64, free bool, pool ...int64) (func(int64, float64), int) {
	if l == nil || k.ID == "" || provider == "" || tokens < 0 || nanoUSD(usd) < 0 || len(pool) > 1 {
		return nil, 503
	}
	var shared int64
	if len(pool) == 1 {
		shared = pool[0]
	}
	if free {
		usd = 0
	}
	p := periodStarts(l.now())
	hold := nanoUSD(usd)
	apply := func(dt, dn int64, reserving bool) int {
		warn, status := l.apply(k, provider, p, dt, dn, free, shared, reserving)
		if l.notify != nil {
			if status != 200 && !reserving {
				l.notify("budget_settlement_failed", k.ID)
			}
			if warn {
				l.notify("budget_warning", k.ID)
			}
		}
		return status
	}
	if status := apply(tokens, hold, true); status != 200 {
		return nil, status
	}
	var once sync.Once
	return func(actual int64, cost float64) {
		once.Do(func() {
			if actual < 0 {
				actual = tokens
			}
			if free {
				cost = 0
			}
			paid := nanoUSD(cost)
			if paid < 0 {
				paid = hold
			}
			if actual != tokens || paid != hold {
				apply(actual-tokens, paid-hold, false)
			}
		})
	}, 200
}

func (l *ledger) apply(k virtualKey, provider string, p periods, dt, dn int64, free bool, shared int64, reserving bool) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	tx, err := l.db.Begin()
	if err != nil {
		return false, 503
	}
	defer tx.Rollback()
	now := l.now()
	purge := !now.Before(l.purgeAt)
	if purge {
		if _, err = tx.Exec("DELETE FROM budget_usage WHERE start < ? OR (scope='minute' AND start < ?)", now.AddDate(0, 0, -35).Unix(), now.Add(-24*time.Hour).Unix()); err != nil {
			return false, 503
		}
	}

	// A settlement applies to the original windows, even if a stream crosses midnight.
	rows, err := tx.Query(`INSERT INTO budget_usage (owner,scope,start,tokens,nanos) VALUES
 (?1,'minute',?2,max(0,?6),max(0,?7)),
 (?1,'day',?3,max(0,?6),max(0,?7)),
 (?1,'week',?4,max(0,?6),max(0,?7)),
 (?1,'month',?5,max(0,?6),max(0,?7)),
 (?1,?8,?5,max(0,?6),0),
 ('',?8,?5,max(0,?6),0)
 ON CONFLICT(owner,scope,start) DO UPDATE SET
 tokens=tokens+?6,nanos=nanos+CASE WHEN scope=?8 THEN 0 ELSE ?7 END
 RETURNING owner,scope,tokens,nanos`, k.ID, p.minute, p.day, p.week, p.month, dt, dn, "provider:"+provider)
	if err != nil {
		return false, 503
	}
	defer rows.Close()
	warn := false
	for rows.Next() {
		var owner, scope string
		var t, n, limit int64
		var dollars float64
		if rows.Scan(&owner, &scope, &t, &n) != nil {
			return false, 503
		}
		switch scope {
		case "minute":
			limit = k.TPM
		case "day":
			limit, dollars = k.DailyTokens, k.DailyUSD
		case "week":
			limit, dollars = k.WeeklyTokens, k.WeeklyUSD
		case "month":
			limit, dollars = k.MonthlyTokens, k.MonthlyUSD
		default:
			limit = k.ProviderTokens[provider]
			if owner == "" {
				limit = shared
			}
		}
		if scope == "day" || scope == "week" || scope == "month" {
			if free && k.Overflow == "free" {
				limit = 0
				dollars = 0
			}
		}
		capUSD := nanoUSD(dollars)
		if limit < 0 || capUSD < 0 {
			return false, 503
		}
		if reserving && ((limit > 0 && t > limit) || (capUSD > 0 && (n > capUSD || (free && n == capUSD)))) {
			return false, 429
		}
		crossed := func(total, delta, cap int64) bool {
			threshold := float64(cap) * float64(k.WarnPct) / 100
			return cap > 0 && float64(total-delta) < threshold && float64(total) >= threshold
		}
		if k.WarnPct > 0 && (crossed(t, dt, limit) || crossed(n, dn, capUSD)) {
			warn = true
		}
	}
	if rows.Err() != nil || tx.Commit() != nil {
		return false, 503
	}
	if purge {
		l.purgeAt = now.Add(time.Hour)
	}
	return warn, 200
}

func (l *ledger) usage(id string) (map[string]any, error) {
	if l == nil || id == "" {
		return nil, errors.New("missing key budget")
	}
	p := periodStarts(l.now())
	rows, err := l.db.Query(`SELECT owner,scope,tokens,nanos FROM budget_usage WHERE owner IN (?, '') AND
 ((scope='minute' AND start=?) OR (scope='day' AND start=?) OR (scope='week' AND start=?) OR ((scope='month' OR scope LIKE 'provider:%') AND start=?))`, id, p.minute, p.day, p.week, p.month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	providers, pools := map[string]int64{}, map[string]int64{}
	out := map[string]any{"providers": providers, "pools": pools}
	for _, scope := range []string{"minute", "day", "week", "month"} {
		out[scope] = map[string]any{"tokens": int64(0), "usd": float64(0)}
	}
	for rows.Next() {
		var owner, scope string
		var tokens, nanos int64
		if err = rows.Scan(&owner, &scope, &tokens, &nanos); err != nil {
			return nil, err
		}
		if provider, ok := strings.CutPrefix(scope, "provider:"); ok {
			if owner == "" {
				pools[provider] = tokens
			} else {
				providers[provider] = tokens
			}
		} else {
			out[scope] = map[string]any{"tokens": tokens, "usd": float64(nanos) / 1e9}
		}
	}
	return out, rows.Err()
}
