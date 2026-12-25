package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Inspect decoded strings so JSON escapes cannot bypass detection. Never rewrite model IDs.
var contact = regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}|(?:\+82[ -]?10|\b01[016789])[ -]?\d{3,4}[ -]?\d{4}\b`)

func (p *gatewayPolicy) protect(body []byte, mode string) ([]byte, bool) {
	if mode == "block" || p.Privacy == "block" {
		mode = "block"
	} else if mode == "mask" || p.Privacy == "mask" {
		mode = "mask"
	} else {
		return body, false
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if dec.Decode(&obj) != nil {
		return nil, true
	}
	changed := false
	rules := append([]*regexp.Regexp{sensitive, contact}, p.rules...)
	var clean func(any) any
	clean = func(v any) any {
		switch x := v.(type) {
		case string:
			for _, rule := range rules {
				if rule.MatchString(x) {
					changed = true
					x = rule.ReplaceAllLiteralString(x, "[redacted]")
				}
			}
			return x
		case []any:
			for i := range x {
				x[i] = clean(x[i])
			}
		case map[string]any:
			for k, w := range x {
				if sensitive.MatchString(k + "=value") {
					changed = true
					x[k] = "[redacted]"
				} else {
					x[k] = clean(w)
				}
			}
		}
		return v
	}
	model := obj["model"]
	delete(obj, "model")
	clean(obj)
	if model != nil {
		obj["model"] = model
	}
	if !changed {
		return body, false
	}
	if mode == "block" {
		return nil, true
	}
	b, err := json.Marshal(obj)
	if err != nil || len(b) > 32<<20 {
		return nil, true
	}
	return b, true
}

type estimate struct{ input, output int64 }

func (p *gatewayPolicy) estimate(body []byte, fields payload) (estimate, bool) {
	// Conservative text estimate. Missing usage keeps the hold, including on interrupted streams.
	var output, n int64
	for _, name := range []string{"max_tokens", "max_output_tokens", "max_completion_tokens"} {
		if raw := fields[name]; raw != nil && string(raw) != "null" {
			var v int64
			if json.Unmarshal(raw, &v) != nil || v < 0 || v > 100000000 {
				return estimate{}, false
			}
			output = max(output, v)
		}
	}
	if output == 0 {
		output = int64(p.OutputReserve)
	}
	n = 1
	if raw := fields["n"]; raw != nil && string(raw) != "null" {
		if json.Unmarshal(raw, &n) != nil || n < 1 || n > 1024 {
			return estimate{}, false
		}
	}
	return estimate{int64(len(body)+2) / 3, output * n}, true
}

func (e estimate) price(t Target) float64 {
	if t.Tier == 0 {
		return 0
	}
	if t.rates == nil {
		return math.Inf(1)
	}
	return float64(e.input)*t.rates.input + float64(e.output)*t.rates.output
}

func (p *gatewayPolicy) effective(k virtualKey) virtualKey {
	if k.Strategy == "" || k.Strategy == "default" {
		k.Strategy = p.Strategy
	}
	if k.Attempts == 0 {
		k.Attempts = p.Attempts
	}
	if k.WarnPct == 0 {
		k.WarnPct = p.WarnPct
	}
	if len(k.SharePct) > 0 {
		k.ProviderTokens = maps.Clone(k.ProviderTokens)
		if k.ProviderTokens == nil {
			k.ProviderTokens = map[string]int64{}
		}
		for id, v := range k.SharePct {
			if v == 0 {
				continue
			}
			share := int64(float64(p.ProviderPools[id]) * v / 100)
			if share == 0 {
				share = -1
			}
			if cap := k.ProviderTokens[id]; cap == 0 || share < cap {
				k.ProviderTokens[id] = share
			}
		}
	}
	return k
}

func (c planCapacity) at(now time.Time) float64 {
	utc := now.UTC()
	h := utc.Hour()
	if c.Peak > 0 && utc.Weekday() != time.Saturday && utc.Weekday() != time.Sunday && (h >= 1 && h < 4 || h >= 6 && h < 10) {
		return c.Peak
	}
	return c.Monthly
}

func (p *gatewayPolicy) groupTargets(all []Target, name string) []Target {
	for _, g := range p.Groups {
		if "group/"+g.Name != name {
			continue
		}
		members := make([]Target, 0, len(g.Models))
		now := time.Now().UTC()
		for _, id := range g.Models {
			for _, t := range all {
				if t.Provider+"/"+t.Model == id {
					if c, ok := g.Capacity[id]; ok && t.Tier > 0 && now.Sub(t.quotaAt) <= time.Duration(p.StatusMinutes)*time.Minute {
						t.available = c.at(now) * t.planShare
					}
					members = append(members, t)
					break
				}
			}
		}
		return members
	}
	return nil
}

func (p *gatewayPolicy) candidates(all []Target, model, path string, j *journal, k virtualKey, e estimate, session string) []Target {
	group := strings.HasPrefix(model, "group/")
	if group {
		all = p.groupTargets(all, model)
		model = "auto"
	}
	list := routeCandidates(all, model, path, j)
	if !group && (model == "auto" || model == "free") {
		list = slices.DeleteFunc(list, func(t Target) bool { return t.Provider == "devin" })
	}
	if len(p.prices) > 0 {
		for i, t := range list {
			if price := p.prices[t.Provider+"/"+t.Model]; price != nil && t.Tier > 0 {
				list[i].rates = price
			}
		}
	}
	if model != "auto" && model != "quality" && model != "free" {
		return list
	}
	if k.Strategy == "default" || k.Strategy == "" {
		if group && slices.ContainsFunc(list, func(t Target) bool { return t.available > 0 }) {
			slices.SortStableFunc(list, func(a, b Target) int {
				if a.Tier == 0 || b.Tier == 0 {
					return cmp.Compare(a.Tier, b.Tier)
				}
				if a.outage != b.outage {
					if a.outage {
						return 1
					}
					return -1
				}
				return cmp.Compare(b.available, a.available)
			})
		}
		return list
	}
	if model == "free" {
		rankTargets(list, j.recentEvents(), path, time.Now())
	}
	if k.Strategy == "measured" {
		measureModels(list, j.recentEvents(), path, time.Now(), p.MinSamples)
	}
	var sticky string
	if k.Strategy == "cache" && session != "" {
		if k.ID == "" {
			k.ID = "local"
		}
		history := j.recentEvents()
		for i := len(history) - 1; i >= 0; i-- {
			item := history[i]
			if item.KeyID == k.ID && item.Session == session && item.Endpoint == path && item.Status >= 200 && item.Status < 300 {
				sticky = item.Provider + "/" + item.Model
				break
			}
		}
	}
	score := func(t Target) float64 {
		switch k.Strategy {
		case "speed":
			if t.rank.firstMS != nil {
				return *t.rank.firstMS
			}
		case "cost":
			return e.price(t)
		case "cache":
			if sticky == t.Provider+"/"+t.Model {
				return -101
			}
			if t.rank.cachePct != nil {
				return -*t.rank.cachePct
			}
		}
		return math.Inf(1)
	}
	slices.SortStableFunc(list, func(a, b Target) int {
		if a.Tier != b.Tier {
			if model == "quality" {
				return b.Tier - a.Tier
			}
			return a.Tier - b.Tier
		}
		if a.outage != b.outage {
			if a.outage {
				return 1
			}
			return -1
		}
		if k.Strategy == "measured" {
			return compareModels(a.rank.measured, b.rank.measured)
		}
		return cmp.Compare(score(a), score(b))
	})
	return list
}

func (s *policyStore) hold(p *gatewayPolicy, k virtualKey, t Target, e estimate) (func(int64, float64), int) {
	if s == nil || k.ID == "" {
		return nil, 200
	}
	if k.ProviderTokens[t.Provider] < 0 {
		return nil, 429
	}
	if floor := k.ReservePct[t.Provider]; floor > 0 && t.Tier > 0 {
		if t.rank.limit == nil || t.rank.remaining() <= floor || time.Since(t.quotaAt) > time.Duration(p.StatusMinutes)*time.Minute {
			return nil, 429
		}
	}
	budget := p.SharedBudgets[k.SharedBudget]
	if k.SharedBudget != "" && budget == (sharedBudget{}) {
		return nil, 429
	}
	cost := e.price(t)
	if math.IsInf(cost, 1) {
		if k.DailyUSD > 0 || k.WeeklyUSD > 0 || k.MonthlyUSD > 0 || budget.USD > 0 {
			return nil, 429
		}
		cost = 0
	}
	return s.ledger.reserve(k, t.Provider, e.input+e.output, cost, t.Tier == 0, ledgerLimits{pool: p.ProviderPools[t.Provider], budget: budget, model: t.Provider + "/" + t.Model})
}

func settleUsage(settle func(int64, float64), trace event) {
	if settle == nil {
		return
	}
	tokens, usd := int64(-1), -1.0
	if u := trace.Usage; u != nil && u.Input >= 0 && u.Output >= 0 && u.Output <= math.MaxInt64-u.Input && u.Input+u.Output > 0 {
		tokens = u.Input + u.Output
	}
	if trace.Cost != nil && (!trace.Estimated || tokens > 0) {
		usd = *trace.Cost
	}
	settle(tokens, usd)
}
