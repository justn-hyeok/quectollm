package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func (s *keyStore) authorize(secret string, charge bool) (virtualKey, int) {
	return s.authorizePeer(secret, charge, netip.Addr{})
}

func (s *keyStore) authorizePeer(secret string, charge bool, peer netip.Addr) (virtualKey, int) {
	k, _, status := s.authorizeRequest(secret, charge, peer)
	return k, status
}

func keyRequest(t *testing.T, mux http.Handler, method, suffix, body string, want int) string {
	t.Helper()
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(method, "/admin/keys"+suffix, strings.NewReader(body)))
	if w.Code != want {
		t.Fatalf("%s keys got %d, want %d", method, w.Code, want)
	}
	return w.Body.String()
}

func createTestKey(t *testing.T, mux http.Handler, body string) string {
	t.Helper()
	var issued struct{ Secret string }
	raw := keyRequest(t, mux, "POST", "", body, 201)
	if json.Unmarshal([]byte(raw), &issued) != nil || !strings.HasPrefix(issued.Secret, virtualPrefix) {
		t.Fatal("missing issued key")
	}
	return issued.Secret
}

func TestKeyLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "keys.json")
	s, err := openKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.register(mux)
	for _, body := range []string{`{}`, `{"name":" "}`, `{"name":"a","limit":-1}`, `{"name":"a","rpm":-1}`, `{"name":"a","providers":["bad"]}`, `{"name":"a","models":[""]}`, `{"name":"a","models":["flash"]}`, `{"name":"a","models":["go/flash"],"providers":["synthetic"]}`, `{"name":"a"}{}`, `{"name":"a","other":true}`} {
		keyRequest(t, mux, "POST", "", body, 400)
	}
	secret := createTestKey(t, mux, `{"name":"dev","limit":1,"providers":["go"],"models":["go/flash"]}`)
	k, status := s.authorize(secret, false)
	if status != 200 || k.Requests != 0 || k.RPM != 60 || k.ID == "" || len(k.Providers) != 1 || len(k.Models) != 1 {
		t.Fatal("bad key metadata")
	}
	if _, status = s.authorize(secret, true); status != 200 {
		t.Fatal(status)
	}
	if _, status = s.authorize(secret, true); status != 429 {
		t.Fatal(status)
	}
	if _, status = s.authorize(secret, false); status != 200 {
		t.Fatal(status)
	}
	list := keyRequest(t, mux, "GET", "", "", 200)
	if strings.Contains(list, secret) || strings.Contains(list, keyDigest(secret)) || !strings.Contains(list, `"requests":1`) {
		t.Fatal("invalid public metadata")
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), secret) || !strings.Contains(string(data), keyDigest(secret)) {
		t.Fatal("invalid key persistence")
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("unsafe mode")
	}
	reloaded, err := openKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, status = reloaded.authorize(secret, true); status != 429 {
		t.Fatal("lost usage")
	}
	suffix := "/" + k.ID
	keyRequest(t, mux, "PATCH", suffix, `{}`, 400)
	keyRequest(t, mux, "PATCH", suffix, `{"paused":true}`, 204)
	if _, status = s.authorize(secret, false); status != 401 {
		t.Fatal("paused accepted")
	}
	keyRequest(t, mux, "PATCH", suffix, `{"paused":false}`, 204)
	if _, status = s.authorize(secret, false); status != 200 {
		t.Fatal("resume failed")
	}
	keyRequest(t, mux, "DELETE", suffix, "", 204)
	if _, status = s.authorize(secret, false); status != 401 {
		t.Fatal("deleted accepted")
	}
	keyRequest(t, mux, "DELETE", suffix, "", 404)
}

func TestKeyLimitConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "keys.json")
	s, err := openKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.register(mux)
	secret := createTestKey(t, mux, `{"name":"dev","rpm":0,"limit":3}`)
	var wg sync.WaitGroup
	var accepted atomic.Int32
	for range 20 {
		wg.Go(func() {
			if _, status := s.authorize(secret, true); status == 200 {
				accepted.Add(1)
			} else if status != 429 {
				t.Error(status)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 3 {
		t.Fatal("limit bypassed")
	}
	reloaded, err := openKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	if k, status := reloaded.authorize(secret, false); status != 200 || k.Requests != 3 {
		t.Fatal("batch usage not persisted")
	}
}

func TestKeyWriteFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "keys.json")
	s, err := openKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.register(mux)
	secret := createTestKey(t, mux, `{"name":"dev","rpm":1}`)
	if err := os.Rename(filepath.Dir(path), filepath.Dir(path)+"-moved"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if _, status := s.authorize(secret, true); status != 503 {
				t.Error(status)
			}
		})
	}
	wg.Wait()
	if k, status := s.authorize(secret, false); status != 200 || k.Requests != 0 {
		t.Fatal("failed write changed counter")
	}
}

func TestKeyRenameFailureCleansTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	s, _ := openKeys("")
	s.path = filepath.Join(dir, "keys.json")
	if err := os.Mkdir(s.path, 0700); err != nil {
		t.Fatal(err)
	}
	if s.write() == nil {
		t.Fatal("renamed over a directory")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 || files[0].Name() != "keys.json" {
		t.Fatal("temporary key file left behind", err)
	}
}

func TestKeyRPM(t *testing.T) {
	s, _ := openKeys("")
	mux := http.NewServeMux()
	s.register(mux)
	secret := createTestKey(t, mux, `{"name":"dev","rpm":1}`)
	if _, status := s.authorize("unknown", false); status != 401 {
		t.Fatal(status)
	}
	// Allow a minute boundary between adjacent requests.
	for i := 0; i < 3; i++ {
		_, status := s.authorize(secret, true)
		if i > 0 && status == 429 {
			return
		}
		if status != 200 {
			t.Fatal(status)
		}
	}
	t.Fatal("RPM limit bypassed")
}
