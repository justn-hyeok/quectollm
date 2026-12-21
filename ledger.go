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
	upsert  *sql.Stmt
	mu      sync.Mutex
	queueMu sync.Mutex
	pending *writeGroup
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
	upsert, err := db.Prepare(`WITH windows(owner,scope,start) AS (VALUES
 (?1,'minute',?2), (?1,'day',?3), (?1,'week',?4), (?1,'month',?5),
 (?1,?8,?5), ('',?8,?5),
 (?1,?9,?2), (?1,?10,?2), (?1,?11,?5), ('',?12,?5))
 INSERT INTO budget_usage (owner,scope,start,tokens,nanos)
 SELECT owner,scope,start,CASE WHEN scope=?9 THEN 1 ELSE max(0,?6) END,
 CASE WHEN scope IN (?8,?9,?10,?11) THEN 0 ELSE max(0,?7) END
 FROM windows WHERE scope!='shared:' AND (scope!=?9 OR ?13)
 ON CONFLICT(owner,scope,start) DO UPDATE SET
 tokens=tokens+CASE WHEN scope=?9 THEN 1 ELSE ?6 END,
 nanos=nanos+CASE WHEN scope IN (?8,?9,?10,?11) THEN 0 ELSE ?7 END
 RETURNING owner,scope,tokens,nanos`)
	if err != nil {
		return nil, err
	}
	return &ledger{db: db, upsert: upsert, now: time.Now}, nil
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

type ledgerLimits struct {
	model  string
	pool   int64
	budget sharedBudget
}

func (l *ledger) reserve(k virtualKey, provider string, tokens int64, usd float64, free bool, route ledgerLimits) (func(int64, float64), int) {
	if l == nil || k.ID == "" || provider == "" || tokens < 0 || nanoUSD(usd) < 0 {
		return nil, 503
	}
	if free {
		usd = 0
	}
	now := l.now()
	if k.ExtraTokens > 0 {
		until, _ := time.Parse(time.RFC3339, k.ExtraUntil)
		if now.Before(until) {
			for _, limit := range []*int64{&k.DailyTokens, &k.WeeklyTokens, &k.MonthlyTokens} {
				if *limit > 0 {
					*limit += min(k.ExtraTokens, math.MaxInt64-*limit)
				}
			}
		}
	}
	p := periodStarts(now)
	hold := nanoUSD(usd)
	apply := func(dt, dn int64, reserving bool) int {
		warn, status := l.apply(k, provider, p, dt, dn, free, route, reserving)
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

type ledgerWrite struct {
	run func(*sql.Tx) error
	err error
}
type writeGroup struct {
	items []*ledgerWrite
	done  chan struct{}
	err   error
}

// The first waiter collects arrivals during the previous commit. All callers
// wait for their own transaction before forwarding or reporting success.
func (l *ledger) write(run func(*sql.Tx) error) error {
	w := &ledgerWrite{run: run}
	l.queueMu.Lock()
	leader := l.pending == nil
	if leader {
		l.pending = &writeGroup{done: make(chan struct{})}
	}
	batch := l.pending
	batch.items = append(batch.items, w)
	l.queueMu.Unlock()
	if leader {
		l.mu.Lock()
		l.queueMu.Lock()
		l.pending = nil
		l.queueMu.Unlock()
		batch.err = l.commit(batch.items)
		l.mu.Unlock()
		close(batch.done)
	} else {
		<-batch.done
	}
	if batch.err != nil {
		return batch.err
	}
	return w.err
}

func (l *ledger) commit(items []*ledgerWrite) error {
	tx, err := l.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := l.now()
	purge := !now.Before(l.purgeAt)
	if purge {
		if _, err = tx.Exec("DELETE FROM budget_usage WHERE start < ? OR ((scope='minute' OR scope LIKE 'tpm:%' OR scope LIKE 'rpm:%') AND start < ?)", now.AddDate(0, 0, -35).Unix(), now.Add(-24*time.Hour).Unix()); err != nil {
			return err
		}
	}
	for _, w := range items {
		if len(items) == 1 {
			if err = w.run(tx); err != nil {
				return err
			}
			break
		}
		if _, err = tx.Exec("SAVEPOINT item"); err != nil {
			return err
		}
		w.err = w.run(tx)
		if w.err != nil {
			if _, err = tx.Exec("ROLLBACK TO item"); err != nil {
				return err
			}
		}
		if _, err = tx.Exec("RELEASE item"); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if purge {
		l.purgeAt = now.Add(time.Hour)
	}
	return nil
}

var errBudgetExceeded = errors.New("budget exceeded")

func (l *ledger) apply(k virtualKey, provider string, p periods, dt, dn int64, free bool, route ledgerLimits, reserving bool) (bool, int) {
	warn := false
	err := l.write(func(tx *sql.Tx) error {
		var err error
		warn, err = l.update(tx, k, provider, p, dt, dn, free, route, reserving)
		return err
	})
	if err == errBudgetExceeded {
		return false, 429
	}
	if err != nil {
		return false, 503
	}
	return warn, 200
}

func (l *ledger) update(tx *sql.Tx, k virtualKey, provider string, p periods, dt, dn int64, free bool, route ledgerLimits, reserving bool) (bool, error) {
	// A settlement applies to the original windows, even if a stream crosses midnight.
	model := k.ModelLimits[route.model]
	rows, err := tx.Stmt(l.upsert).Query(k.ID, p.minute, p.day, p.week, p.month, dt, dn, "provider:"+provider,
		"rpm:"+route.model, "tpm:"+route.model, "model:"+route.model, "shared:"+k.SharedBudget, reserving)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	warn := false
	for rows.Next() {
		var owner, scope string
		var t, n, limit int64
		var dollars float64
		if err := rows.Scan(&owner, &scope, &t, &n); err != nil {
			return false, err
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
		case "rpm:" + route.model:
			limit = model.RPM
		case "tpm:" + route.model:
			limit = model.TPM
		case "model:" + route.model:
			limit = model.MonthlyTokens
		case "shared:" + k.SharedBudget:
			limit, dollars = route.budget.Tokens, route.budget.USD
		default:
			limit = k.ProviderTokens[provider]
			if owner == "" {
				limit = route.pool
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
			return false, errors.New("invalid budget limit")
		}
		if reserving && ((limit > 0 && t > limit) || (capUSD > 0 && (n > capUSD || (free && n == capUSD)))) {
			return false, errBudgetExceeded
		}
		crossed := func(total, delta, cap int64) bool {
			threshold := float64(cap) * float64(k.WarnPct) / 100
			return cap > 0 && float64(total-delta) < threshold && float64(total) >= threshold
		}
		delta := dt
		if scope == "rpm:"+route.model {
			delta = 1
		}
		if k.WarnPct > 0 && (crossed(t, delta, limit) || crossed(n, dn, capUSD)) {
			warn = true
		}
	}
	return warn, rows.Err()
}

func (l *ledger) usage(id string) (map[string]any, error) {
	if l == nil || id == "" {
		return nil, errors.New("missing key budget")
	}
	p := periodStarts(l.now())
	rows, err := l.db.Query(`SELECT owner,scope,tokens,nanos FROM budget_usage WHERE owner IN (?, '') AND
 (((scope='minute' OR scope LIKE 'rpm:%' OR scope LIKE 'tpm:%') AND start=?) OR (scope='day' AND start=?) OR (scope='week' AND start=?) OR
 ((scope='month' OR scope LIKE 'provider:%' OR scope LIKE 'model:%' OR scope LIKE 'shared:%') AND start=?))`, id, p.minute, p.day, p.week, p.month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	providers, pools := map[string]int64{}, map[string]int64{}
	models := map[string]modelLimit{}
	shared := map[string]sharedBudget{}
	out := map[string]any{"providers": providers, "pools": pools, "models": models, "shared": shared}
	for _, scope := range []string{"minute", "day", "week", "month"} {
		out[scope] = map[string]any{"tokens": int64(0), "usd": float64(0)}
	}
	for rows.Next() {
		var owner, scope string
		var tokens, nanos int64
		if err = rows.Scan(&owner, &scope, &tokens, &nanos); err != nil {
			return nil, err
		}
		prefix, id, _ := strings.Cut(scope, ":")
		switch prefix {
		case "rpm", "tpm", "model":
			v := models[id]
			switch prefix {
			case "rpm":
				v.RPM = tokens
			case "tpm":
				v.TPM = tokens
			case "model":
				v.MonthlyTokens = tokens
			}
			models[id] = v
		case "shared":
			shared[id] = sharedBudget{tokens, float64(nanos) / 1e9}
		case "provider":
			if owner == "" {
				pools[id] = tokens
			} else {
				providers[id] = tokens
			}
		default:
			out[scope] = map[string]any{"tokens": tokens, "usd": float64(nanos) / 1e9}
		}
	}
	return out, rows.Err()
}
