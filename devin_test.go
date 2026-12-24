package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDevin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("QUECTO_TEST_PRIVATE", "hidden")
	bin := filepath.Join(home, ".local/bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
set -eu
test -z "${QUECTO_TEST_PRIVATE:-}" 2>/dev/null || exit 1
if test "$1" = models; then
 echo '{"families":[{"variants":[{"model_uid":"swe-2-1","cost_tier":"Free"},{"model_uid":"swe-paid","cost_tier":"Paid"},{"model_uid":"other","cost_tier":"Free"},{"model_uid":"swe-missing"},{"model_uid":"swe-/","cost_tier":"Free"}]}]}'
 exit
fi
test "$2" = swe-2-1
grep -q 'exit 2' .devin/hooks.v1.json
grep -q '"deny"' "$4"
grep -q 'user: Reply only OK'
echo OK
`
	if err := os.WriteFile(filepath.Join(bin, "devin"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	checkDevin(t, false)
}

func TestLiveDevin(t *testing.T) {
	if os.Getenv("QUECTO_TEST_DEVIN") != "1" {
		t.Skip("uses logged-in Devin CLI")
	}
	checkDevin(t, true)
}

func checkDevin(t *testing.T, live bool) {
	var p provider
	loadDevin(&p)
	if len(p.Models) == 0 || (!live && len(p.Models) != 1) {
		t.Fatal(p.Note)
	}
	t.Log("free models", len(p.Models))
	s := policyStore{health: make(map[string]providerHealth)}
	policy := *baseline
	policy.SlowMS = 0
	policy.DevinEnabled = true
	s.current.Store(&policy)
	h := NewEngine(func() []Target { return p.Models }, &journal{policy: &s})
	ask := func(model, extra string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"Reply only OK"}]`+extra+`}`)))
		return w
	}
	const id = "devin/swe-2-1"
	if ask("auto", "").Code == 200 || ask("free", "").Code == 200 || ask(id, `,"tools":[{}]`).Code != 400 {
		t.Fatal("unexpected route")
	}
	w := ask(id, "")
	var reply struct {
		Choices []struct{ Message struct{ Content string } }
	}
	if w.Code != 200 || w.Header().Get("X-Quecto-Model") != id || json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(reply.Choices) != 1 || reply.Choices[0].Message.Content != "OK" {
		t.Fatal("chat failed", w.Code)
	}
	w = ask(id, `,"stream":true`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"content":"OK"`) || !strings.HasSuffix(w.Body.String(), "data: [DONE]\n\n") {
		t.Fatal("stream failed", w.Code)
	}
	if !live {
		groupPolicy := policy
		groupPolicy.Groups = []modelGroup{{Name: "swe", Models: []string{id}}}
		s.current.Store(&groupPolicy)
		if ask("group/swe", "").Code != 200 {
			t.Fatal("explicit group unavailable")
		}
		devinSlots <- struct{}{}
		devinSlots <- struct{}{}
		defer func() { <-devinSlots; <-devinSlots }()
		if ask(id, "").Code != 429 {
			t.Fatal("expected concurrency limit")
		}
	}
	s.current.Store(baseline)
	if ask(id, "").Code == 200 {
		t.Fatal("disabled CLI used")
	}
}
