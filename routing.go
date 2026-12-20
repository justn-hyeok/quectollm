package main

import (
	"cmp"
	"net/http"
	"slices"
	"strconv"
	"time"
)

func (t Target) accepts(model, path string) bool {
	if t.Endpoints == nil {
		if path != "chat/completions" {
			return false
		}
	} else if !slices.Contains(t.Endpoints, path) {
		return false
	}
	switch model {
	case "auto":
		return true
	case "quality":
		return t.Tier > 0
	case "free":
		return t.Tier == 0
	default:
		return model == t.Model || model == t.Provider+"/"+t.Model
	}
}

func routeCandidates(targets []Target, model, path string) []Target {
	list := make([]Target, 0, len(targets))
	for _, t := range targets {
		if t.accepts(model, path) {
			list = append(list, t)
		}
	}
	slices.SortStableFunc(list, func(a, b Target) int {
		if model == "quality" {
			return b.Tier - a.Tier
		}
		return a.Tier - b.Tier
	})
	if model == "auto" || model == "quality" {
		// Give each provider a turn within a tier before trying its other models.
		for start := 0; start < len(list); {
			end := start + 1
			for end < len(list) && list[end].Tier == list[start].Tier {
				end++
			}
			seen := map[string]bool{}
			first, rest := []Target{}, []Target{}
			for _, t := range list[start:end] {
				if seen[t.Provider] {
					rest = append(rest, t)
					continue
				}
				seen[t.Provider] = true
				first = append(first, t)
			}
			copy(list[start:end], append(first, rest...))
			start = end
		}
	}
	return list
}

func backoff(status int, retry string) time.Duration {
	switch status {
	case 400:
		return 0 // Request-specific, keep the model available for other prompts.
	case 401, 402, 403:
		return 5 * time.Minute
	case 429:
		if seconds, err := strconv.ParseInt(retry, 10, 32); err == nil && seconds >= 0 {
			return time.Duration(seconds) * time.Second
		}
		if date, err := http.ParseTime(retry); err == nil && time.Until(date) > 0 {
			return time.Until(date)
		}
		return time.Minute
	case 500, 502, 503, 504:
		return 15 * time.Second
	default:
		return -1
	}
}

func (c *catalog) prepare() {
	remaining := map[string]float64{}
	for i := range c.providers {
		p := &c.providers[i]
		for _, q := range c.quotas[p.ID] {
			if v, ok := remaining[p.ID]; !ok || q.Remaining < v {
				remaining[p.ID] = q.Remaining
			}
		}
		v, known := remaining[p.ID]
		if known && v == 0 {
			p.Note += " · 한도 소진으로 유료 모델 일시 중지"
		}
		p.Models = slices.DeleteFunc(p.Models, func(t Target) bool {
			return t.Tier > 0 && (c.freeOnly || (known && v == 0))
		})
		p.Enabled = len(p.Models) > 0
	}
	// Interleave providers so one large catalog cannot exhaust the fallback budget.
	for n := 0; ; n++ {
		before := len(c.targets)
		for _, p := range c.providers {
			if n < len(p.Models) {
				c.targets = append(c.targets, p.Models[n])
			}
		}
		if before == len(c.targets) {
			break
		}
	}
	// The engine preserves this order within each price tier.
	slices.SortStableFunc(c.targets, func(a, b Target) int {
		if a.Tier != b.Tier {
			return a.Tier - b.Tier
		}
		if a.Tier == 0 {
			return 0
		}
		return cmp.Compare(remaining[b.Provider], remaining[a.Provider])
	})
}
