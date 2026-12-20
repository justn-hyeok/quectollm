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

type plan struct {
	variable, base, model string
	name, poolEnv, openAI string
	endpoints             []string
}

var plans = map[string]plan{
	"zai":    {"ZAI_CODING_KEY", "https://api.z.ai/api/anthropic", "glm-5.3-flash", "Z.AI Coding", "QUECTO_ZAI_CODING_MODELS", "https://api.z.ai/api/coding/paas/v4", []string{chat, "messages"}},
	"coding": {"ALIBABA_CODING_KEY", "https://coding-intl.dashscope.aliyuncs.com/apps/anthropic", "qwen3.7-plus", "Alibaba Coding", "QUECTO_ALIBABA_CODING_MODELS", "https://coding-intl.dashscope.aliyuncs.com/v1", []string{chat, "messages"}},
	"token":  {"ALIBABA_TOKEN_PLAN_KEY", "https://token-plan.ap-southeast-1.maas.aliyuncs.com/apps/anthropic", "auto", "Alibaba Token", "QUECTO_ALIBABA_TOKEN_MODELS", "https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1", []string{chat, "messages", "responses"}},
}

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
	if id, ok := strings.CutPrefix(t.Provider, "plan-"); ok && path == "messages" {
		spec := plans[id]
		base = spec.base + "/v1"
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
const goBase = "https://opencode.ai/inference/go"
const chat = "chat/completions"

type model struct {
	ID           string                     `json:"id"`
	Type         string                     `json:"type"`
	API          map[string]json.RawMessage `json:"api"`
	Supported    []string                   `json:"supported_endpoints"`
	Go           struct{ Training bool }    `json:"go"`
	Pricing      map[string]json.RawMessage `json:"pricing"`
	Architecture struct {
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

func dynamic(p *provider, key string, rows []model, now time.Time) {
	allowTraining := os.Getenv("QUECTO_ALLOW_TRAINING") == "1"
	var paid []string
	if p.ID == "openrouter" {
		for id := range strings.SplitSeq(os.Getenv("QUECTO_OPENROUTER_MODELS"), ",") {
			paid = append(paid, strings.TrimSpace(id))
		}
	}
models:
	for _, m := range rows {
		id := strings.ToLower(m.ID)
		if id == "" || strings.Contains(id, "claude") || strings.Contains(id, "gemini") || strings.Contains(id, "gpt") || (!allowTraining && (strings.Contains(id, "contributor") || m.Go.Training)) {
			continue
		}
		t := Target{p.ID, m.ID, commandBase, key, 2, nil}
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
		{"ZAI_API_KEY", "zai", "Z.AI", false, "무료 Flash API · 구독은 direct zai", []Target{}},
		{"DASHSCOPE_API_KEY", "alibaba", "Alibaba", false, "일반 API 별도 과금 · 구독은 direct coding / token", []Target{}},
		{"OPENROUTER_API_KEY", "openrouter", "OpenRouter", false, "OPENROUTER_API_KEY", []Target{}},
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
		switch p.ID {
		case "command", "go", "openrouter":
			url := commandBase
			if p.ID == "go" {
				url = goBase + "/v1"
			} else if p.ID == "openrouter" {
				url = openRouterBase
			}
			rows, err := fetch(url)
			if err != nil {
				p.Note = "목록 조회 실패 · 1분 뒤 재시도"
				if prev := current.Load(); prev != nil && p.ID != "openrouter" {
					for _, t := range prev.providers[i].Models {
						if t.Tier > 0 {
							p.Models = append(p.Models, t)
						}
					}
				}
			} else {
				dynamic(p, key, rows, time.Now())
				p.Note = "공식 모델 목록 · 1분 캐시"
			}
		case "zai":
			for _, id := range []string{"glm-4.7-flash", "glm-4.5-flash"} {
				p.Models = append(p.Models, Target{p.ID, id, "https://api.z.ai/api/paas/v4", key, 0, []string{chat}})
			}
		case "alibaba":
			if strings.HasPrefix(key, "sk-sp-") || os.Getenv("QUECTO_ALLOW_PAYG") != "1" {
				p.Note = "일반 API 키와 QUECTO_ALLOW_PAYG=1 필요"
				continue
			}
			for _, id := range []string{"qwen-plus", "qwen-max"} {
				p.Models = append(p.Models, Target{p.ID, id, "https://dashscope-intl.aliyuncs.com/compatible-mode/v1", key, 2, []string{chat}})
			}
		}
		p.Enabled = len(p.Models) > 0
	}
	for _, id := range []string{"zai", "coding", "token"} {
		spec := plans[id]
		selection := os.Getenv(spec.poolEnv)
		if strings.TrimSpace(selection) == "" {
			continue
		}
		p := provider{ID: "plan-" + id, Name: spec.name, Note: "비공식 구독 풀 · 이용 제한 가능", Models: []Target{}}
		key := os.Getenv(spec.variable)
		if key == "" {
			p.Note = spec.variable + " 필요"
		} else {
			seen := []string{}
			for _, raw := range strings.Split(selection, ",") {
				name := strings.TrimSpace(raw)
				if name == "" || strings.ContainsAny(name, " \t\r\n") || slices.Contains(seen, name) {
					continue
				}
				seen = append(seen, name)
				p.Models = append(p.Models, Target{p.ID, name, spec.openAI, key, 2, spec.endpoints})
			}
		}
		p.Enabled = len(p.Models) > 0
		c.providers = append(c.providers, p)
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
