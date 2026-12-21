package main

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"time"
)

type source struct {
	id, name, env, alias, portal, statusURL  string
	base, modelsBase, messagesBase, quotaURL string
	sessionHeader, userAgent, warning        string
	keepPaid                                 bool
}

var sources = [...]source{
	{id: "command", statusURL: "https://raw.githubusercontent.com/CommandCodeAI/commandcode-status/master/history/command-code.yml", name: "Command Code GOAT", portal: "https://commandcode.ai/docs/provider", env: "COMMAND_CODE_API_KEY", alias: "CMD_API_KEY",
		base: commandBase, quotaURL: "https://api.commandcode.ai/v1/billing/credits",
		sessionHeader: "CommandCode-Session-Id", keepPaid: true},
	{id: "go", statusURL: "https://status.opencode.ai/api/status", name: "OpenCode Go", portal: "https://opencode.ai/docs/go/", env: "OPENCODE_GO_API_KEY",
		base: goBase + "/openai/v1", modelsBase: goBase + "/v1", messagesBase: goBase + "/anthropic/v1",
		quotaURL: goBase + "/v1/usage", sessionHeader: "X-OpenCode-Session", userAgent: "QuectoLLM", keepPaid: true},
	{id: "openrouter", statusURL: "https://status.openrouter.ai/config.json", name: "OpenRouter", portal: "https://openrouter.ai/settings/keys", env: "OPENROUTER_API_KEY", base: openRouterBase},
	{id: "synthetic", statusURL: "https://status.synthetic.new/index.json", name: "Synthetic Go", portal: "https://synthetic.new/settings/api-keys", env: "SYNTHETIC_API_KEY", warning: " · 초과 사용 시 추가 과금 가능",
		base: syntheticBase, messagesBase: "https://api.synthetic.new/anthropic/v1", quotaURL: "https://api.synthetic.new/v2/quotas"},
	{id: "workbuddy", name: "WorkBuddy CLI", portal: "https://github.com/yazzang-homelab/workbuddy-cli-gateway", env: "WORKBUDDY_GATEWAY_TOKEN", warning: " · 로컬 CLI 게이트웨이",
		base: workbuddyDefaultBase},
}

func (s source) baseURL() string {
	if s.id == "workbuddy" {
		return workbuddyGatewayBase()
	}
	return s.base
}

func sourceFor(id string) source {
	for _, s := range sources {
		if s.id == id {
			return s
		}
	}
	return source{}
}

func (s source) catalogBase() string {
	if s.modelsBase != "" {
		return s.modelsBase
	}
	return s.baseURL()
}

func (t Target) endpoint(path string) string {
	base := strings.TrimSuffix(t.Base, "/")
	spec := sourceFor(t.Provider)
	if path == "messages" && base == spec.baseURL() && spec.messagesBase != "" {
		base = spec.messagesBase
	}
	return base + "/" + path
}

func (t Target) allowed(p payload) bool {
	if t.Model == "stealth/crux-alpha:free" && !time.Now().Before(cruxExpiry) {
		return false
	}
	// OpenRouter can override the selected route or add paid services.
	return t.Provider != "openrouter" || (p["models"] == nil && p["plugins"] == nil && p["preset"] == nil)
}

var cruxExpiry = time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)

const workbuddyDefaultBase = "http://127.0.0.1:18796/v1"
const commandBase = "https://api.commandcode.ai/provider/v1"
const openRouterBase = "https://openrouter.ai/api/v1"
const syntheticBase = "https://api.synthetic.new/openai/v1"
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
		Text struct {
			Input, Output struct {
				Price *float64
				Cache struct{ Read *float64 }
			}
		}
	}
}

func dynamic(p *provider, key string, rows []model, now time.Time) {
	base := sourceFor(p.ID).baseURL()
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
		t := Target{rates: modelRates(p.ID, m), Provider: p.ID, Model: m.ID, Base: base, Key: key, Tier: 2}
		if p.ID == "synthetic" {
			if !slices.Contains(m.OutputModalities, "text") || strings.HasPrefix(id, "infinite:") {
				continue
			}
			t.Endpoints = []string{chat, "messages"}
			p.Models = append(p.Models, t)
			continue
		}
		if p.ID == "workbuddy" {
			if strings.Contains(id, "image") || strings.Contains(id, "video") {
				continue
			}
			// The local gateway exposes OpenAI Chat Completions only.
			t.Endpoints = []string{chat}
			if strings.Contains(id, "flash") {
				t.Tier = 1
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
		} else if p.ID == "go" {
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
