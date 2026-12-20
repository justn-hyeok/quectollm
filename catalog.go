package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

type Target struct {
	Provider  string   `json:"-"`
	Model     string   `json:"id"`
	Base      string   `json:"-"`
	Key       string   `json:"-"`
	Tier      int      `json:"tier"`
	Endpoints []string `json:"endpoints"`
}

func (t Target) endpoint(path string) string {
	base := strings.TrimSuffix(t.Base, "/")
	if base == syntheticBase && path == "messages" {
		base = "https://api.synthetic.new/anthropic/v1"
	}
	if base == goBase+"/openai/v1" && path == "messages" {
		base = goBase + "/anthropic/v1"
	}
	return base + "/" + path
}

type provider struct {
	env     string
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Enabled bool     `json:"enabled"`
	Note    string   `json:"note"`
	Models  []Target `json:"models"`
}
type catalog struct {
	providers []provider
	targets   []Target
}

var cruxExpiry = time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
var current atomic.Pointer[catalog]

const commandBase = "https://api.commandcode.ai/provider/v1"
const openRouterBase = "https://openrouter.ai/api/v1"
const syntheticBase = "https://api.synthetic.new/openai/v1"
const chutesBase = "https://llm.chutes.ai/v1"
const goBase = "https://opencode.ai/inference/go"
const chat = "chat/completions"

type model struct {
	ID               string                     `json:"id"`
	Type             string                     `json:"type"`
	API              map[string]json.RawMessage `json:"api"`
	Supported        []string                   `json:"supported_endpoints"`
	Go               struct{ Training bool }    `json:"go"`
	Pricing          map[string]json.RawMessage `json:"pricing"`
	OutputModalities []string                   `json:"output_modalities"`
	Architecture     struct {
		OutputModalities []string `json:"output_modalities"`
	} `json:"architecture"`
	Cost struct {
		Text struct{ Input, Output struct{ Price *float64 } }
	}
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

func paidModels(providerID string) []string {
	var ids []string
	if providerID == "openrouter" || providerID == "chutes" {
		for raw := range strings.SplitSeq(os.Getenv("QUECTO_"+strings.ToUpper(providerID)+"_MODELS"), ",") {
			if id := strings.TrimSpace(raw); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func dynamic(p *provider, key string, rows []model, now time.Time) {
	allowTraining := os.Getenv("QUECTO_ALLOW_TRAINING") == "1"
	paid := paidModels(p.ID)
models:
	for _, m := range rows {
		id := strings.ToLower(m.ID)
		if id == "" || strings.Contains(id, "claude") || strings.Contains(id, "gemini") || strings.Contains(id, "gpt") || (!allowTraining && (strings.Contains(id, "contributor") || m.Go.Training)) {
			continue
		}
		t := Target{p.ID, m.ID, commandBase, key, 2, nil}
		if p.ID == "synthetic" || p.ID == "chutes" {
			if !slices.Contains(m.OutputModalities, "text") {
				continue
			}
			if p.ID == "synthetic" {
				if strings.HasPrefix(id, "infinite:") {
					continue
				}
				t.Base = syntheticBase
				t.Endpoints = []string{chat, "messages"}
			} else {
				if !slices.Contains(paid, m.ID) {
					continue
				}
				t.Base = chutesBase
				t.Endpoints = []string{chat}
			}
			p.Models = append(p.Models, t)
			continue
		}
		if p.ID == "openrouter" {
			if !slices.Contains(m.Architecture.OutputModalities, "text") {
				continue
			}
			if id == "openrouter/free" || strings.HasSuffix(id, ":free") {
				if m.Pricing["prompt"] == nil || m.Pricing["completion"] == nil {
					continue
				}
				for _, price := range m.Pricing {
					if string(price) != `"0"` {
						continue models
					}
				}
				t.Tier = 0
			} else if !slices.Contains(paid, m.ID) {
				continue
			}
			t.Base = openRouterBase
			t.Endpoints = []string{chat}
			p.Models = append(p.Models, t)
			continue
		}
		if strings.Contains(id, "hy4-flash") || strings.Contains(id, "mimo-v2.6-flash") || strings.HasSuffix(id, "deepseek-v4.1-flash") {
			t.Tier = 1
		}
		if p.ID == "command" {
			if id == "stealth/crux-alpha:free" && !now.Before(cruxExpiry) {
				continue
			}
			if strings.HasSuffix(id, ":free") {
				t.Tier = 0
			}
			for _, ep := range m.Supported {
				switch ep {
				case "/messages", "/responses", "/chat/completions":
					t.Endpoints = append(t.Endpoints, ep[1:])
				}
			}
		} else {
			if m.Type != "chat" {
				continue
			}
			c := m.Cost.Text
			if strings.HasSuffix(id, "-free") {
				if c.Input.Price == nil || c.Output.Price == nil || *c.Input.Price != 0 || *c.Output.Price != 0 {
					continue
				}
				t.Tier = 0
			}
			t.Base = goBase + "/openai/v1"
			for _, endpoint := range []string{chat, "responses", "messages"} {
				api := m.API[strings.ReplaceAll(endpoint, "/", "-")]
				if len(api) > 0 && api[0] == '{' {
					t.Endpoints = append(t.Endpoints, endpoint)
				}
			}
		}
		if len(t.Endpoints) > 0 {
			p.Models = append(p.Models, t)
		}
	}
}

func refresh() {
	c := &catalog{providers: []provider{
		{"COMMAND_CODE_API_KEY", "command", "Command Code GOAT", false, "COMMAND_CODE_API_KEY", []Target{}},
		{"OPENCODE_GO_API_KEY", "go", "OpenCode Go", false, "OPENCODE_GO_API_KEY", []Target{}},
		{"OPENROUTER_API_KEY", "openrouter", "OpenRouter", false, "OPENROUTER_API_KEY", []Target{}},
		{"SYNTHETIC_API_KEY", "synthetic", "Synthetic Go", false, "SYNTHETIC_API_KEY · 초과 사용 시 추가 과금 가능", []Target{}},
		{"CHUTES_API_KEY", "chutes", "Chutes AI Base", false, "CHUTES_API_KEY · Base 가입 여부 확인 불가 · 사용량별 과금 가능", []Target{}},
	}}
	for i := range c.providers {
		p := &c.providers[i]
		key := os.Getenv(p.env)
		if p.ID == "command" && key == "" {
			key = os.Getenv("CMD_API_KEY")
		}
		if key == "" {
			continue
		}
		url := commandBase
		switch p.ID {
		case "go":
			url = goBase + "/v1"
		case "openrouter":
			url = openRouterBase
		case "synthetic":
			url = syntheticBase
		case "chutes":
			if len(paidModels(p.ID)) == 0 {
				p.Note += " · QUECTO_CHUTES_MODELS 필요"
				continue
			}
			url = chutesBase
		}
		rows, err := fetch(url)
		note := "공식 모델 목록 · 1분 캐시"
		if err != nil {
			note = "목록 조회 실패 · 1분 뒤 재시도"
			if prev := current.Load(); prev != nil && (p.ID == "command" || p.ID == "go") {
				for _, t := range prev.providers[i].Models {
					if t.Tier > 0 {
						p.Models = append(p.Models, t)
					}
				}
			}
		} else {
			dynamic(p, key, rows, time.Now())
		}
		if p.ID == "synthetic" || p.ID == "chutes" {
			p.Note += " · " + note
		} else {
			p.Note = note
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
	current.Store(c)
}
