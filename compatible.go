package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Keep the public projection separate from the encrypted disk record.
type connection struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Base     string   `json:"base"`
	Models   []string `json:"models"`
	Manual   bool     `json:"manual"`
	Input    *float64 `json:"input"`
	Output   *float64 `json:"output"`
	Priority int      `json:"priority"`
	Auth     bool     `json:"auth"`
}
type savedConnection struct {
	connection
	Secret   string
	Revision string
}

var customID = regexp.MustCompile(`^custom-[a-f0-9]{24}$`)
var compatibleModel = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_./:@+-]{0,255}$`)

// Deleted providers may still be referenced by saved allowlists. Their IDs are
// never reused, so those rules remain restrictive after a restart.
func providerReference(id string) bool {
	return sourceFor(id).id != "" || customID.MatchString(id)
}

func compatibleBase(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || strings.ContainsAny(raw, "?#%\\") || sensitive.MatchString(raw) || u.EscapedPath() != u.Path || len(raw) > 1024 {
		return "", false
	}
	if u.Port() != "" {
		n, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || n == 0 {
			return "", false
		}
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	local := ip.IsLoopback() || u.Hostname() == "localhost"
	if u.Scheme != "https" && !(local && u.Scheme == "http") {
		return "", false
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if u.Path == "" {
		u.Path = "/v1"
	}
	if path.Clean(u.Path) != u.Path {
		return "", false
	}
	return u.String(), local
}

func setCredential(r *http.Request, key string, anthropic bool) {
	if anthropic {
		r.Header.Set("Anthropic-Version", "2023-06-01")
		if key != "" {
			r.Header.Set("X-Api-Key", key)
		}
	} else if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
}

func (s savedConnection) endpoint() string {
	if s.Kind == "anthropic" {
		return "messages"
	}
	return chat
}

func (s *savedConnection) discover(ctx context.Context, manual []string) string {
	client := http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	probe := func(fallback bool) (int, []byte) {
		method, ep, body := "GET", "models", ""
		if fallback {
			method, ep, body = "POST", s.endpoint(), "{}"
		}
		req, err := http.NewRequestWithContext(ctx, method, s.Base+"/"+ep, strings.NewReader(body))
		if err != nil {
			return 0, nil
		}
		setCredential(req, s.Secret, s.Kind == "anthropic")
		if fallback {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := client.Do(req)
		if err != nil {
			return 0, nil
		}
		defer res.Body.Close()
		data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20+1))
		if err != nil || len(data) > 4<<20 {
			return 0, nil
		}
		return res.StatusCode, data
	}
	status, data := probe(false)
	var result struct {
		Data  []struct{ ID string }
		Error json.RawMessage
	}
	if status == 404 || status == 405 || status == 501 {
		if len(manual) == 0 {
			return "모델 목록을 지원하지 않습니다. 모델 ID를 입력하고 다시 연결하세요."
		}
		// No model or prompt. A validation error proves reachability, not billing access.
		status, data = probe(true)
		var validation struct{ Error, Detail json.RawMessage }
		if (status == 400 || status == 422) && json.Unmarshal(data, &validation) == nil && (validation.Error != nil || validation.Detail != nil) {
			s.Models, s.Manual = manual, true
		} else if status < 300 && status != 0 {
			return "모델 경로의 검증 응답을 확인할 수 없습니다."
		}
	} else if status == 200 && json.Unmarshal(data, &result) == nil && result.Error == nil {
		for _, row := range result.Data {
			s.Models = append(s.Models, row.ID)
		}
	}
	if !s.Manual && status != 200 {
		switch {
		case status == 401 || status == 403:
			return "인증 실패 · API 키와 모델 접근 권한을 확인하세요."
		case status == 429:
			return "요청 한도 초과 · 잠시 후 다시 시도하세요."
		case status >= 300 && status < 400:
			return "리디렉션 차단 · 최종 Base URL을 직접 입력하세요."
		default:
			return "연결 실패 · API 종류, Base URL, TLS 인증서와 서버 상태를 확인하세요."
		}
	}
	if len(s.Models) == 0 || len(s.Models) > 4096 {
		return "모델 목록이 비었거나 형식 또는 크기가 올바르지 않습니다."
	}
	seen := map[string]bool{}
	for _, id := range s.Models {
		if !compatibleModel.MatchString(id) || !validModelLabel(id) || seen[id] || (s.Secret != "" && strings.Contains(id, s.Secret)) {
			return "중복되거나 안전하지 않은 모델 ID입니다."
		}
		seen[id] = true
	}
	return ""
}

type connectionStore struct {
	file string
	box  cipher.AEAD
	rows []savedConnection
}

func privateFile(name string) ([]byte, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("unsafe file permissions")
	}
	return os.ReadFile(name)
}

func openConnections(dir string) (*connectionStore, error) {
	c := &connectionStore{file: filepath.Join(dir, "connections.enc")}
	data, err := privateFile(c.file)
	fresh := errors.Is(err, os.ErrNotExist)
	if err != nil && !fresh {
		return nil, err
	}
	name := c.file + ".key"
	key, err := privateFile(name)
	if fresh && errors.Is(err, os.ErrNotExist) {
		key = make([]byte, 32)
		rand.Read(key)
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(key)
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
	} else if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	c.box, err = cipher.NewGCMWithRandomNonce(block)
	if err != nil || fresh {
		return c, err
	}
	raw, err := c.box.Open(nil, nil, data, nil)
	if err != nil || json.Unmarshal(raw, &c.rows) != nil {
		return nil, errors.New("invalid connection store")
	}
	return c, nil
}

func (c *connectionStore) save(rows []savedConnection) error {
	raw, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(c.file), ".connections-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(c.box.Seal(nil, nil, raw, nil))
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), c.file)
	}
	if err == nil {
		c.rows = rows
	}
	return err
}

func (current *catalogStore) publish(c *catalog) {
	if current.connections != nil {
		for _, s := range current.connections.rows {
			u, _ := url.Parse(s.Base)
			p := provider{ID: s.ID, Name: u.Host + " · " + s.Kind + " · " + s.ID[len(s.ID)-6:], Note: "잔여량 미확인", Models: []Target{}}
			var price *rates
			if s.Input != nil {
				price = &rates{*s.Input / 1e6, *s.Output / 1e6, nil}
			} else {
				p.Note += " · 단가 미확인"
			}
			if s.Manual {
				p.Note += " · 수동 모델, 호출 권한 미확인"
			}
			for _, id := range s.Models {
				p.Models = append(p.Models, Target{Provider: s.ID, Model: id, Base: s.Base, Key: s.Secret, Tier: 2, Endpoints: []string{s.endpoint()}, rates: price, priority: s.Priority, revision: s.Revision})
			}
			c.providers = append(c.providers, p)
		}
	}
	c.prepare()
	current.Store(c)
}

func (current *catalogStore) manageConnections(w http.ResponseWriter, r *http.Request) {
	current.refreshMu.Lock()
	defer current.refreshMu.Unlock()
	store := current.connections
	if r.Method == "GET" {
		out := []connection{}
		for _, s := range store.rows {
			out = append(out, s.connection)
		}
		json.NewEncoder(w).Encode(out)
		return
	}
	id := r.PathValue("id")
	rows := slices.Clone(store.rows)
	index := slices.IndexFunc(rows, func(s savedConnection) bool { return s.ID == id })
	if id != "" && index < 0 {
		http.Error(w, "연결을 찾을 수 없습니다.", 404)
		return
	}
	if r.Method == "DELETE" {
		rows = slices.Delete(rows, index, index+1)
	} else {
		var in struct {
			Kind, Base, Key string
			Models          []string
			Input, Output   *float64
			Priority        int
			Clear           bool
		}
		if !decodeKeyInput(w, r, &in) || (in.Kind != "openai" && in.Kind != "anthropic") || in.Priority < -10 || in.Priority > 10 || (in.Input == nil) != (in.Output == nil) || in.Input != nil && (min(*in.Input, *in.Output) < 0 || max(*in.Input, *in.Output) > 1e6 || *in.Input+*in.Output == 0) {
			http.Error(w, "종류와 우선순위, 입력·출력 단가를 확인하세요.", 400)
			return
		}
		base, local := compatibleBase(in.Base)
		if base == "" {
			http.Error(w, "HTTPS Base URL을 입력하세요. HTTP는 로컬에서만 사용할 수 있습니다.", 400)
			return
		}
		key := strings.TrimSpace(in.Key)
		if index >= 0 && key == "" && !in.Clear {
			old := rows[index]
			if old.Auth && (old.Base != base || old.Kind != in.Kind) {
				http.Error(w, "주소나 종류를 바꾸면 API 키를 다시 입력하세요.", 400)
				return
			}
			key = old.Secret
		}
		if in.Clear && key != "" || key == "" && !local || len(key) > 4096 || strings.HasPrefix(key, virtualPrefix) || strings.IndexFunc(key, func(r rune) bool { return r < 33 || r > 126 }) >= 0 || key != "" && strings.Contains(base, key) {
			http.Error(w, "API 키를 확인하세요. 로컬 서버만 키를 생략할 수 있습니다.", 400)
			return
		}
		if id == "" {
			var b [12]byte
			rand.Read(b[:])
			id = "custom-" + hex.EncodeToString(b[:])
		}
		s := savedConnection{connection: connection{ID: id, Kind: in.Kind, Base: base, Input: in.Input, Output: in.Output, Priority: in.Priority, Auth: key != ""}, Secret: key, Revision: rand.Text()}
		if msg := s.discover(r.Context(), in.Models); msg != "" {
			http.Error(w, msg, 422)
			return
		}
		if index < 0 {
			rows = append(rows, s)
		} else {
			rows[index] = s
		}
	}
	if r.Context().Err() != nil {
		return
	}
	if err := store.save(rows); err != nil {
		http.Error(w, "연결 저장 실패 · 설정 폴더 권한을 확인하세요.", 500)
		return
	}
	prev := current.Load()
	next := &catalog{freeOnly: prev.freeOnly, quotas: prev.quotas}
	for _, p := range prev.providers {
		if customID.MatchString(p.ID) {
			continue
		}
		p.Models = slices.Clone(p.Models)
		next.providers = append(next.providers, p)
	}
	current.publish(next)
	current.policy.audit("connection_"+r.Method, id)
	w.WriteHeader(204)
}

// Never render an upstream HTML page on the dashboard origin. Filter literal
// credential echoes before forwarding, measuring, capturing or caching bytes.
func protectCompatibleResponse(res *http.Response, secret string) {
	typ := strings.ToLower(strings.TrimSpace(strings.SplitN(res.Header.Get("Content-Type"), ";", 2)[0]))
	if typ != "text/event-stream" {
		typ = "application/json"
	}
	res.Header.Set("Content-Type", typ)
	if secret != "" {
		res.Body = &echoFilter{ReadCloser: res.Body, key: []byte(secret)}
	}
}

type echoFilter struct {
	io.ReadCloser
	key, pending, ready []byte
	err                 error
}

func (f *echoFilter) Read(p []byte) (int, error) {
	for len(f.ready) == 0 {
		if f.err != nil {
			return 0, f.err
		}
		n, err := f.ReadCloser.Read(p)
		f.err = err
		data := append(f.pending, p[:n]...)
		cut := len(data)
		if err == nil {
			for i := min(len(data), len(f.key)-1); i > 0; i-- {
				if bytes.Equal(data[len(data)-i:], f.key[:i]) {
					cut -= i
					break
				}
			}
		}
		// Consume complete matches even when the key has overlapping prefixes.
		if i := bytes.LastIndex(data, f.key); i >= 0 && i+len(f.key) > cut {
			cut = i + len(f.key)
		}
		f.ready = bytes.ReplaceAll(data[:cut], f.key, []byte("[redacted]"))
		f.pending = data[cut:]
	}
	n := copy(p, f.ready)
	f.ready = f.ready[n:]
	return n, nil
}
