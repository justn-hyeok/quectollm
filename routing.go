package main

import (
	"cmp"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (t *Target) accepts(model, path string) bool {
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
		provider, id, ok := strings.Cut(model, "/")
		// A catalog entry must not shadow another provider's qualified route.
		if model == t.Model && !(t.revision != "" && ok && providerReference(provider)) {
			return true
		}
		return ok && provider == t.Provider && id == t.Model
	}
}

var candidateBuffers sync.Pool

func releaseCandidates(list []Target) {
	if cap(list) == 0 || cap(list) > 512 {
		return
	}
	// Targets contain provider credentials and pointers into the catalog.
	clear(list)
	candidateBuffers.Put(list[:0])
}

func routeCandidates(targets []Target, model, path string, log *journal) []Target {
	adaptive := model == "auto" || model == "quality"
	var list []Target
	if adaptive || model == "free" {
		list, _ = candidateBuffers.Get().([]Target)
		if cap(list) < len(targets) {
			list = make([]Target, 0, len(targets))
		}
	}
	for i := range targets {
		if targets[i].accepts(model, path) {
			list = append(list, targets[i])
		}
	}
	if adaptive {
		rankTargets(list, log.recentEvents(), path, time.Now())
	}
	slices.SortStableFunc(list, func(a, b Target) int {
		if a.Tier != b.Tier {
			if model == "quality" {
				return b.Tier - a.Tier
			}
			return a.Tier - b.Tier
		}
		if (adaptive || model == "free") && a.outage != b.outage {
			if a.outage {
				return 1
			}
			return -1
		}
		if !adaptive {
			return 0
		}
		if a.priority != b.priority {
			return cmp.Compare(b.priority, a.priority)
		}
		if (a.rank.limit == nil) != (b.rank.limit == nil) {
			if a.rank.limit == nil {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.rank.score(), a.rank.score())
	})
	if adaptive {
		// Move each provider's first candidate forward, keeping the rest stable.
		seen := map[string]bool{}
		first := 0
		for i, t := range list {
			if i > 0 && (t.Tier != list[i-1].Tier || t.outage != list[i-1].outage) {
				clear(seen)
				first = i
			}
			if seen[t.Provider] {
				continue
			}
			seen[t.Provider] = true
			copy(list[first+1:i+1], list[first:i])
			list[first] = t
			first++
		}
	}
	return list
}

func backoff(status int, retry string) time.Duration {
	switch status {
	case 400, 404, 410:
		return 0 // May be request-specific, keep the model available for other prompts.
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
	case 408:
		return 15 * time.Second
	default:
		if status >= 500 {
			return 15 * time.Second
		}
		return -1
	}
}

func (c *catalog) prepare() {
	for i := range c.providers {
		p := &c.providers[i]
		limit := tightestQuota(c.quotas[p.ID])
		share := remainingShare(p.ID, c.quotas[p.ID])
		exhausted := limit != nil && limit.Remaining == 0
		if exhausted {
			p.Note += " · 한도 소진으로 유료 모델 일시 중지"
		}
		p.Models = slices.DeleteFunc(p.Models, func(t Target) bool {
			return t.Tier > 0 && (c.freeOnly || exhausted)
		})
		for i := range p.Models {
			p.Models[i].outage = p.ServiceStatus == "outage"
			if p.Models[i].Tier > 0 {
				p.Models[i].rank = routeRank{limit: limit}
				p.Models[i].planShare = share
			}
		}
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
	// Default order before per-request performance adjustments.
	slices.SortStableFunc(c.targets, func(a, b Target) int {
		if a.Tier != b.Tier {
			return a.Tier - b.Tier
		}
		if a.Tier == 0 {
			return 0
		}
		return cmp.Compare(b.rank.remaining(), a.rank.remaining())
	})
}
