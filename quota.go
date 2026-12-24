package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

type quota struct {
	Name      string  `json:"name"`
	Remaining float64 `json:"remaining"`
	Reset     string  `json:"reset,omitempty"`
}

func readQuota(id, key string) []quota {
	data, problem := accountInfo(sourceFor(id).quotaURL, key)
	if problem != "" {
		return nil
	}
	return parseQuota(id, data)
}

func accountInfo(url, key string) ([]byte, string) {
	if url == "" || key == "" {
		return nil, "인증 정보 없음"
	}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, "공급자 연결 실패"
	}
	req.Header.Set("Authorization", "Bearer "+key)
	client := http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "공급자 연결 실패"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Sprintf("공급자 응답 HTTP %d", resp.StatusCode)
	}
	const limit = 256 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return nil, "공급자 연결 실패"
	}
	return data, ""
}

func parseQuota(id string, data []byte) []quota {
	var out []quota
	add := func(name string, used *float64, limit float64, reset string) {
		if used == nil || *used < 0 || limit <= 0 {
			return
		}
		if at, err := time.Parse(time.RFC3339, reset); err == nil {
			reset = at.UTC().Format(time.RFC3339)
		} else {
			reset = ""
		}
		out = append(out, quota{name, max(0, limit-*used) / limit * 100, reset})
	}
	switch id {
	case "go":
		var body struct {
			Usage map[string]struct {
				Percent  *int
				ResetsAt string
				Status   string
			}
		}
		if json.Unmarshal(data, &body) != nil {
			return nil
		}
		for _, w := range []struct{ key, name string }{{"rolling", "5시간"}, {"weekly", "주간"}, {"monthly", "월간"}} {
			window := body.Usage[w.key]
			if window.Percent == nil || *window.Percent < 0 || *window.Percent > 100 {
				continue
			}
			if window.Status != "" && window.Status != "ok" && window.Status != "rate-limited" {
				continue
			}
			used := float64(*window.Percent)
			if window.Status == "rate-limited" {
				used = 100
			}
			add(w.name, &used, 100, window.ResetsAt)
		}
	case "synthetic":
		var body struct {
			Subscription struct {
				Requests *float64
				Limit    float64
				RenewsAt string
			}
			PlanWeeklyLimit *struct{ PercentRemaining *float64 }
		}
		if json.Unmarshal(data, &body) != nil {
			return nil
		}
		// Newer plans leave subscription.requests at 0. Their nextRegenAt is only a partial refill, not a reset.
		if w := body.PlanWeeklyLimit; w != nil {
			if w.PercentRemaining != nil && *w.PercentRemaining <= 100 {
				used := 100 - *w.PercentRemaining
				add("구독", &used, 100, "")
			}
			return out
		}
		s := body.Subscription
		add("구독", s.Requests, s.Limit, s.RenewsAt)
	case "command":
		type window struct {
			Used    *float64
			Cap     float64
			ResetAt int64
		}
		var body struct {
			WindowLimits struct{ FiveHour, Weekly window }
		}
		if json.Unmarshal(data, &body) != nil {
			return nil
		}
		addWindow := func(name string, w window) {
			reset := ""
			if w.ResetAt > 0 {
				reset = time.UnixMilli(w.ResetAt).UTC().Format(time.RFC3339)
			}
			add(name, w.Used, w.Cap, reset)
		}
		addWindow("5시간", body.WindowLimits.FiveHour)
		addWindow("주간", body.WindowLimits.Weekly)
	}
	return out
}

// Account-level observations include usage outside this gateway. A missed
// reading starts a new series so gaps aren't charged to the next request.
type quotaChange struct {
	Since     time.Time `json:"since"`
	Spent     float64   `json:"spent_pct_points"`
	Recovered float64   `json:"recovered_pct_points"`
	Next      time.Time `json:"next,omitzero"`
	lastGain  time.Time
}

func quotaChanges(old provider, previous, current []quota, now time.Time) map[string]quotaChange {
	out := map[string]quotaChange{}
	for _, q := range current {
		for _, prev := range previous {
			if q.Name != prev.Name {
				continue
			}
			c, ok := old.QuotaChanges[q.Name]
			if !ok {
				c.Since = old.QuotaChecked
			}
			delta := prev.Remaining - q.Remaining
			c.Spent += max(delta, 0)
			if delta < 0 {
				c.Recovered -= delta
				if !c.lastGain.IsZero() && q.Reset == "" {
					c.Next = now.Add(now.Sub(c.lastGain))
				}
				c.lastGain = now
			}
			if q.Reset != "" || q.Remaining >= 100 || !c.Next.After(now) {
				c.Next = time.Time{}
			}
			out[q.Name] = c
			break
		}
	}
	return out
}

// Fraction of a model's monthly estimate usable before the first window binds.
func remainingShare(provider string, windows []quota) float64 {
	share := 1.0
	var rolling, weekly, monthly bool
	for _, w := range windows {
		left := w.Remaining / 100
		switch w.Name {
		case "5시간":
			rolling = true
			share = min(share, left*.2)
		case "주간":
			weekly = true
			share = min(share, left*.5)
		case "월간":
			monthly = true
			share = min(share, left)
		case "구독":
			if provider == "synthetic" {
				return left * 7 / 30
			}
		}
	}
	if rolling && weekly && (provider == "command" || provider == "go" && monthly) {
		return share
	}
	return 0
}
