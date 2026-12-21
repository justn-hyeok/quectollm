package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed workbuddy-gateway/src workbuddy-gateway/package.json workbuddy-gateway/package-lock.json workbuddy-gateway/LICENSE
var workbuddyGatewayFiles embed.FS

// workbuddyGatewayBase is the OpenAI-compatible base URL of the local
// workbuddy-cli-gateway sidecar.
func workbuddyGatewayBase() string {
	base := strings.TrimSpace(os.Getenv("WORKBUDDY_GATEWAY_URL"))
	if base == "" {
		base = workbuddyDefaultBase
	}
	base = strings.TrimRight(base, "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return workbuddyDefaultBase
	}
	if u.Path == "" || u.Path == "/" {
		base += "/v1"
	}
	return base
}

func workbuddyStateDir() string {
	if dir := strings.TrimSpace(os.Getenv("WORKBUDDY_GATEWAY_STATE_DIR")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		dir, _ := os.UserConfigDir()
		return filepath.Join(dir, "QuectoLLM", "workbuddy")
	}
	return filepath.Join(home, ".workbuddy-cli-gateway")
}

func workbuddyTokenFile() string {
	if path := strings.TrimSpace(os.Getenv("WORKBUDDY_GATEWAY_TOKEN_FILE")); path != "" {
		return path
	}
	return filepath.Join(workbuddyStateDir(), "provider.token")
}

func workbuddyUpstreamKey() string {
	for _, name := range []string{"CODEBUDDY_API_KEY", "WORKBUDDY_API_KEY"} {
		if key := strings.TrimSpace(os.Getenv(name)); key != "" {
			return key
		}
	}
	data, err := os.ReadFile(filepath.Join(workbuddyStateDir(), "upstream.env"))
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "export ")
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name != "CODEBUDDY_API_KEY" && name != "WORKBUDDY_API_KEY" {
			continue
		}
		value = strings.TrimSpace(value)
		if unquoted, err := strconvUnquote(value); err == nil {
			value = unquoted
		}
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func strconvUnquote(value string) (string, error) {
	if len(value) < 2 {
		return value, nil
	}
	if (value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'') {
		return value[1 : len(value)-1], nil
	}
	return value, nil
}

func workbuddyToken() string {
	if token := strings.TrimSpace(os.Getenv("WORKBUDDY_GATEWAY_TOKEN")); len(token) >= 32 {
		return token
	}
	data, err := os.ReadFile(workbuddyTokenFile())
	if err != nil {
		return ""
	}
	token := strings.TrimSpace(string(data))
	if len(token) < 32 {
		return ""
	}
	return token
}

func writeWorkbuddyToken(path, token string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0600); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}

func newWorkbuddyToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func workbuddyOrigin() (origin, host, port string, local bool) {
	u, err := url.Parse(workbuddyGatewayBase())
	if err != nil {
		return "", "", "", false
	}
	origin = u.Scheme + "://" + u.Host
	host, port = u.Hostname(), u.Port()
	path := strings.TrimSuffix(u.Path, "/")
	if u.Scheme == "http" && (path == "" || path == "/v1") {
		switch host {
		case "127.0.0.1", "localhost", "::1":
			local = true
		}
	}
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return origin, host, port, local
}

func workbuddyHealthy(origin string) bool {
	client := http.Client{Timeout: 800 * time.Millisecond}
	res, err := client.Get(origin + "/health")
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false
	}
	var health struct {
		OK    bool  `json:"ok"`
		Ready *bool `json:"ready"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&health) != nil || !health.OK {
		return false
	}
	return health.Ready == nil || *health.Ready
}

func materializeWorkbuddyGateway(dir string) error {
	return fs.WalkDir(workbuddyGatewayFiles, "workbuddy-gateway", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(path, "workbuddy-gateway")
		rel = strings.TrimPrefix(rel, "/")
		target := filepath.Join(dir, filepath.FromSlash(rel))
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		data, err := workbuddyGatewayFiles.ReadFile(path)
		if err != nil {
			return err
		}
		if existing, err := os.ReadFile(target); err == nil && string(existing) == string(data) {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0600)
	})
}

func workbuddyGatewayDir() string {
	if dir := strings.TrimSpace(os.Getenv("WORKBUDDY_GATEWAY_DIR")); dir != "" {
		return dir
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(config, "QuectoLLM", "workbuddy-gateway")
}

func prepareWorkbuddyDir(runtime workbuddyNodeRuntime) (string, error) {
	dir := workbuddyGatewayDir()
	if dir == "" {
		return "", errors.New("cannot resolve config directory")
	}
	explicit := strings.TrimSpace(os.Getenv("WORKBUDDY_GATEWAY_DIR")) != ""
	if explicit {
		if _, err := os.Stat(filepath.Join(dir, "src", "main.mjs")); err != nil {
			return "", fmt.Errorf("WORKBUDDY_GATEWAY_DIR does not contain src/main.mjs")
		}
	} else if err := materializeWorkbuddyGateway(dir); err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "@tencent-ai", "codebuddy-code")); err == nil {
		return dir, nil
	}
	if os.Getenv("WORKBUDDY_GATEWAY_AUTO_INSTALL") == "0" {
		return "", errors.New("official CLI package is not installed (set WORKBUDDY_GATEWAY_AUTO_INSTALL=1 or run npm install)")
	}
	if runtime.Npm == "" {
		return "", errors.New("npm is required to install the official CLI package")
	}
	log.Print("workbuddy gateway: installing official CLI package (one time, may take a while)")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, runtime.Npm, "install", "--omit=optional", "--no-audit", "--no-fund")
	cmd.Dir = dir
	cmd.Env = workbuddySidecarEnv(map[string]string{"PATH": workbuddyPathWith(runtime.BinDir)})
	output, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(output))
		if len(msg) > 2000 {
			msg = msg[len(msg)-2000:]
		}
		return "", fmt.Errorf("npm install failed: %v: %s", err, msg)
	}
	return dir, nil
}

type workbuddySidecar struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
	once sync.Once
}

// workbuddySidecarGroup holds the process group of the running sidecar so the
// macOS tray can stop it when the app exits through AppKit.
var workbuddySidecarGroup atomic.Int64

func signalWorkbuddyGroup(pid int, signal syscall.Signal) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(-pid, signal) == nil
}

func (s *workbuddySidecar) stop() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		select {
		case <-s.done:
			return
		default:
		}
		pid := 0
		if s.cmd.Process != nil {
			pid = s.cmd.Process.Pid
		}
		if !signalWorkbuddyGroup(pid, syscall.SIGINT) && s.cmd.Process != nil {
			_ = s.cmd.Process.Signal(os.Interrupt)
		}
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
			if !signalWorkbuddyGroup(pid, syscall.SIGKILL) && s.cmd.Process != nil {
				_ = s.cmd.Process.Kill()
			}
			<-s.done
		}
		workbuddySidecarGroup.CompareAndSwap(int64(pid), 0)
	})
}

// workbuddySidecarEnv overrides gateway variables without leaving duplicate
// entries from the parent environment.
func workbuddySidecarEnv(overrides map[string]string) []string {
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if _, replaced := overrides[name]; !replaced && name != "WORKBUDDY_API_KEY" {
			env = append(env, entry)
		}
	}
	names := make([]string, 0, len(overrides))
	for name := range overrides {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		env = append(env, name+"="+overrides[name])
	}
	return env
}

func startWorkbuddySidecar(runtime workbuddyNodeRuntime, dir, host, port, tokenFile, token, upstreamKey string) (*workbuddySidecar, error) {
	if runtime.Node == "" {
		return nil, errors.New("node (>=22) is required for the workbuddy gateway sidecar")
	}
	if err := writeWorkbuddyToken(tokenFile, token); err != nil {
		return nil, fmt.Errorf("cannot write gateway token: %w", err)
	}
	cmd := exec.Command(runtime.Node, filepath.Join(dir, "src", "main.mjs"))
	cmd.Dir = dir
	cmd.Env = workbuddySidecarEnv(map[string]string{
		"PATH":               workbuddyPathWith(runtime.BinDir),
		"GATEWAY_HOST":       host,
		"GATEWAY_PORT":       port,
		"GATEWAY_TOKEN_FILE": tokenFile,
		"CODEBUDDY_API_KEY":  upstreamKey,
	})
	cmd.Stdout = io.Discard
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := cmd.Process.Pid
	workbuddySidecarGroup.Store(int64(pid))
	sidecar := &workbuddySidecar{cmd: cmd, done: make(chan struct{})}
	go func() {
		sidecar.err = cmd.Wait()
		workbuddySidecarGroup.CompareAndSwap(int64(pid), 0)
		close(sidecar.done)
	}()
	return sidecar, nil
}

func waitWorkbuddyReady(origin string, sidecar *workbuddySidecar, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if workbuddyHealthy(origin) {
			return nil
		}
		select {
		case <-sidecar.done:
			return fmt.Errorf("workbuddy gateway exited during startup: %v", sidecar.err)
		default:
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("workbuddy gateway did not become ready in time")
}

// prepareWorkbuddyGateway loads (or creates) the local gateway bearer token
// and starts the workbuddy-cli-gateway sidecar when it is not already running.
// The returned function stops a sidecar started by this call.
func prepareWorkbuddyGateway(c *catalogStore) func() {
	stop := func() {}
	origin, host, port, local := workbuddyOrigin()
	token := workbuddyToken()
	upstream := workbuddyUpstreamKey()
	tokenFile := workbuddyTokenFile()

	if workbuddyHealthy(origin) {
		if token == "" {
			log.Print("workbuddy gateway is running but its token is missing")
			return stop
		}
		if c != nil {
			c.saved.Store("workbuddy", token)
		}
		return stop
	}
	if token == "" && upstream == "" {
		return stop
	}
	if token == "" {
		generated, err := newWorkbuddyToken()
		if err != nil {
			log.Print("workbuddy gateway: cannot generate token")
			return stop
		}
		token = generated
	}
	if c != nil {
		c.saved.Store("workbuddy", token)
	}
	if upstream == "" {
		log.Print("workbuddy gateway is not running and CODEBUDDY_API_KEY is missing")
		return stop
	}
	if !local {
		log.Print("workbuddy gateway is not reachable at WORKBUDDY_GATEWAY_URL")
		return stop
	}
	runtime, err := resolveWorkbuddyNodeRuntime()
	if err != nil {
		log.Print("workbuddy gateway: ", err)
		return stop
	}
	dir, err := prepareWorkbuddyDir(runtime)
	if err != nil {
		log.Print("workbuddy gateway: ", err)
		return stop
	}
	sidecar, err := startWorkbuddySidecar(runtime, dir, host, port, tokenFile, token, upstream)
	if err != nil {
		log.Print("workbuddy gateway: ", err)
		return stop
	}
	if err := waitWorkbuddyReady(origin, sidecar, 25*time.Second); err != nil {
		sidecar.stop()
		log.Print("workbuddy gateway: ", err)
		return stop
	}
	return sidecar.stop
}
