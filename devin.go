package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var devinSlots = make(chan struct{}, 2)
var sweID = regexp.MustCompile("^swe-[a-z0-9-]+$")

func loadDevin(p *provider) {
	p.Note = "Devin CLI 설치와 로그인을 확인하세요"
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	data, err := runDevin(ctx, "", "models", "list", "--format", "json")
	var list struct {
		Families []struct {
			Variants []struct {
				ID   string `json:"model_uid"`
				Tier string `json:"cost_tier"`
			}
		}
	}
	if err != nil || json.Unmarshal(data, &list) != nil {
		return
	}
	p.Note = "무료 SWE 모델 없음"
	for _, family := range list.Families {
		for _, m := range family.Variants {
			if m.Tier == "Free" && sweID.MatchString(m.ID) {
				p.Models = append(p.Models, Target{Provider: "devin", Model: m.ID, Base: sourceFor("devin").base, Endpoints: []string{chat}})
				p.Note = "무료 SWE · 텍스트 전용 · 동시 2건"
			}
		}
	}
}

func devinPrompt(p payload) (string, bool, bool) {
	var messages []struct {
		Role         string
		Content      *string
		ToolCalls    json.RawMessage `json:"tool_calls"`
		FunctionCall json.RawMessage `json:"function_call"`
	}
	var stream bool
	if p["tools"] != nil || p["functions"] != nil || p["response_format"] != nil ||
		(p["n"] != nil && string(p["n"]) != "1") ||
		(p["stream"] != nil && json.Unmarshal(p["stream"], &stream) != nil) ||
		json.Unmarshal(p["messages"], &messages) != nil || len(messages) == 0 {
		return "", false, false
	}
	var b strings.Builder
	b.WriteString("Answer the last message as a text-only assistant. Do not use tools.\n")
	for _, m := range messages {
		switch m.Role {
		case "user", "assistant", "system", "developer":
		default:
			return "", false, false
		}
		if m.Content == nil || m.ToolCalls != nil || m.FunctionCall != nil {
			return "", false, false
		}
		b.WriteString(m.Role + ": " + *m.Content + "\n")
	}
	return b.String(), stream, true
}

func runDevin(ctx context.Context, prompt string, args ...string) ([]byte, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	bin, err := exec.LookPath(filepath.Join(home, ".local/bin/devin"))
	if err != nil {
		bin, err = exec.LookPath("/opt/homebrew/bin/devin")
	}
	if err != nil {
		bin, err = exec.LookPath("devin")
	}
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "quecto-devin-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if prompt != "" {
		// Only the gateway's fresh private workspace receives these noninteractive settings.
		cfg := filepath.Join(dir, "config.json")
		if err = os.WriteFile(cfg, []byte(`{"permission_mode":"normal","permissions":{"deny":["read","edit","grep","glob","exec","mcp__*","Read(/**)","Write(/**)","Fetch(https://*/*)","Fetch(http://*/*)"]},"subagents_enabled":false,"read_config_from":{"agents_standard":false,"cursor":false,"windsurf":false,"claude":false,"copilot":false,"codex":false,"kiro":false,"opencode":false,"zed":false,"cloud":false},"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"exit 2"}]}]}}`), 0600); err != nil {
			return nil, err
		}
		if err = os.Mkdir(filepath.Join(dir, ".devin"), 0700); err != nil {
			return nil, err
		}
		if err = os.WriteFile(filepath.Join(dir, ".devin/hooks.v1.json"), []byte(`{"PreToolUse":[{"hooks":[{"type":"command","command":"exit 2"}]}]}`), 0600); err != nil {
			return nil, err
		}
		args = append(args, "--config", cfg, "--respect-workspace-trust", "false", "--process-model", "in-process", "--verbosity", "0", "-p")
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + home, "PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin", "LANG=en_US.UTF-8", "TMPDIR=" + dir}
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = strings.NewReader(prompt)
	var out devinOutput
	cmd.Stdout = &out
	if err = cmd.Run(); err != nil {
		return nil, err
	}
	data := bytes.TrimSpace(out.buf.Bytes())
	if len(data) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	return data, nil
}

type devinOutput struct{ buf bytes.Buffer }

func (o *devinOutput) Write(b []byte) (int, error) {
	if o.buf.Len()+len(b) > 4<<20 {
		return 0, errors.New("Devin output too large")
	}
	return o.buf.Write(b)
}

func devinCompletion(ctx context.Context, model, prompt string, stream bool) (*http.Response, error) {
	select {
	case devinSlots <- struct{}{}:
		defer func() { <-devinSlots }()
	default:
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"1"}}, Body: http.NoBody}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	data, err := runDevin(ctx, prompt, "--model", model)
	if err != nil {
		return nil, err
	}
	id := "chatcmpl-" + rand.Text()
	created := time.Now().Unix()
	msg := map[string]string{"role": "assistant", "content": string(data)}
	frame := func(kind, key string, part map[string]string, stop any) []byte {
		b, _ := json.Marshal(map[string]any{"id": id, "created": created, "model": model, "object": kind, "choices": []any{map[string]any{"index": 0, key: part, "finish_reason": stop}}})
		return b
	}
	var body bytes.Buffer
	mime := "application/json"
	if stream {
		mime = "text/event-stream"
		body.WriteString("data: ")
		body.Write(frame("chat.completion.chunk", "delta", msg, nil))
		body.WriteString("\n\ndata: ")
		body.Write(frame("chat.completion.chunk", "delta", map[string]string{}, "stop"))
		body.WriteString("\n\ndata: [DONE]\n\n")
	} else {
		body.Write(frame("chat.completion", "message", msg, "stop"))
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {mime}}, Body: io.NopCloser(&body)}, nil
}
