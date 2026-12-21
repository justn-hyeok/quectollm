package main

import (
	"encoding/json"
	"io"
	"net/http"
	"time"
)

func readServiceStatus(s source) string {
	client := http.Client{Timeout: 4 * time.Second}
	res, err := client.Get(s.statusURL)
	if err != nil {
		return "unknown"
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "unknown"
	}
	const maxSize = 1 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, maxSize+1))
	if err != nil || len(data) > maxSize {
		return "unknown"
	}
	return parseServiceStatus(s.id, data)
}

// Only use current inference monitors. Incident histories can contain resolved outages.
func parseServiceStatus(id string, data []byte) string {
	switch id {
	case "command":
		var monitors []struct{ Slug, Status string }
		if json.Unmarshal(data, &monitors) == nil {
			for _, m := range monitors {
				if m.Slug == "command-code" {
					switch m.Status {
					case "up":
						return "operational"
					case "down":
						return "outage"
					case "degraded":
						return "degraded"
					}
				}
			}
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
