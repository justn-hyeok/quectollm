package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkLogPage(b *testing.B) {
	s, err := openLogs(filepath.Join(b.TempDir(), "usage.sqlite"), false, false)
	if err != nil {
		b.Fatal(err)
	}
	defer s.db.Close()
	mux := http.NewServeMux()
	s.register(mux)
	tx, err := s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now()
	for i := 0; i < 10000; i++ {
		at := now.Add(-time.Duration(i) * time.Second)
		e := event{RequestID: fmt.Sprint(i), Attempt: 1, Time: at.UTC().Format(time.RFC3339Nano), Provider: "go", KeyID: fmt.Sprint(i % 10), Model: "model", Status: 200, Usage: &usage{Input: 30, Output: 6}}
		meta, _ := json.Marshal(e)
		if _, err = tx.Exec("INSERT INTO events VALUES(?,?,?,?,?,NULL)", at.UnixMilli(), e.KeyID, e.RequestID, 1, string(meta)); err != nil {
			b.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		page := logged(mux, "GET", "/admin/logs?limit=50&include_keys=1", "")
		var data struct {
			Keys   []stats
			Count  int
			Events []event
		}
		if json.Unmarshal(page.Body.Bytes(), &data) != nil || data.Count != 10000 || len(data.Events) != 50 {
			b.Fatal("logs")
		}
		if data.Keys == nil {
			// Older dashboards load analytics to populate the key selector.
			if json.Unmarshal(logged(mux, "GET", "/admin/analytics", "").Body.Bytes(), &data) != nil {
				b.Fatal("analytics")
			}
		}
		if len(data.Keys) != 10 {
			b.Fatal("missing key choices")
		}
	}
}
