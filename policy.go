package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type planCapacity struct {
	Monthly float64 `json:"monthly"`
	Peak    float64 `json:"peak,omitempty"`
}

type modelGroup struct {
	Capacity map[string]planCapacity `json:"capacity,omitempty"`
	Name     string                  `json:"name"`
	Models   []string                `json:"models"`
}
type priceRule struct {
	Model  string  `json:"model"`
	Input  float64 `json:"input"`
	Output float64 `json:"output"`
	Cached float64 `json:"cached"`
}
type sharedBudget struct {
	Tokens int64   `json:"tokens"`
	USD    float64 `json:"usd"`
}
type gatewayPolicy struct {
	CacheSeconds  int  `json:"cache_seconds"`
	Metrics       bool `json:"metrics"`
	cache         *responseCache
	Groups        []modelGroup     `json:"groups"`
	Rates         []priceRule      `json:"rates"`
	ProviderPools map[string]int64 `json:"provider_pools"`
	Patterns      []string         `json:"patterns"`
	Privacy       string           `json:"privacy"`
	Strategy      string           `json:"strategy"`
	Attempts      int              `json:"attempts"`
	RPM           int              `json:"rpm"`
	OutputReserve int              `json:"output_reserve"`
	WarnPct       int              `json:"warn_pct"`
	DevinEnabled  bool             `json:"devin_enabled,omitempty"`
	StatusMinutes int              `json:"status_minutes"`
	ErrorMinutes  int              `json:"error_minutes"`
	ErrorCount    int              `json:"error_count"`
	MinSamples    int              `json:"min_samples"`
	SlowMS        int              `json:"slow_ms"`

	SharedBudgets map[string]sharedBudget `json:"shared_budgets,omitempty"`

	rules  []*regexp.Regexp
	prices map[string]*rates
}

var baseline = &gatewayPolicy{Groups: []modelGroup{}, Rates: []priceRule{}, ProviderPools: map[string]int64{}, Patterns: []string{}, Privacy: "off", Strategy: "default", Attempts: 8, RPM: 60, OutputReserve: 4096, WarnPct: 80, StatusMinutes: 5, ErrorMinutes: 5, ErrorCount: 3, MinSamples: 3, SlowMS: 5000}
var groupName = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

func modelPath(s string) bool {
	id, m, ok := strings.Cut(s, "/")
	return ok && sourceFor(id).id != "" && validModelLabel(m)
}

func (p *gatewayPolicy) prepare() error {
	if p.MinSamples == 0 { // Existing settings predate measured routing.
		p.MinSamples = baseline.MinSamples
	}
	if p.CacheSeconds < 0 || p.CacheSeconds > 86400 || p.MinSamples < 1 || p.MinSamples > 100 || p.StatusMinutes < 1 || p.StatusMinutes > 43200 ||
		p.ErrorMinutes < 1 || p.ErrorMinutes > 1440 ||
		p.ErrorCount < 0 || p.ErrorCount > 100 ||
		p.SlowMS < 0 || p.SlowMS > 900000 ||
		p.WarnPct < 0 || p.WarnPct > 100 ||
		p.OutputReserve < 1 || p.OutputReserve > 1000000 ||
		p.RPM < 0 || p.RPM > 1000000 ||
		p.Attempts < 1 || p.Attempts > 8 ||
		!slices.Contains([]string{"default", "speed", "cache", "cost", "measured"}, p.Strategy) ||
		!slices.Contains([]string{"off", "mask", "block"}, p.Privacy) {
		return errors.New("정책 값의 범위를 확인하세요.")
	}
	if p.Groups == nil || p.Rates == nil || p.Patterns == nil || p.ProviderPools == nil || len(p.Patterns) > 16 {
		return errors.New("설정 목록을 확인하세요. 추가 탐지 규칙은 최대 16개입니다.")
	}
	names := map[string]bool{}
	for _, g := range p.Groups {
		if !groupName.MatchString(g.Name) || names[g.Name] || len(g.Models) == 0 {
			return errors.New("그룹 이름은 영문 소문자·숫자·밑줄·하이픈 1~64자입니다. 그룹마다 모델을 추가하고 이름 중복을 확인하세요.")
		}
		names[g.Name] = true
		seen := map[string]bool{}
		for _, s := range g.Models {
			if !modelPath(s) || seen[s] {
				return errors.New("그룹에 잘못되거나 중복된 모델이 있습니다.")
			}
			seen[s] = true
		}
		for id, c := range g.Capacity {
			if !seen[id] || !(c.Monthly > 0 && c.Monthly <= 1e9 && c.Peak >= 0 && c.Peak <= c.Monthly) {
				return errors.New("모델별 월 지원량과 피크 시간 지원량을 확인하세요.")
			}
		}
	}
	for id, n := range p.ProviderPools {
		if sourceFor(id).id == "" || n < 0 || n > 9007199254740991 {
			return errors.New("공급자별 월 토큰 총량을 확인하세요.")
		}
	}
	for name, b := range p.SharedBudgets {
		if !groupName.MatchString(name) || b.Tokens < 0 || b.Tokens > 9007199254740991 || b.USD < 0 || b.USD > 1e9 || b == (sharedBudget{}) {
			return errors.New("공유 예산 이름은 영문 소문자·숫자·밑줄·하이픈 1~64자입니다. 월 토큰이나 USD 한도를 하나 이상 지정하세요.")
		}
	}
	p.prices = map[string]*rates{}
	for _, v := range p.Rates {
		if !modelPath(v.Model) || p.prices[v.Model] != nil || min(v.Input, v.Output, v.Cached) < 0 || max(v.Input, v.Output, v.Cached) > 1e6 || v.Input+v.Output == 0 {
			return errors.New("중복 모델 또는 잘못된 단가입니다. 입력과 출력 중 하나는 0보다 커야 합니다.")
		}
		cache := v.Cached / 1e6
		p.prices[v.Model] = &rates{v.Input / 1e6, v.Output / 1e6, &cache}
	}
	p.cache = nil
	if p.CacheSeconds > 0 {
		p.cache = &responseCache{entries: make(map[[32]byte]cachedResponse)}
	}
	p.rules = nil
	for _, v := range p.Patterns {
		r, err := regexp.Compile(v)
		if len(v) > 256 || err != nil || r.MatchString("") || sensitive.MatchString(v) {
			return errors.New("추가 패턴은 빈 문자열에 일치하지 않는 256바이트 이내의 정규식이어야 합니다. 실제 비밀값은 입력하지 마세요.")
		}
		p.rules = append(p.rules, r)
	}
	return nil
}

type policyStore struct {
	webhook alertHook
	db      *sql.DB
	ledger  *ledger
	current atomic.Pointer[gatewayPolicy]
	mu      sync.Mutex
	health  map[string]providerHealth
}

func (s *policyStore) snapshot() *gatewayPolicy {
	if s != nil {
		if p := s.current.Load(); p != nil {
			return p
		}
	}
	return baseline
}
func openPolicy(db *sql.DB) (*policyStore, error) {
	s := &policyStore{db: db, health: make(map[string]providerHealth)}
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS policy(id INTEGER PRIMARY KEY CHECK(id=1), body TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS audit(at INTEGER NOT NULL,action TEXT NOT NULL,subject TEXT NOT NULL);`)
	if err != nil {
		return nil, err
	}
	var body []byte
	err = db.QueryRow("SELECT body FROM policy WHERE id=1").Scan(&body)
	if err == nil {
		var p gatewayPolicy
		if json.Unmarshal(body, &p) != nil || p.prepare() != nil {
			return nil, errors.New("invalid saved gateway policy")
		}
		s.current.Store(&p)
	} else if err != sql.ErrNoRows {
		return nil, err
	}
	s.ledger, err = newLedger(db)
	if err != nil {
		return nil, err
	}
	s.ledger.notify = s.audit
	return s, nil
}

func (s *policyStore) audit(action, id string) {
	if s == nil {
		return
	}
	s.webhook.notify(action, id, s.audit, hookClient)
	if _, err := s.db.Exec("INSERT INTO audit VALUES(?,?,?)", time.Now().UnixMilli(), action, id); err != nil {
		log.Print("audit storage write failed")
	}
}

func (s *policyStore) save(p *gatewayPolicy) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err = s.db.Exec("INSERT OR REPLACE INTO policy VALUES(1,?)", string(data)); err == nil {
		s.snapshot().cache.clear()
		s.current.Store(p)
		clear(s.health)
		s.audit("policy", "local")
	}
	return err
}

func (s *policyStore) register(m *http.ServeMux) {
	m.HandleFunc("GET /admin/webhook", s.manageHook)
	m.HandleFunc("POST /admin/webhook", s.manageHook)
	m.HandleFunc("GET /admin/policy/defaults", func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(baseline) })
	m.HandleFunc("GET /admin/policy", func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(s.snapshot()) })
	m.HandleFunc("POST /admin/policy", func(w http.ResponseWriter, r *http.Request) {
		var p gatewayPolicy
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if dec.Decode(&p) != nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "정책 형식을 확인하세요.", 400)
			return
		}
		if err := p.prepare(); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if s.save(&p) != nil {
			http.Error(w, "정책 저장 실패", 503)
			return
		}
		json.NewEncoder(w).Encode(&p)
	})
	m.HandleFunc("GET /admin/budgets/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !validClientID(id) {
			w.WriteHeader(400)
			return
		}
		v, err := s.ledger.usage(id)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		json.NewEncoder(w).Encode(v)
	})
	m.HandleFunc("GET /admin/audit", func(w http.ResponseWriter, r *http.Request) {
		rows, err := s.db.QueryContext(r.Context(), "SELECT at,action,subject FROM audit ORDER BY rowid DESC LIMIT 100")
		if err != nil {
			w.WriteHeader(503)
			return
		}
		defer rows.Close()
		items := []map[string]string{}
		for rows.Next() {
			var at int64
			var action, id string
			if rows.Scan(&at, &action, &id) != nil {
				w.WriteHeader(503)
				return
			}
			items = append(items, map[string]string{"time": time.UnixMilli(at).UTC().Format(time.RFC3339Nano), "action": action, "id": id})
		}
		if rows.Err() != nil {
			w.WriteHeader(503)
			return
		}
		json.NewEncoder(w).Encode(items)
	})
}

// Keep only the last threshold-sized window per provider. Successful high traffic
// must not evict the errors that trigger the alert.
type providerHealth struct {
	failures  []time.Time
	slowUntil time.Time
}

func (s *policyStore) observe(e event) {
	if s == nil || e.Provider == "" {
		return
	}
	p := s.snapshot()
	failed := e.Status == 429 || e.Status >= 500 || e.Status == 401 || e.Status == 402 || e.Status == 403
	slow := p.SlowMS > 0 && e.FirstMS != nil && *e.FirstMS >= int64(p.SlowMS)
	if !slow && (!failed || p.ErrorCount == 0) {
		return
	}
	now := time.Now()
	window := time.Duration(p.ErrorMinutes) * time.Minute
	s.mu.Lock()
	h := s.health[e.Provider]
	if failed && p.ErrorCount > 0 {
		h.failures = slices.DeleteFunc(h.failures, func(at time.Time) bool { return at.Before(now.Add(-window)) })
		h.failures = append(h.failures, now)
		if len(h.failures) >= p.ErrorCount {
			s.audit("장애 · 오류 누적", e.Provider)
			h.failures = nil
		}
	}
	if slow && !now.Before(h.slowUntil) {
		s.audit("지연 · 첫 응답", e.Provider)
		h.slowUntil = now.Add(window)
	}
	s.health[e.Provider] = h
	s.mu.Unlock()
}
