package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWorkbuddyGatewayBase(t *testing.T) {
	for raw, want := range map[string]string{
		"":                                workbuddyDefaultBase,
		"http://127.0.0.1:19999":          "http://127.0.0.1:19999/v1",
		"http://127.0.0.1:19999/":         "http://127.0.0.1:19999/v1",
		"http://127.0.0.1:19999/v1/":      "http://127.0.0.1:19999/v1",
		"https://gateway.example/custom/": "https://gateway.example/custom",
		"ftp://127.0.0.1:19999":           workbuddyDefaultBase,
		"not a url":                       workbuddyDefaultBase,
	} {
		t.Setenv("WORKBUDDY_GATEWAY_URL", raw)
		if got := workbuddyGatewayBase(); got != want {
			t.Errorf("base(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestWorkbuddyCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WORKBUDDY_GATEWAY_STATE_DIR", dir)
	t.Setenv("WORKBUDDY_GATEWAY_TOKEN_FILE", "")
	t.Setenv("WORKBUDDY_GATEWAY_TOKEN", "")
	t.Setenv("CODEBUDDY_API_KEY", "")
	t.Setenv("WORKBUDDY_API_KEY", "")

	if got := workbuddyUpstreamKey(); got != "" {
		t.Fatal("unexpected upstream key")
	}
	if err := os.WriteFile(filepath.Join(dir, "upstream.env"), []byte("export WORKBUDDY_API_KEY='from-file'\n# comment\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := workbuddyUpstreamKey(); got != "from-file" {
		t.Fatal(got)
	}
	t.Setenv("CODEBUDDY_API_KEY", "from-env")
	if got := workbuddyUpstreamKey(); got != "from-env" {
		t.Fatal(got)
	}

	t.Setenv("WORKBUDDY_GATEWAY_TOKEN", "short")
	if got := workbuddyToken(); got != "" {
		t.Fatal("short token accepted")
	}
	fileToken := strings.Repeat("a", 64)
	if err := writeWorkbuddyToken(workbuddyTokenFile(), fileToken); err != nil {
		t.Fatal(err)
	}
	if got := workbuddyToken(); got != fileToken {
		t.Fatal(got)
	}
	info, err := os.Stat(workbuddyTokenFile())
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("token file permissions")
	}
	envToken := strings.Repeat("b", 64)
	t.Setenv("WORKBUDDY_GATEWAY_TOKEN", envToken)
	if got := workbuddyToken(); got != envToken {
		t.Fatal(got)
	}
}

func TestPrepareWorkbuddyGatewayExisting(t *testing.T) {
	token := rand.Text() + rand.Text()
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.Write([]byte(`{"ok":true,"ready":true}`))
		case "/v1/models":
			if r.Header.Get("Authorization") != "Bearer "+token {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"object":"list","data":[{"id":"deepseek-v4.1-flash"},{"id":"glm-5.3"},{"id":"hy-image-3.5"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	serverURL = server.URL
	t.Setenv("WORKBUDDY_GATEWAY_URL", serverURL)
	dir := t.TempDir()
	t.Setenv("WORKBUDDY_GATEWAY_STATE_DIR", dir)
	t.Setenv("WORKBUDDY_GATEWAY_TOKEN_FILE", "")
	t.Setenv("WORKBUDDY_GATEWAY_TOKEN", "")
	t.Setenv("CODEBUDDY_API_KEY", "")
	t.Setenv("WORKBUDDY_API_KEY", "")
	for _, spec := range sources {
		t.Setenv(spec.env, "")
		if spec.alias != "" {
			t.Setenv(spec.alias, "")
		}
	}
	if err := writeWorkbuddyToken(filepath.Join(dir, "provider.token"), token); err != nil {
		t.Fatal(err)
	}
	var current catalogStore
	stop := prepareWorkbuddyGateway(&current)
	defer stop()
	if got := current.credential(sourceFor("workbuddy")); got != token {
		t.Fatal("gateway token was not loaded into the catalog store")
	}
	current.refresh(false)
	c := current.Load()
	var wb *provider
	for i := range c.providers {
		if c.providers[i].ID == "workbuddy" {
			wb = &c.providers[i]
		}
	}
	if wb == nil || len(wb.Models) != 2 {
		t.Fatalf("workbuddy provider was not populated: %+v", wb)
	}
	for _, m := range wb.Models {
		if len(m.Endpoints) != 1 || m.Endpoints[0] != chat || m.Key != token {
			t.Fatal(m)
		}
		if m.Model == "deepseek-v4.1-flash" && (m.Tier != 1 || m.Base != server.URL+"/v1") {
			t.Fatal(m)
		}
		if m.Model == "glm-5.3" && m.Tier != 2 {
			t.Fatal(m)
		}
	}
}

func TestWorkbuddyOrigin(t *testing.T) {
	cases := []struct {
		url                string
		origin, host, port string
		local              bool
	}{
		{"http://127.0.0.1:18796/v1", "http://127.0.0.1:18796", "127.0.0.1", "18796", true},
		{"http://localhost:9999", "http://localhost:9999", "localhost", "9999", true},
		{"http://[::1]:9999/v1", "http://[::1]:9999", "::1", "9999", true},
		{"http://127.0.0.1:9999/custom", "http://127.0.0.1:9999", "127.0.0.1", "9999", false},
		{"https://127.0.0.1:9999/v1", "https://127.0.0.1:9999", "127.0.0.1", "9999", false},
		{"https://gateway.example", "https://gateway.example", "gateway.example", "443", false},
	}
	for _, tc := range cases {
		t.Setenv("WORKBUDDY_GATEWAY_URL", tc.url)
		origin, host, port, local := workbuddyOrigin()
		if origin != tc.origin || host != tc.host || port != tc.port || local != tc.local {
			t.Errorf("origin(%q) = %q %q %q %v, want %q %q %q %v", tc.url, origin, host, port, local, tc.origin, tc.host, tc.port, tc.local)
		}
	}
}

func TestWorkbuddySidecarEnv(t *testing.T) {
	t.Setenv("PATH", "/old/path")
	t.Setenv("GATEWAY_HOST", "old-host")
	t.Setenv("GATEWAY_PORT", "1")
	t.Setenv("WORKBUDDY_API_KEY", "leak")
	t.Setenv("QUECTO_TEST_EXTRA", "kept")
	env := workbuddySidecarEnv(map[string]string{
		"PATH":               "/runtime/bin:/old/path",
		"GATEWAY_HOST":       "127.0.0.1",
		"GATEWAY_PORT":       "18796",
		"GATEWAY_TOKEN_FILE": "/tmp/token",
		"CODEBUDDY_API_KEY":  "upstream",
	})
	for _, name := range []string{"PATH", "GATEWAY_HOST", "GATEWAY_PORT", "GATEWAY_TOKEN_FILE", "CODEBUDDY_API_KEY", "QUECTO_TEST_EXTRA"} {
		count := 0
		for _, entry := range env {
			if strings.HasPrefix(entry, name+"=") {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%s appears %d times", name, count)
		}
	}
	if !slices.Contains(env, "PATH=/runtime/bin:/old/path") || !slices.Contains(env, "GATEWAY_HOST=127.0.0.1") || !slices.Contains(env, "CODEBUDDY_API_KEY=upstream") || !slices.Contains(env, "QUECTO_TEST_EXTRA=kept") {
		t.Fatal(env)
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, "WORKBUDDY_API_KEY=") {
			t.Fatal("inherited WORKBUDDY_API_KEY leaked")
		}
	}
}

func TestMaterializeWorkbuddyGateway(t *testing.T) {
	dir := t.TempDir()
	if err := materializeWorkbuddyGateway(dir); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"package.json", "package-lock.json", "LICENSE", "src/main.mjs", "src/server.mjs"} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Error(err)
		}
	}
	info, err := os.Stat(filepath.Join(dir, "src", "main.mjs"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("file permissions", err)
	}
	info, err = os.Stat(filepath.Join(dir, "src"))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("directory permissions", err)
	}
	if err := materializeWorkbuddyGateway(dir); err != nil {
		t.Fatal("second materialize:", err)
	}
}

func TestNewWorkbuddyToken(t *testing.T) {
	token, err := newWorkbuddyToken()
	if err != nil || len(token) != 64 {
		t.Fatal(len(token), err)
	}
	if strings.Trim(token, "0123456789abcdef") != "" {
		t.Fatal(token)
	}
}

func TestWorkbuddyNodeVersionParsing(t *testing.T) {
	for raw, want := range map[string]int{
		"v26.13.1\n": 26,
		"v22.0.0":    22,
		"v9.11.2":    9,
	} {
		version, major, err := parseWorkbuddyNodeVersion(raw)
		if err != nil || major != want || version != strings.TrimSpace(raw) {
			t.Errorf("parse(%q) = %q %d %v", raw, version, major, err)
		}
	}
	if _, _, err := parseWorkbuddyNodeVersion("not-a-version"); err == nil {
		t.Fatal("invalid version accepted")
	}
}

func TestWorkbuddyPathWith(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/runtime/bin:/bin")
	if got, want := workbuddyPathWith("/runtime/bin"), "/runtime/bin:/usr/bin:/bin"; got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	t.Setenv("PATH", "")
	if got, want := workbuddyPathWith("/runtime/bin"), "/runtime/bin"; got != want {
		t.Fatalf("empty path = %q, want %q", got, want)
	}
}

func TestWorkbuddyEmbeddedNodeRuntime(t *testing.T) {
	if len(workbuddyEmbeddedNodeArchive) == 0 {
		t.Skip("no embedded node runtime for this platform")
	}
	sum := sha256.Sum256(workbuddyEmbeddedNodeArchive)
	if got := hex.EncodeToString(sum[:]); got != workbuddyEmbeddedNodeArchiveSHA256 {
		t.Fatalf("archive sha256 = %s, want %s", got, workbuddyEmbeddedNodeArchiveSHA256)
	}
	root := t.TempDir()
	target := filepath.Join(root, "node-runtime")
	marker := filepath.Join(target, ".quecto-node-runtime")
	if err := extractWorkbuddyNodeRuntime(root, target, marker, "test-marker", workbuddyEmbeddedNodeArchive, workbuddyEmbeddedNodeVersion); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(data)) != "test-marker" {
		t.Fatal("marker", string(data), err)
	}
	node := filepath.Join(target, "bin", "node")
	version, major, err := workbuddyNodeVersion(node)
	if err != nil || version != workbuddyEmbeddedNodeVersion || major < 22 {
		t.Fatal("node version", version, major, err)
	}
	output, err := exec.Command(filepath.Join(target, "bin", "npm"), "--version").Output()
	if err != nil || strings.TrimSpace(string(output)) == "" {
		t.Fatal("npm wrapper", string(output), err)
	}
}
