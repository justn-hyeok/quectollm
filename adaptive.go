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
	// record only appends or drops a prefix. Published events are immutable.
	return j.history[:len(j.history):len(j.history)]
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
	measured          *stats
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
	if t.available > 0 {
		info += fmt.Sprintf(" · 가용 추정 %.2fM 토큰", t.available)
	}
	if t.outage {
		if info == "" {
			return "공식 장애 · 후순위"
		}
		return "공식 장애 · 후순위 · " + info
	}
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
	if m := r.measured; m != nil {
		parts = append(parts, fmt.Sprintf("모델 성공 %d/%d", m.Success, m.Attempts))
		if m.P95 != nil {
			parts = append(parts, fmt.Sprintf("P95 %dms", *m.P95))
		}
		return strings.Join(parts, " · ")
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

// Live events already have a timestamp. Decoded history only has the wire value.
func (e *event) inWindow(from, to time.Time) bool {
	at := e.at
	if at.IsZero() {
		var err error
		at, err = time.Parse(time.RFC3339Nano, e.Time)
		if err != nil {
			return false
		}
	}
	return !at.Before(from) && !at.After(to)
}

func rankTargets(out []Target, history []event, path string, now time.Time) {
	type samples struct {
		first         []int64
		cacheCount    int
		input, cached float64
	}
	observed := make(map[rankGroup]*samples)
	cutoff := now.Add(-time.Hour)
	for i := range history {
		e := &history[i]
		if e.CacheHit || e.Endpoint != path || e.Status < 200 || e.Status >= 300 {
			continue
		}
		if !e.inWindow(cutoff, now) {
			continue
		}
		key := rankGroup{e.Provider, e.Tier}
		m := observed[key]
		if m == nil {
			m = &samples{first: make([]int64, 0, len(history))}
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
}

// Match only the provider, model and API that actually served this request.
func measureModels(out []Target, history []event, path string, now time.Time, minimum int) {
	byModel := groups{}
	cutoff := now.Add(-time.Hour)
	for i := range history {
		e := &history[i]
		if e.CacheHit || e.Endpoint != path || e.Status == 499 {
			continue
		}
		if !e.inWindow(cutoff, now) {
			continue
		}
		byModel.add(e.Provider+"/"+e.Model, stats{}, *e)
	}
	for _, s := range byModel {
		s.finish()
	}
	for i, t := range out {
		s := byModel[t.Provider+"/"+t.Model]
		if s != nil && s.Attempts >= minimum {
			out[i].rank.measured = s
		}
	}
}

func compareModels(a, b *stats) int {
	// Keep unmeasured candidates ahead of models that failed every attempt.
	if a == nil || b == nil {
		if a == b {
			return 0
		}
		if a != nil && a.Success > 0 || b != nil && b.Success == 0 {
			return -1
		}
		return 1
	}
	if diff := cmp.Compare(*b.SuccessPct, *a.SuccessPct); diff != 0 {
		return diff
	}
	if a.P95 != nil && b.P95 != nil {
		if diff := cmp.Compare(*a.P95, *b.P95); diff != 0 {
			return diff
		}
	}
	var x, y float64
	if a.TPS != nil {
		x = *a.TPS
	}
	if b.TPS != nil {
		y = *b.TPS
	}
	return cmp.Compare(y, x)
}
