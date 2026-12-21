package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRotationGrace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "keys.json")
	s, err := openKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	m := http.NewServeMux()
	s.register(m)
	old := createTestKey(t, m, `{"name":"rotation","concurrent":1}`)
	k, code := s.authorize(old, true)
	if code != 200 {
		t.Fatal(code)
	}
	suffix := "/" + k.ID
	rotate := func(minutes string) string {
		var out struct{ Secret string }
		body := keyRequest(t, m, "POST", suffix+"/rotate", `{"grace_minutes":`+minutes+`}`, 200)
		if json.Unmarshal([]byte(body), &out) != nil || out.Secret == "" {
			t.Fatal("rotation")
		}
		return out.Secret
	}
	for _, body := range []string{`{}`, `{"grace_minutes":-1}`, `{"grace_minutes":43201}`} {
		keyRequest(t, m, "POST", suffix+"/rotate", body, 400)
	}
	current := rotate("10")
	if _, code := s.authorize(current, true); code != 429 {
		t.Fatal("slot reset")
	}
	s.release(keyDigest(old), k.ID)
	if v, code := s.authorize(old, true); code != 200 || v.Requests != 2 {
		t.Fatal("old key charge", code)
	}
	s.release(keyDigest(old), k.ID)
	keyRequest(t, m, "PUT", suffix, `{"name":"edited","limit":2}`, 204)
	list := keyRequest(t, m, "GET", "", "", 200)
	if strings.Contains(list, keyDigest(old)) || strings.Contains(list, old) || strings.Contains(list, current) {
		t.Fatal("exposed credentials")
	}
	if s.resolve(keyDigest(old), time.Now().Add(time.Hour)) != keyDigest(old) {
		t.Fatal("expired grace")
	}
	s, err = openKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	m = http.NewServeMux()
	s.register(m)
	for _, key := range []string{current, old} {
		if v, code := s.authorize(key, false); code != 200 || v.Requests != 2 || v.ID != k.ID || v.Name != "edited" {
			t.Fatal("lost metadata after restart")
		}
		if _, code := s.authorize(key, true); code != 429 {
			t.Fatal("reset request limit")
		}
	}
	keyRequest(t, m, "DELETE", suffix+"/grace", "", 204)
	if _, code = s.authorize(old, false); code != 401 {
		t.Fatal("old still valid")
	}
	if _, code = s.authorize(current, false); code != 200 {
		t.Fatal("new revoked")
	}
	latest := rotate("0")
	if _, code = s.authorize(current, false); code != 401 {
		t.Fatal("immediate rotation")
	}
	next := rotate("1")
	keyRequest(t, m, "DELETE", suffix, "", 204)
	for _, key := range []string{latest, next} {
		if _, code = s.authorize(key, false); code != 401 {
			t.Fatal("deletion left alias")
		}
	}
}

func TestRotationRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "keys.json")
	s, err := openKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	m := http.NewServeMux()
	s.register(m)
	secret := createTestKey(t, m, `{"name":"test"}`)
	k, _ := s.authorize(secret, false)
	if err := os.Rename(filepath.Dir(path), filepath.Dir(path)+"-moved"); err != nil {
		t.Fatal(err)
	}
	keyRequest(t, m, "POST", "/"+k.ID+"/rotate", `{"grace_minutes":0}`, 503)
	if _, code := s.authorize(secret, false); code != 200 {
		t.Fatal("lost current key")
	}
}

func TestKeyIPRules(t *testing.T) {
	s, _ := openKeys("")
	m := http.NewServeMux()
	s.register(m)
	for _, body := range []string{`{"name":"bad","allowed_ips":["10.0.0.1/24"]}`, `{"name":"bad","allowed_ips":["typo"]}`, `{"name":"bad","previous_hash":"x"}`, `{"name":"bad","grace_until":"x"}`} {
		keyRequest(t, m, "POST", "", body, 400)
	}
	secret := createTestKey(t, m, `{"name":"limited","allowed_ips":["192.0.2.0/24","2001:db8::1"],"limit":1}`)
	api := remoteAPI(s, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	call := func(addr, header string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/v1/messages", nil)
		r.RemoteAddr = addr
		if header != "" {
			r.Header.Set(header, "192.0.2.1")
		}
		r.Header.Set("X-Api-Key", secret)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatal(addr, w.Code)
		}
	}
	call("", "", 403)
	call("198.51.100.1:4321", "", 403)
	call("192.0.2.1:1234", "CF-Connecting-IP", 403)
	call("198.51.100.1:1234", "X-Forwarded-For", 403)
	call("[::ffff:192.0.2.1]:1234", "", 200)
	call("[2001:db8::1]:1234", "", 429)
	if _, code := s.authorizePeer(secret, false, netip.MustParseAddr("2001:db8::1")); code != 200 {
		t.Fatal(code)
	}
}

func TestWebhookControls(t *testing.T) {
	for _, raw := range []string{"http://example.org", "https://localhost", "https://10.0.0.1/", "https://[::1]", "https://[::ffff:127.0.0.1]", "https://[64:ff9b::a00:1]", "https://169.254.169.254/", "https://host@example.org", "https://example.org:80"} {
		if validHook(raw) {
			t.Error(raw)
		}
	}
	for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "172.16.1.2:443", "100.100.100.100:443", "169.254.169.254:443"} {
		if checkHookPeer("tcp", addr, nil) == nil {
			t.Fatal(addr)
		}
	}
	if hookClient.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("redirect allowed")
	}
	log, err := openLogs(filepath.Join(t.TempDir(), "usage.db"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer log.db.Close()
	m := http.NewServeMux()
	log.policy.register(m)
	const endpoint = "https://example.org/private"
	manage := func(method, path, body string) string {
		w := httptest.NewRecorder()
		m.ServeHTTP(w, httptest.NewRequest(method, "/admin/"+path, strings.NewReader(body)))
		if w.Code != 200 || strings.Contains(w.Body.String(), endpoint) {
			t.Fatalf("unexpected %s response, status %d", path, w.Code)
		}
		return w.Body.String()
	}
	if !strings.Contains(manage("POST", "webhook", `{"url":"`+endpoint+`"}`), `"enabled":true`) {
		t.Fatal("hook disabled")
	}
	log.policy.audit("privacy_block", "local")
	for _, path := range []string{"audit", "policy", "webhook"} {
		manage("GET", path, "")
	}
	if !strings.Contains(manage("POST", "webhook", `{"url":""}`), `"enabled":false`) {
		t.Fatal("hook enabled")
	}
}

func TestHookNotification(t *testing.T) {
	h := alertHook{url: "https://example.org/private"}
	var msg map[string]string
	client := &http.Client{Transport: setupTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
		}
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	done := make(chan string, 2)
	audit := func(action, id string) { done <- action + "/" + id }
	h.notify("장애 · 오류 누적", "go", audit, client)
	select {
	case result := <-done:
		if result != "webhook_failed/go" || len(msg) != 3 || msg["provider"] != "go" || msg["event"] != "장애 · 오류 누적" || msg["time"] == "" {
			t.Fatal("invalid notification")
		}
	case <-time.After(time.Second):
		t.Fatal("no failure record")
	}
}
