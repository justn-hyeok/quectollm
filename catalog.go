package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Target struct {
	outage    bool
	quotaAt   time.Time
	planShare float64
	available float64
	rank      routeRank
	rates     *rates
	Provider  string   `json:"-"`
	Model     string   `json:"id"`
	Base      string   `json:"-"`
	Key       string   `json:"-"`
	Tier      int      `json:"tier"`
	Endpoints []string `json:"endpoints"`
}

type provider struct {
	QuotaChecked   time.Time              `json:"quota_checked,omitzero"`
	QuotaChanges   map[string]quotaChange `json:"quota_changes,omitempty"`
	ServiceChecked time.Time              `json:"service_checked,omitzero"`
	ServiceStale   bool                   `json:"service_stale,omitempty"`
	ServiceStatus  string                 `json:"service_status,omitempty"`
	ID             string                 `json:"id"`
	Name           string                 `json:"name"`
	Enabled        bool                   `json:"enabled"`
	Note           string                 `json:"note"`
	Models         []Target               `json:"models"`
}
type catalog struct {
	quotas         map[string][]quota
	demo, freeOnly bool
	providers      []provider
	targets        []Target
}

type catalogStore struct {
	atomic.Pointer[catalog]
	refreshMu sync.Mutex
	policy    *policyStore
	saved     sync.Map // provider ID -> key loaded from the local Keychain
}

func (current *catalogStore) credential(spec source) string {
	if key := os.Getenv(spec.env); key != "" {
		return key
	}
	if spec.alias != "" {
		if key := os.Getenv(spec.alias); key != "" {
			return key
		}
	}
	key, _ := current.saved.Load(spec.id)
	value, _ := key.(string)
	return value
}

func fetch(spec source, key string) ([]model, error) {
	if spec.id == "workbuddy" && key == "" {
		return nil, fmt.Errorf("missing gateway token")
	}
	url := strings.TrimSuffix(spec.catalogBase(), "/") + "/models"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if spec.id == "workbuddy" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	var result struct{ Data []model }
	if r.StatusCode != 200 || json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&result) != nil || len(result.Data) == 0 {
		return nil, fmt.Errorf("invalid catalog")
	}
	return result.Data, nil
}

func newCatalog() *catalog {
	c := &catalog{quotas: make(map[string][]quota)}
	for _, spec := range sources {
		c.providers = append(c.providers, provider{ID: spec.id, Name: spec.name, Note: spec.env + spec.warning, Models: []Target{}})
	}
	return c
}

func (current *catalogStore) refresh(freeOnly bool) {
	current.refreshMu.Lock()
	defer current.refreshMu.Unlock()
	c := newCatalog()
	c.freeOnly = freeOnly
	var wg sync.WaitGroup
	limits := make([][]quota, len(c.providers))
	checked := make([]time.Time, len(c.providers))
	maxAge := time.Duration(current.policy.snapshot().StatusMinutes) * time.Minute
	prev := current.Load()
	for i := range c.providers {
		p := &c.providers[i]
		spec := sources[i]
		key := current.credential(spec)
		if key == "" {
			continue
		}
		wg.Go(func() { p.ServiceStatus, p.ServiceChecked, p.ServiceStale = readServiceStatus(spec, maxAge) })
		if !freeOnly && spec.quotaURL != "" {
			wg.Go(func() {
				limits[i] = readQuota(p.ID, key)
				if len(limits[i]) > 0 {
					checked[i] = time.Now()
				}
			})
		}
		wg.Go(func() {
			rows, err := fetch(spec, key)
			note := "공식 모델 목록 · 1분 캐시"
			if err != nil {
				note = "목록 조회 실패 · 1분 뒤 재시도"
				if prev != nil && !prev.demo && i < len(prev.providers) && prev.providers[i].ID == p.ID && spec.keepPaid {
					for _, t := range prev.providers[i].Models {
						if t.Tier > 0 {
							p.Models = append(p.Models, t)
						}
					}
				}
			} else {
				dynamic(p, key, rows, time.Now())
			}
			if spec.warning != "" {
				p.Note += " · " + note
			} else {
				p.Note = note
			}
		})
	}
	wg.Wait()
	for i, q := range limits {
		p := &c.providers[i]
		if len(q) > 0 {
			c.quotas[p.ID] = q
			p.QuotaChecked = checked[i]
		}
		for j := range p.Models {
			p.Models[j].quotaAt = checked[i]
		}
		if p.ServiceStale {
			p.Note += " · 공식 상태 정보 만료"
		}
		var old provider
		if prev != nil && !prev.demo && i < len(prev.providers) && prev.providers[i].ID == p.ID {
			old = prev.providers[i]
			if len(q) > 0 && !old.QuotaChecked.IsZero() {
				p.QuotaChanges = quotaChanges(old, prev.quotas[p.ID], q, checked[i])
			}
		}
		if action := serviceTransition(old, *p); action != "" {
			current.policy.audit(action, p.ID)
		}
	}
	c.prepare()
	current.Store(c)
}
