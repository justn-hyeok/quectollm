package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

type plan struct{ variable, base, model string }

var plans = map[string]plan{
	"zai":    {"ZAI_CODING_KEY", "https://api.z.ai/api/anthropic", "glm-5.3-flash"},
	"coding": {"ALIBABA_CODING_KEY", "https://coding-intl.dashscope.aliyuncs.com/apps/anthropic", "qwen3.7-plus"},
	"token":  {"ALIBABA_TOKEN_PLAN_KEY", "https://token-plan.ap-southeast-1.maas.aliyuncs.com/apps/anthropic", "auto"},
}

func direct(id string) error {
	p, ok := plans[id]
	if !ok && id != "chatgpt" {
		return fmt.Errorf("choose zai, coding, token or chatgpt")
	}
	for _, f := range []*os.File{os.Stdin, os.Stdout} {
		info, err := f.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return fmt.Errorf("interactive terminal required")
		}
	}
	key := os.Getenv(p.variable)
	if key == "" && id != "chatgpt" {
		return fmt.Errorf("set %s for direct interactive use", p.variable)
	}
	tool := "claude"
	if id == "chatgpt" {
		tool = "codex"
	}
	cmd := exec.Command(tool)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	for _, item := range os.Environ() {
		name, _, _ := strings.Cut(item, "=")
		if strings.HasPrefix(name, "ANTHROPIC_") || strings.HasPrefix(name, "CLAUDE_CODE_") || strings.HasSuffix(name, "_KEY") || strings.HasSuffix(name, "_TOKEN") {
			continue
		}
		cmd.Env = append(cmd.Env, item)
	}
	if id == "chatgpt" {
		return cmd.Run()
	}
	cmd.Env = append(cmd.Env, "ANTHROPIC_BASE_URL="+p.base, "ANTHROPIC_AUTH_TOKEN="+key, "ANTHROPIC_MODEL="+p.model, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
	for _, size := range []string{"SONNET", "OPUS", "HAIKU"} {
		cmd.Env = append(cmd.Env, "ANTHROPIC_DEFAULT_"+size+"_MODEL="+p.model)
	}
	return cmd.Run()
}
