package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func readServiceStatus(s source, maxAge time.Duration) (string, time.Time, bool) {
	if s.statusURL == "" {
		return "unknown", time.Time{}, false
	}
	client := http.Client{Timeout: 4 * time.Second}
	res, err := client.Get(s.statusURL)
	if err != nil {
		return "unknown", time.Time{}, false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "unknown", time.Time{}, false
	}
	const maxSize = 1 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, maxSize+1))
	if err != nil || len(data) > maxSize {
		return "unknown", time.Time{}, false
	}
	return observedStatus(s.id, data, res.Header.Get("Age"), time.Now().UTC(), maxAge)
}

// The Command Code Upptime record only needs two top-level scalar fields.
func monitorField(data []byte, key string) string {
	for line := range strings.Lines(string(data)) {
		if v, ok := strings.CutPrefix(line, key+":"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func observedStatus(id string, data []byte, age string, now time.Time, maxAge time.Duration) (string, time.Time, bool) {
	checked := now
	stale := false
	switch id {
	case "command":
		t, err := time.Parse(time.RFC3339, monitorField(data, "lastUpdated"))
		if err != nil {
			return "unknown", time.Time{}, false
		}
		checked = t
	case "go":
		var info struct {
			UpdatedAt int64
			Stale     bool
		}
		if json.Unmarshal(data, &info) != nil || info.UpdatedAt <= 0 {
			return "unknown", time.Time{}, false
		}
		checked = time.UnixMilli(info.UpdatedAt).UTC()
		if checked.Year() > 9999 {
			return "unknown", time.Time{}, false
		}
		stale = info.Stale
	default:
		// Without an upstream timestamp, count the age of the HTTP cache.
		if age != "" {
			seconds, err := strconv.ParseUint(age, 10, 32)
			if err != nil {
				return "unknown", time.Time{}, false
			}
			checked = now.Add(-time.Duration(seconds) * time.Second)
		}
	}
	if stale || now.Sub(checked) > maxAge || checked.After(now.Add(time.Minute)) {
		return "unknown", checked, true
	}
	return parseServiceStatus(id, data), checked, false
}

func serviceTransition(old, next provider) string {
	if next.ServiceStatus == "" || old.ServiceStatus == next.ServiceStatus && old.ServiceStale == next.ServiceStale {
		return ""
	}
	switch next.ServiceStatus {
	case "outage":
		return "공식 장애"
	case "degraded":
		return "공식 상태 일부 영향"
	case "unknown":
		if next.ServiceStale {
			return "공식 상태 정보 만료"
		}
		return "공식 상태 확인 실패"
	case "operational":
		if old.ServiceStatus == "outage" || old.ServiceStatus == "degraded" {
			return "공식 장애 복구"
		}
		if old.ServiceStatus == "unknown" {
			return "공식 상태 확인 재개"
		}
	}
	return ""
}

// Only use current inference monitors. Incident histories can contain resolved outages.
func parseServiceStatus(id string, data []byte) string {
	switch id {
	case "command":
		switch monitorField(data, "status") {
		case "up":
			return "operational"
		case "down":
			return "outage"
		case "degraded":
			return "degraded"
		}
	case "go":
		var page struct {
			Stale      bool
			Components []struct{ Service, Status string }
		}
		if json.Unmarshal(data, &page) == nil && !page.Stale {
			for _, c := range page.Components {
				if c.Service == "go" {
					switch c.Status {
					case "operational", "outage", "degraded":
						return c.Status
					}
				}
			}
		}
	case "openrouter":
		var page struct {
			Components []struct {
				Components []struct{ Name, Status string }
			}
		}
		if json.Unmarshal(data, &page) == nil {
			for _, group := range page.Components {
				for _, c := range group.Components {
					if c.Name == "Chat (/api/v1/chat/completions)" {
						switch c.Status {
						case "operational":
							return "operational"
						case "major_outage":
							return "outage"
						case "partial_outage", "degradation", "degraded_performance":
							return "degraded"
						}
					}
				}
			}
		}
	case "synthetic":
		var page struct {
			Included []struct {
				Type       string
				Attributes struct {
					Section int `json:"status_page_section_id"`
					Status  string
				}
			}
		}
		if json.Unmarshal(data, &page) != nil {
			return "unknown"
		}
		total, down := 0, 0
		for _, r := range page.Included {
			// Better Stack section 295315 contains Synthetic-hosted models only.
			if r.Type != "status_page_resource" || r.Attributes.Section != 295315 {
				continue
			}
			total++
			switch r.Attributes.Status {
			case "operational":
			case "downtime":
				down++
			case "degraded", "partial_downtime":
				return "degraded"
			default:
				return "unknown"
			}
		}
		if total > 0 {
			if down == total {
				return "outage"
			}
			if down > 0 {
				return "degraded"
			}
			return "operational"
		}
	}
	return "unknown"
}
