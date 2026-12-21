package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
)

func TestKeyEditExpiryAndAudit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "keys.json")
	s, err := openKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	var actions, ids []string
	s.audit = func(action, id string) { actions = append(actions, action); ids = append(ids, id) }
	mux := http.NewServeMux()
	s.register(mux)
	secret := createTestKey(t, mux, `{"name":"initial","rpm":60}`)
	k, status := s.authorize(secret, true)
	if status != 200 {
		t.Fatal(status)
	}
	s.release(keyDigest(secret), k.ID)
	url := "/" + k.ID
	for _, field := range []string{`"id":"other"`, `"requests":0`, `"paused":false`, `"expires":"invalid"`, `"concurrent":-1`, `"tpm":-1`, `"daily_tokens":-1`, `"weekly_usd":-2`, `"warn_pct":101`, `"overflow":"no"`, `"strategy":"no"`, `"privacy":"no"`, `"attempts":9`, `"reserve_pct":{"go":-1}`, `"provider_tokens":{"bad":1}`, `"share_pct":{"go":100.1}`, `"share_pct":{"bad":50}`} {
		keyRequest(t, mux, "PUT", url, `{"name":"dev",`+field+`}`, 400)
	}
	keyRequest(t, mux, "PATCH", url, `{"paused":true}`, 204)
	keyRequest(t, mux, "PUT", url, `{"name":" edited ","limit":1,"concurrent":3,"tpm":100,"weekly_usd":1.5,"reserve_pct":{"go":30},"provider_tokens":{"go":200},"share_pct":{"go":25.5},"attempts":2,"strategy":"cost","privacy":"block","overflow":"free"}`, 204)
	if _, status = s.authorize(secret, false); status != 401 {
		t.Fatal("edited key unpaused")
	}
	keyRequest(t, mux, "PATCH", url, `{"paused":false}`, 204)
	saved, err := openKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	got, status := saved.authorize(secret, false)
	if status != 200 || got.ID != k.ID || got.Name != "edited" || got.Requests != 1 || got.SharePct["go"] != 25.5 || got.TPM != 100 || got.WeeklyUSD != 1.5 || got.Privacy != "block" || got.ReservePct["go"] != 30 || got.ProviderTokens["go"] != 200 {
		t.Fatal("policy or usage lost")
	}
	if _, status = saved.authorize(secret, true); status != 429 {
		t.Fatal("edit reset usage")
	}
	keyRequest(t, mux, "PUT", url, `{"name":"expired","expires":"2000-01-01T00:00:00Z"}`, 204)
	for _, post := range []bool{false, true} {
		if _, status = s.authorize(secret, post); status != 401 {
			t.Fatal("expired key accepted")
		}
	}
	keyRequest(t, mux, "DELETE", url, "", 204)
	if !slices.Equal(actions, []string{"create", "pause", "update", "resume", "update", "delete"}) {
		t.Fatal(actions)
	}
	for _, id := range ids {
		if id != k.ID {
			t.Fatal("audit ID mismatch")
		}
	}
}

func TestConcurrentKeySlots(t *testing.T) {
	s, _ := openKeys("")
	mux := http.NewServeMux()
	s.register(mux)
	secret := createTestKey(t, mux, `{"name":"stream","concurrent":1}`)
	k, _ := s.authorize(secret, false)
	entered, finish := make(chan struct{}, 1), make(chan struct{})
	api := remoteAPI(s, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.Header.Get("Test-Stream") != "" {
			entered <- struct{}{}
			<-finish
		}
		w.WriteHeader(200)
	}))
	call := func(method, path string, stream bool) int {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("X-Api-Key", secret)
		if stream {
			r.Header.Set("Test-Stream", "1")
		}
		api.ServeHTTP(w, r)
		return w.Code
	}
	done := make(chan int, 1)
	go func() { done <- call("POST", "/v1/messages", true) }()
	select {
	case <-entered:
	case code := <-done:
		t.Fatal(code)
	}
	keyRequest(t, mux, "PUT", "/"+k.ID, `{"name":"edit","concurrent":1}`, 204)
	if code := call("POST", "/v1/responses", false); code != 429 {
		t.Error(code)
	}
	if code := call("GET", "/v1/models", false); code != 200 {
		t.Error(code)
	}
	close(finish)
	if <-done != 200 || call("POST", "/v1/chat/completions", false) != 200 {
		t.Fatal("slot not returned")
	}
	if got, _ := s.authorize(secret, false); got.Requests != 2 || got.active != 0 {
		t.Fatal("invalid counters")
	}
}
