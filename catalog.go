package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

type Target struct {
	outage    bool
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
	ServiceStatus string   `json:"service_status,omitempty"`
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Enabled       bool     `json:"enabled"`
	Note          string   `json:"note"`
	Models        []Target `json:"models"`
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

func fetch(url string) ([]model, error) {
	client := http.Client{Timeout: 6 * time.Second}
	r, err := client.Get(url + "/models")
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
	for i := range c.providers {
		p := &c.providers[i]
		spec := sources[i]
		key := current.credential(spec)
		if key == "" {
			continue
		}
		wg.Go(func() { p.ServiceStatus = readServiceStatus(spec) })
		if !freeOnly && spec.quotaURL != "" {
			wg.Go(func() { limits[i] = readQuota(p.ID, key) })
		}
		wg.Go(func() {
			rows, err := fetch(spec.catalogBase())
			note := "공식 모델 목록 · 1분 캐시"
			if err != nil {
				note = "목록 조회 실패 · 1분 뒤 재시도"
				if prev := current.Load(); prev != nil && !prev.demo && i < len(prev.providers) && prev.providers[i].ID == p.ID && spec.keepPaid {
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
		if len(q) > 0 {
			c.quotas[c.providers[i].ID] = q
		}
	}
	c.prepare()
	current.Store(c)
}
