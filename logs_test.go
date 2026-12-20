package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func logged(h http.Handler, method, path, data string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(data))
	r.Header.Set("X-Quecto-Admin", "1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestHistoryReplay(t *testing.T) {
	s, err := openLogs(":memory:", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	var current catalogStore
	current.Store(demoCatalog())
	h := current.routes("", remoteOptions{logs: s})
	res := logged(h, "POST", "/demo", "")
	id := res.Header().Get("X-Quecto-Request-ID")
	if res.Code != 200 || id == "" {
		t.Fatal(res.Code)
	}
	var a struct {
		Total                          stats
		Keys, Models, Providers, Hours []stats
	}
	w := logged(h, "GET", "/admin/analytics?key=local", "")
	if json.Unmarshal(w.Body.Bytes(), &a) != nil || len(a.Keys) != 1 || len(a.Models) != 3 || len(a.Providers) != 3 || a.Total.Requests != 1 || a.Total.Attempts != 3 || a.Total.Recovered != 1 || a.Total.CachePct == nil || *a.Total.CachePct != 60 || a.Keys[0].Top != "synthetic/syn:small:text" {
		t.Fatal(w.Body)
	}
	w = logged(h, "GET", "/admin/logs?include_keys=1&limit=1", "")
	var page struct {
		Keys   []stats
		Count  int
		Events []event
	}
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Keys) != 1 || page.Keys[0].KeyID != "local" || page.Count != 3 || len(page.Events) != 1 {
		t.Fatal("wrong page or key list")
	}
	w = logged(h, "GET", "/admin/logs/"+id, "")
	if !strings.Contains(w.Body.String(), "연결 시험") || !strings.Contains(w.Body.String(), "연결됨") {
		t.Fatal(w.Body)
	}
	for _, q := range []string{"?format=csv", "?format=jsonl", "?limit=1&offset=1", "?key=absent"} {
		w = logged(h, "GET", "/admin/logs"+q, "")
		if w.Code != 200 || strings.Contains(w.Body.String(), "연결") {
			t.Fatal(q, w.Code)
		}
	}
	for _, q := range []string{"?limit=501", "?from=bad", "?format=html", "?offset=-1"} {
		if logged(h, "GET", "/admin/logs"+q, "").Code != 400 {
			t.Fatal(q)
		}
	}
	if logged(h, "POST", "/admin/logging", `{"mode":"full","days":5}`).Code != 400 {
		t.Fatal("full allowed without keychain")
	}
	c := (&journal{store: s}).begin([]byte("in flight"))
	if logged(h, "POST", "/admin/logging", `{"mode":"metadata","days":5}`).Code != 200 {
		t.Fatal("mode")
	}
	if len(s.recent) > 0 || c.generation == s.generation || (&journal{store: s}).begin(nil) != nil {
		t.Fatal("session retained")
	}
	if strings.Contains(logged(h, "GET", "/admin/logs/"+id, "").Body.String(), "연결") {
		t.Fatal("body survived")
	}
}

func TestPrivateHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	s, err := openLogs(path, false, false)
	if err != nil {
		t.Fatal(err)
	}
	secret := make([]byte, 32)
	rand.Read(secret)
	block, _ := aes.NewCipher(secret)
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		t.Fatal(err)
	}
	s.box, s.mode = box, "full"
	j := &journal{store: s}
	c := j.begin([]byte("private prompt"))
	c.appendResponse([]byte("data: output"))
	e := event{RequestID: "one", Time: time.Now().UTC().Format(time.RFC3339Nano), KeyName: "=test", Attempt: 1}
	if err = s.insert(e, c); err != nil {
		t.Fatal(err)
	}
	var blob string
	if s.db.QueryRow("SELECT body FROM events").Scan(&blob) != nil || blob == "" || strings.Contains(blob, "private prompt") {
		t.Fatal("plaintext")
	}
	e.Time = time.Now().Add(-48 * time.Hour).Format(time.RFC3339Nano)
	e.RequestID = "two"
	if err = s.insert(e, nil); err != nil {
		t.Fatal(err)
	}
	if err = s.purge(1); err != nil {
		t.Fatal(err)
	}
	s.db.Close()
	s, err = openLogs(path, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	mux := http.NewServeMux()
	s.register(mux)
	if s.mode != "metadata" || s.days != 1 || logged(mux, "GET", "/admin/logs/two", "").Code != 404 || strings.Contains(logged(mux, "GET", "/admin/logs/one", "").Body.String(), "private prompt") {
		t.Fatal("retention or restart")
	}
	s.box = box
	if !strings.Contains(logged(mux, "GET", "/admin/logs/one", "").Body.String(), "private prompt") {
		t.Fatal("cannot decrypt")
	}
	if !strings.Contains(logged(mux, "GET", "/admin/logs?format=csv", "").Body.String(), "'=test") {
		t.Fatal("spreadsheet formula")
	}
	if _, err = s.db.Exec("UPDATE events SET body=x'00'"); err != nil || logged(mux, "GET", "/admin/logs/one", "").Code != 500 {
		t.Fatal("tampering")
	}
	keys, _ := openKeys("")
	h := localAccess("", mux, remoteAPI(keys, mux), nil)
	r := httptest.NewRequest("GET", "http://localhost/admin/logs/one", nil)
	r.Header.Set("X-Quecto-Admin", "1")
	r.Header.Set("X-Api-Key", virtualPrefix+rand.Text())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatal("virtual key reached detail")
	}
}

func TestCaptureAndPrices(t *testing.T) {
	for _, v := range []string{"Bearer " + rand.Text(), virtualPrefix + rand.Text(), `{"password":"` + rand.Text() + `"}`, `{"api_key":"` + rand.Text() + `"}`} {
		if maskBody([]byte(v)) != "[redacted]" {
			t.Fatal("unmasked field")
		}
	}
	var c capture
	c.appendResponse(make([]byte, maxUsageBytes))
	c.appendResponse([]byte("x"))
	if !c.Truncated || c.raw != nil {
		t.Fatal("unbounded response")
	}
	var m model
	if err := json.Unmarshal([]byte(`{"pricing":{"prompt":"$0.01","completion":"$0.02","input_cache_reads":"$0.005"}}`), &m); err != nil {
		t.Fatal(err)
	}
	r := newUsageReader("application/json")
	r.Feed([]byte(`{"model":"small","usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":4},"output_tokens":2}}`))
	e := event{MS: 100, Status: 200}
	e.measure(Target{Tier: 2, rates: modelRates("synthetic", m)}, r)
	if e.Actual != "small" || e.Cost == nil || *e.Cost < 0.11999 || *e.Cost > 0.12001 || !e.Estimated || *e.TPS != 20 {
		t.Fatal(e)
	}
	var a stats
	a.add(e)
	a.add(event{Status: 200, Usage: &usage{Input: 100}})
	a.add(event{Status: 200, Usage: &usage{Input: 10, CacheKnown: true}})
	a.finish()
	if *a.CachePct != 20 || a.Cost != nil {
		t.Fatal("unknown usage mixed with zero")
	}
}

func TestVirtualKeyTrace(t *testing.T) {
	s, err := openLogs(":memory:", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	keys, _ := openKeys("")
	secret := virtualPrefix + rand.Text()
	key := virtualKey{ID: "device", Name: "laptop", Owner: "tester", Project: "sample", Providers: []string{}, Models: []string{}}
	if err := keys.save(keyDigest(secret), key); err != nil {
		t.Fatal(err)
	}
	h := remoteAPI(keys, engine(func() []Target { return demoCatalog().targets }, &journal{store: s}, demoTransport{}))
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto"}`))
	r.Header.Set("X-Api-Key", secret)
	session := rand.Text()
	r.Header.Set("X-Session-Id", session)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	mux := http.NewServeMux()
	s.register(mux)
	data := logged(mux, "GET", "/admin/analytics?key=device", "").Body
	var a struct{ Keys []stats }
	if json.Unmarshal(data.Bytes(), &a) != nil || len(a.Keys) != 1 || a.Keys[0].Owner != "tester" || a.Keys[0].Project != "sample" || a.Keys[0].Requests != 1 || *a.Keys[0].Input != 1280 {
		t.Fatal("wrong attribution")
	}
	detail := logged(mux, "GET", "/admin/logs/"+w.Header().Get("X-Quecto-Request-ID"), "").Body.String()
	if strings.Contains(detail, secret) || strings.Contains(detail, session) || !strings.Contains(detail, "laptop") {
		t.Fatal("unsafe or missing metadata")
	}
}
