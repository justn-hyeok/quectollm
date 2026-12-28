package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
)

type providerTotals struct {
	attempts, failures, hits, input, output, missing int64
}

func (j *journal) count(e event) {
	if e.Provider == "" {
		return
	}
	if j.totals == nil {
		j.totals = make(map[string]providerTotals)
	}
	t := j.totals[e.Provider]
	if e.CacheHit {
		t.hits++
	} else {
		t.attempts++
		if e.Status < 200 || e.Status >= 300 {
			t.failures++
		} else if e.Cost == nil {
			t.missing++
		}
		if e.Usage != nil {
			t.input += e.Usage.Input
			t.output += e.Usage.Output
		}
	}
	j.totals[e.Provider] = t
}

func (j *journal) metrics(w http.ResponseWriter, r *http.Request) {
	if !j.policy.snapshot().Metrics {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	j.Lock()
	totals := make([]providerTotals, len(sources))
	for i, spec := range sources {
		totals[i] = j.totals[spec.id]
	}
	specs := slices.Clone(sources[:])
	for id, total := range j.totals {
		if customID.MatchString(id) {
			specs = append(specs, source{id: id})
			totals = append(totals, total)
		}
	}
	j.Unlock()
	for i, name := range []string{"upstream_attempts", "upstream_failures", "response_cache_hits", "input_tokens", "output_tokens", "missing_cost"} {
		fmt.Fprintf(w, "# TYPE quecto_%s_total counter\n", name)
		for n, t := range totals {
			values := [...]int64{t.attempts, t.failures, t.hits, t.input, t.output, t.missing}
			fmt.Fprintf(w, "quecto_%s_total{provider=%q} %d\n", name, specs[n].id, values[i])
		}
	}
}

// Deliberately exclude credentials, active permissions, logging and network state.
type settingsArchive struct {
	Version int            `json:"version"`
	Policy  *gatewayPolicy `json:"policy"`
	Rules   dailyRules     `json:"rules"`
}

func (s *scheduleStore) backup(w http.ResponseWriter, r *http.Request) {
	p := s.logs.policy
	if r.Method == "GET" {
		p.mu.Lock()
		settings := settingsArchive{1, p.snapshot(), s.snapshot()}
		p.mu.Unlock()
		w.Header().Set("Content-Disposition", `attachment; filename="quecto-settings.json"`)
		json.NewEncoder(w).Encode(settings)
		return
	}
	var archive settingsArchive
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(&archive) != nil || d.Decode(new(any)) != io.EOF || archive.Version != 1 || archive.Policy == nil || archive.Policy.prepare() != nil || !archive.Rules.valid() {
		http.Error(w, "복원할 설정 파일을 확인하세요.", 400)
		return
	}
	if err := s.restore(archive); err != nil {
		http.Error(w, "설정을 복원하지 못했습니다.", 503)
		return
	}
	p.audit("restore", "local")
	w.WriteHeader(204)
}

func (s *scheduleStore) restore(a settingsArchive) error {
	p := s.logs.policy
	body, err := json.Marshal(a.Policy)
	if err != nil {
		return err
	}
	rules, err := json.Marshal(a.Rules)
	if err != nil {
		return err
	}
	s.logs.mu.Lock()
	defer s.logs.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	tx, err := p.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT OR REPLACE INTO policy VALUES(1,?)", string(body)); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE schedule SET rules=? WHERE id=1", string(rules)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	s.rules = a.Rules
	p.snapshot().cache.clear()
	p.current.Store(a.Policy)
	clear(p.health)
	s.mu.Unlock()
	return nil
}
