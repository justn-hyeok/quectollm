package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"
)

type dailyRule struct {
	Start    string `json:"start"`
	End      string `json:"end"`
	Provider string `json:"provider"`
}

func (r dailyRule) contains(clock string) bool {
	if r.Start < r.End {
		return r.Start <= clock && clock < r.End
	}
	return r.Start <= clock || clock < r.End
}

type dailyRules []dailyRule

func (rules dailyRules) valid() bool {
	if rules == nil || len(rules) > 24 {
		return false
	}
	for i, r := range rules {
		if r.Start == r.End || sourceFor(r.Provider).id == "" {
			return false
		}
		for _, v := range []string{r.Start, r.End} {
			if _, err := time.Parse("15:04", v); err != nil || len(v) != 5 {
				return false
			}
		}
		for _, prev := range rules[:i] {
			if prev.contains(r.Start) || r.contains(prev.Start) {
				return false
			}
		}
	}
	return true
}

func (rules dailyRules) active(clock string) string {
	for _, r := range rules {
		if r.contains(clock) {
			return r.Provider
		}
	}
	return ""
}

type scheduleStore struct {
	logs  *logStore
	mu    sync.RWMutex
	rules dailyRules
}

func openSchedule(logs *logStore) (*scheduleStore, error) {
	s := &scheduleStore{logs: logs}
	if _, err := logs.db.Exec(`CREATE TABLE IF NOT EXISTS schedule (id INTEGER PRIMARY KEY CHECK(id=1),rules TEXT NOT NULL);
 INSERT OR IGNORE INTO schedule VALUES(1,'[]');`); err != nil {
		return nil, err
	}
	var data []byte
	if err := logs.db.QueryRow("SELECT rules FROM schedule WHERE id=1").Scan(&data); err != nil {
		return nil, err
	}
	if json.Unmarshal(data, &s.rules) != nil || !s.rules.valid() {
		return nil, errors.New("invalid saved schedule")
	}
	return s, nil
}

func (s *scheduleStore) snapshot() dailyRules {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rules
}

func (s *scheduleStore) save(rules dailyRules) error {
	data, err := json.Marshal(rules)
	if err != nil {
		return err
	}
	// Serialize SQLite writers with the event journal, without blocking schedule reads.
	s.logs.mu.Lock()
	defer s.logs.mu.Unlock()
	if _, err = s.logs.db.Exec("UPDATE schedule SET rules=? WHERE id=1", string(data)); err != nil {
		return err
	}
	s.mu.Lock()
	s.rules = rules
	s.mu.Unlock()
	s.logs.policy.audit("schedule", "local")
	return nil
}

func (s *scheduleStore) admin(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" {
		var input struct {
			Rules dailyRules `json:"rules"`
		}
		if !decodeKeyInput(w, r, &input) || !input.Rules.valid() {
			http.Error(w, "invalid schedule", 400)
			return
		}
		if err := s.save(input.Rules); err != nil {
			http.Error(w, "cannot save schedule", 503)
			return
		}
	}
	rules := s.snapshot()
	now := time.Now()
	clock := now.Format("15:04")
	zone, _ := now.Zone()
	json.NewEncoder(w).Encode(map[string]any{"rules": rules, "now": clock, "zone": zone, "active": rules.active(clock)})
}

type scheduledProvider struct{}

func (s *scheduleStore) apply(next http.Handler) http.Handler {
	if s == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if provider := s.snapshot().active(time.Now().Format("15:04")); provider != "" {
			r = r.WithContext(context.WithValue(r.Context(), scheduledProvider{}, provider))
		}
		next.ServeHTTP(w, r)
	})
}
