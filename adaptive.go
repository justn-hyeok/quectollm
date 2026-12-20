package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

func (j *journal) recentEvents() []event {
	if j == nil {
		return nil
	}
	j.Lock()
	defer j.Unlock()
	return append([]event{}, j.history...)
}

// A tied limit only recovers when every tied window has reset.
func tightestQuota(windows []quota) *quota {
	var limit *quota
	for i := range windows {
		q := &windows[i]
		if limit == nil || q.Remaining < limit.Remaining {
			limit = q
			continue
		}
		if q.Remaining == limit.Remaining {
			a, _ := time.Parse(time.RFC3339, limit.Reset)
			b, _ := time.Parse(time.RFC3339, q.Reset)
			if b.IsZero() || (!a.IsZero() && b.After(a)) {
				limit = q
			}
		}
	}
	return limit
}

type routeRank struct {
	limit             *quota
	soon              bool
	firstMS, cachePct *float64
}

func (r routeRank) remaining() float64 {
	if r.limit == nil {
		return 0
	}
	return r.limit.Remaining
}

func (r routeRank) score() float64 {
	v := r.remaining()
	if r.soon {
		v += 5
	}
	if r.firstMS != nil {
		v += 5 - min(*r.firstMS, 2000)/200
	}
	if r.cachePct != nil {
		v += *r.cachePct/10 - 5
	}
	return v
}

func (t Target) rankReason() string {
	info := t.rank.summary()
	if t.Tier > 0 && t.rank.limit == nil {
		if info == "" {
			return "잔여량 미확인"
		}
		return "잔여량 미확인 · " + info
	}
	return info
}

func (r routeRank) summary() string {
	var parts []string
	if r.limit != nil {
		parts = append(parts, fmt.Sprintf("잔여 %.0f%%", r.limit.Remaining))
	}
	if r.soon {
		parts = append(parts, "1시간 내 갱신")
	}
	if r.firstMS != nil {
		parts = append(parts, fmt.Sprintf("첫 응답 %.0fms", *r.firstMS))
	}
	if r.cachePct != nil {
		parts = append(parts, fmt.Sprintf("캐시 %.0f%%", *r.cachePct))
	}
	return strings.Join(parts, " · ")
}

type rankGroup struct {
	provider string
	tier     int
}

func rankTargets(targets []Target, history []event, path string, now time.Time) []Target {
	type samples struct {
		first         []int64
		cacheCount    int
		input, cached float64
	}
	observed := make(map[rankGroup]*samples)
	cutoff := now.Add(-time.Hour)
	for _, e := range history {
		if e.Endpoint != path || e.Status < 200 || e.Status >= 300 {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil || at.Before(cutoff) || at.After(now) {
			continue
		}
		key := rankGroup{e.Provider, e.Tier}
		m := observed[key]
		if m == nil {
			m = &samples{}
			observed[key] = m
		}
		if e.FirstMS != nil && *e.FirstMS >= 0 {
			m.first = append(m.first, *e.FirstMS)
		}
		if u := e.Usage; u != nil && u.CacheKnown && u.Input > 0 && u.Cached >= 0 && u.Cached <= u.Input {
			m.cacheCount++
			m.input += float64(u.Input)
			m.cached += float64(u.Cached)
		}
	}
	ranks := make(map[rankGroup]routeRank)
	out := slices.Clone(targets)
	for i := range out {
		t := &out[i]
		key := rankGroup{t.Provider, t.Tier}
		if r, ok := ranks[key]; ok {
			t.rank = r
			continue
		}
		r := routeRank{}
		if t.Tier > 0 && t.rank.limit != nil {
			r.limit = t.rank.limit
			at, err := time.Parse(time.RFC3339, r.limit.Reset)
			r.soon = err == nil && at.After(now) && at.Sub(now) <= time.Hour
		}
		if m := observed[key]; m != nil {
			if n := len(m.first); n >= 3 {
				slices.Sort(m.first)
				median := (float64(m.first[(n-1)/2]) + float64(m.first[n/2])) / 2
				r.firstMS = &median
			}
			if m.cacheCount >= 3 {
				pct := 100 * m.cached / m.input
				r.cachePct = &pct
			}
		}
		ranks[key] = r
		t.rank = r
	}
	slices.SortStableFunc(out, func(a, b Target) int {
		if a.Tier != b.Tier {
			return cmp.Compare(a.Tier, b.Tier)
		}
		if (a.rank.limit == nil) != (b.rank.limit == nil) {
			if a.rank.limit == nil {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.rank.score(), a.rank.score())
	})
	return out
}
