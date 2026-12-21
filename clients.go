package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

const clientHelp = `quectollm [서버 옵션]                 서버 실행
quectollm status | models | quota    공급자 상태, 모델, 잔여량
quectollm usage [-from RFC3339] [-to RFC3339] [-key ID]
quectollm logs [-limit 20] [-from RFC3339] [-to RFC3339] [-key ID]
quectollm logs -f                    새 호출 기록을 한 줄씩 출력
quectollm keys list
quectollm keys create [-owner 이름] [-project 프로젝트] [-rpm 60] [-limit 0] [-providers 목록] [-models 목록] 이름
quectollm keys pause|resume|revoke ID
quectollm tunnel status
quectollm setup http://127.0.0.1:8787
quectollm mcp                        읽기 전용 MCP 서버 (stdio)
관리 주소 QUECTO_URL (기본 http://127.0.0.1:8787), 관리자 인증 QUECTO_TOKEN`

type localClient struct {
	base string
	http *http.Client
}

func newLocalClient(raw string) (*localClient, error) {
	if raw == "" {
		raw = "http://127.0.0.1:8787"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Port() == "" || (u.Path != "" && u.Path != "/") || strings.ContainsAny(raw, "?#%") || !slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname()) {
		return nil, errors.New("QUECTO_URL에는 이 기기의 HTTP 관리 주소와 포트만 사용하세요")
	}
	return &localClient{"http://" + u.Host, &http.Client{
		Transport:     &http.Transport{ResponseHeaderTimeout: 15 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *localClient) request(method, path string, body, out any) error {
	var data bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&data).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequest(method, c.base+path, &data)
	if err != nil {
		return errors.New("요청 주소를 확인하세요")
	}
	if token := os.Getenv("QUECTO_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if strings.HasPrefix(path, "/admin/") {
		req.Header.Set("X-Quecto-Admin", "1")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := *c.http
	if path != "/events" {
		client.Timeout = 30 * time.Second
	}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("QuectoLLM에 연결할 수 없습니다. QUECTO_URL과 실행 상태를 확인하세요")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("QuectoLLM HTTP %d", res.StatusCode)
	}
	if path == "/events" {
		return followEvents(res.Body, os.Stdout)
	}
	if out == nil {
		return nil
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, 16<<20))
	dec.UseNumber()
	if dec.Decode(out) != nil {
		return errors.New("QuectoLLM 응답 형식을 확인하세요")
	}
	return nil
}

// Project only scalar metadata. Captured bodies never belong in terminal logs or MCP.
func clientFields(row map[string]any, names string) map[string]any {
	out := map[string]any{}
	for name := range strings.FieldsSeq(names) {
		v, exists := row[name]
		if !exists {
			continue
		}
		switch v := v.(type) {
		case string:
			switch name {
			case "request_id", "time", "provider", "model", "actual", "requested", "endpoint", "until", "key_id", "hour", "top_model", "client", "reason":
			default:
				continue // Token counts must never contain request or response text.
			}
			if strings.Contains(v, virtualPrefix) || strings.Contains(v, "Bearer ") || strings.HasPrefix(v, "sk-") {
				continue
			}
			out[name] = v
		case nil, json.Number, bool:
			out[name] = v
		}
	}
	return out
}

func clientEvent(row map[string]any) map[string]any {
	out := clientFields(row, "request_id attempt time provider model requested actual endpoint status ms first_ms until tps key_id cost_usd estimated client reason")
	if u, ok := row["usage"].(map[string]any); ok {
		out["usage"] = clientFields(u, "input output cached cache_known cache_write reasoning")
	}
	return out
}

func followEvents(in io.Reader, out io.Writer) error {
	s := bufio.NewScanner(in)
	s.Buffer(nil, 1<<20)
	enc := json.NewEncoder(out)
	for s.Scan() {
		line, ok := strings.CutPrefix(s.Text(), "data:")
		if !ok {
			continue
		}
		var row map[string]any
		dec := json.NewDecoder(strings.NewReader(line))
		dec.UseNumber()
		if dec.Decode(&row) != nil {
			return errors.New("호출 기록 형식 오류")
		}
		if err := enc.Encode(clientEvent(row)); err != nil {
			return err
		}
	}
	return s.Err()
}

type clientFilter struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Key   string `json:"key"`
	Limit int    `json:"limit"`
}

func (f clientFilter) query(name string) (string, error) {
	params := url.Values{}
	for param, val := range map[string]string{"from": f.From, "to": f.To} {
		if val == "" {
			continue
		}
		if _, err := time.Parse(time.RFC3339, val); err != nil {
			return "", errors.New("날짜는 RFC3339 형식으로 입력하세요")
		}
		params.Set(param, val)
	}
	if f.Key != "" {
		if !validClientID(f.Key) {
			return "", errors.New("가상 키의 공개 ID를 사용하세요")
		}
		params.Set("key", f.Key)
	}
	if name == "logs" {
		if f.Limit == 0 {
			f.Limit = 20
		}
		if f.Limit < 1 || f.Limit > 500 {
			return "", errors.New("limit 범위는 1~500입니다")
		}
		params.Set("limit", strconv.Itoa(f.Limit))
	} else if f.Limit != 0 {
		return "", errors.New("limit은 logs에서 사용하세요")
	}
	if len(params) == 0 {
		return "", nil
	}
	if name != "logs" && name != "usage" {
		return "", errors.New("지원하지 않는 필터입니다")
	}
	return "?" + params.Encode(), nil
}

func validClientID(id string) bool {
	return len(id) > 0 && len(id) <= 128 && !strings.HasPrefix(id, virtualPrefix) && !strings.HasPrefix(id, "sk-") && strings.IndexFunc(id, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-' || r == '_')
	}) < 0
}

func (c *localClient) read(name string, f clientFilter) (any, error) {
	q, err := f.query(name)
	if err != nil {
		return nil, err
	}
	switch name {
	case "status", "quota":
		var state struct {
			Providers []provider
			Quotas    map[string][]quota
			Demo      bool
			FreeOnly  bool `json:"free_only"`
			Locked    []string
		}
		if err := c.request("GET", "/status", nil, &state); err != nil {
			return nil, err
		}
		if name == "quota" {
			return state.Quotas, nil
		}
		providers := map[string]any{}
		for _, p := range state.Providers {
			providers[p.ID] = map[string]any{"enabled": p.Enabled, "service_status": p.ServiceStatus, "models": len(p.Models), "locked": slices.Contains(state.Locked, p.ID)}
		}
		return map[string]any{"providers": providers, "demo": state.Demo, "free_only": state.FreeOnly}, nil
	case "models":
		var result struct{ Data []struct{ ID string } }
		if err := c.request("GET", "/v1/models", nil, &result); err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(result.Data))
		for _, m := range result.Data {
			ids = append(ids, m.ID)
		}
		return ids, nil
	case "logs":
		var result struct {
			Count  int              `json:"count"`
			Events []map[string]any `json:"events"`
		}
		if err := c.request("GET", "/admin/logs"+q, nil, &result); err != nil {
			return nil, err
		}
		for i, row := range result.Events {
			result.Events[i] = clientEvent(row)
		}
		return result, nil
	case "usage":
		var data map[string]any
		if err := c.request("GET", "/admin/analytics"+q, nil, &data); err != nil {
			return nil, err
		}
		const fields = "key_id model provider hour requests attempts success recovered input output cached cache_pct reasoning cache_write avg_ms p95_ms first_ms tps cost_usd estimated top_model"
		out := map[string]any{}
		if total, ok := data["total"].(map[string]any); ok {
			out["total"] = clientFields(total, fields)
		}
		for _, group := range []string{"keys", "models", "hours", "providers"} {
			rows, _ := data[group].([]any)
			list := make([]map[string]any, 0, len(rows))
			for _, row := range rows {
				if item, ok := row.(map[string]any); ok {
					list = append(list, clientFields(item, fields))
				}
			}
			out[group] = list
		}
		return out, nil
	}
	return nil, errors.New("지원하지 않는 도구입니다")
}

func (c *localClient) keys(args []string) (any, error) {
	if len(args) == 1 && args[0] == "list" {
		var keys []virtualKey
		err := c.request("GET", "/admin/keys", nil, &keys)
		return keys, err
	}
	if len(args) > 0 && args[0] == "create" {
		f := flag.NewFlagSet("create", flag.ContinueOnError)
		f.SetOutput(io.Discard)
		rpm := f.Int("rpm", 60, "")
		limit := f.Int64("limit", 0, "")
		owner := f.String("owner", "", "")
		project := f.String("project", "", "")
		providers := f.String("providers", "", "")
		models := f.String("models", "", "")
		if f.Parse(args[1:]) != nil || f.NArg() != 1 {
			return nil, errors.New("keys create 옵션과 이름을 확인하세요")
		}
		for _, fd := range []*os.File{os.Stdin, os.Stdout} {
			info, err := fd.Stat()
			if err != nil || info.Mode()&os.ModeCharDevice == 0 {
				return nil, errors.New("키는 대화형 터미널에서만 발급할 수 있습니다")
			}
		}
		body := map[string]any{"name": f.Arg(0), "owner": *owner, "project": *project, "rpm": *rpm, "limit": *limit}
		for k, v := range map[string]string{"providers": *providers, "models": *models} {
			if v != "" {
				body[k] = strings.Split(v, ",")
			}
		}
		var created struct {
			Secret string `json:"secret"`
		}
		err := c.request("POST", "/admin/keys", body, &created)
		return created, err
	}
	if len(args) == 2 && validClientID(args[1]) {
		path := "/admin/keys/" + args[1]
		switch args[0] {
		case "pause", "resume":
			return nil, c.request("PATCH", path, map[string]bool{"paused": args[0] == "pause"}, nil)
		case "revoke":
			return nil, c.request("DELETE", path, nil, nil)
		}
	}
	return nil, errors.New("keys list|create|pause|resume|revoke 사용법을 확인하세요")
}

func runClient(args []string) (bool, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return false, nil
	}
	if args[0] == "help" {
		fmt.Println(clientHelp)
		return true, nil
	}
	c, err := newLocalClient(os.Getenv("QUECTO_URL"))
	if err != nil {
		return true, err
	}
	defer c.http.CloseIdleConnections()
	var v any
	switch args[0] {
	case "keys":
		v, err = c.keys(args[1:])
	case "tunnel":
		if len(args) != 2 || args[1] != "status" {
			return true, errors.New("quectollm tunnel status")
		}
		var state struct {
			Mode   string `json:"mode"`
			URL    string `json:"url"`
			Origin string `json:"origin"`
		}
		err = c.request("GET", "/admin/network", nil, &state)
		v = state
	case "mcp":
		if len(args) != 1 {
			return true, errors.New("quectollm mcp")
		}
		return true, c.mcp(os.Stdin, os.Stdout)
	default:
		if slices.Equal(args, []string{"logs", "-f"}) {
			return true, c.request("GET", "/events", nil, nil)
		}
		var filters clientFilter
		f := flag.NewFlagSet("query", flag.ContinueOnError)
		f.SetOutput(io.Discard)
		f.StringVar(&filters.From, "from", "", "")
		f.StringVar(&filters.To, "to", "", "")
		f.StringVar(&filters.Key, "key", "", "")
		f.IntVar(&filters.Limit, "limit", 0, "")
		if f.Parse(args[1:]) != nil || f.NArg() != 0 {
			return true, errors.New("quectollm help로 옵션을 확인하세요")
		}
		v, err = c.read(args[0], filters)
	}
	if err != nil || v == nil {
		return true, err
	}
	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")
	return true, out.Encode(v)
}

var mcpTools = []struct{ name, description string }{
	{"status", "Local QuectoLLM provider availability"},
	{"models", "Available model IDs"},
	{"quota", "Remaining provider quotas"},
	{"usage", "Aggregate usage by key ID, provider, model and hour"},
	{"logs", "Recent request metadata without prompts or responses"},
}

func mcpSchema(name string) map[string]any {
	props := map[string]any{}
	if name == "logs" || name == "usage" {
		props["key"] = map[string]string{"type": "string", "description": "Public virtual key ID only"}
		for _, k := range []string{"from", "to"} {
			props[k] = map[string]string{"type": "string", "format": "date-time"}
		}
	}
	if name == "logs" {
		props["limit"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "default": 20}
	}
	return props
}

func (c *localClient) mcpCall(method string, params json.RawMessage) (any, int) {
	switch method {
	case "initialize":
		var init struct{ ProtocolVersion string }
		if json.Unmarshal(params, &init) != nil || init.ProtocolVersion == "" {
			return nil, -32602
		}
		version := init.ProtocolVersion
		if !slices.Contains([]string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}, version) {
			version = "2025-11-25"
		}
		return map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": struct{}{}}, "serverInfo": map[string]string{"name": "quectollm", "version": "1.0.0"}}, 0
	case "ping":
		return struct{}{}, 0
	case "tools/list":
		list := []map[string]any{}
		for _, tool := range mcpTools {
			list = append(list, map[string]any{"name": tool.name, "description": tool.description, "inputSchema": map[string]any{"type": "object", "additionalProperties": false, "properties": mcpSchema(tool.name)}, "annotations": map[string]bool{"readOnlyHint": true}})
		}
		return map[string]any{"tools": list}, 0
	case "tools/call":
		var call struct {
			Name      string
			Arguments map[string]json.RawMessage
		}
		if json.Unmarshal(params, &call) != nil || !slices.ContainsFunc(mcpTools, func(t struct{ name, description string }) bool { return t.name == call.Name }) {
			return nil, -32602
		}
		props := mcpSchema(call.Name)
		for key, raw := range call.Arguments {
			if props[key] == nil || string(raw) == "null" {
				return nil, -32602
			}
		}
		var f clientFilter
		raw, _ := json.Marshal(call.Arguments)
		if json.Unmarshal(raw, &f) != nil || (call.Arguments["limit"] != nil && f.Limit == 0) {
			return nil, -32602
		}
		if _, err := f.query(call.Name); err != nil {
			return nil, -32602
		}
		v, err := c.read(call.Name, f)
		data, _ := json.Marshal(v)
		if err != nil {
			data = []byte(err.Error())
		}
		return map[string]any{"isError": err != nil, "content": []map[string]string{{"type": "text", "text": string(data)}}}, 0
	default:
		return nil, -32601
	}
}

func (c *localClient) mcp(in io.Reader, out io.Writer) error {
	s := bufio.NewScanner(in)
	s.Buffer(nil, 1<<20)
	enc := json.NewEncoder(out)
	messages := map[int]string{-32700: "Parse error", -32600: "Invalid request", -32601: "Method not found", -32602: "Invalid params"}
	for s.Scan() {
		var req struct {
			JSONRPC string
			ID      json.RawMessage
			Method  string
			Params  json.RawMessage
		}
		var result any
		code := 0
		switch {
		case !json.Valid(s.Bytes()):
			code = -32700
		case json.Unmarshal(s.Bytes(), &req) != nil || req.JSONRPC != "2.0" || req.Method == "":
			code = -32600
			req.ID = nil
		case req.ID == nil:
			continue
		case !strings.ContainsRune(`"-0123456789`, rune(req.ID[0])):
			code = -32600
			req.ID = nil
		default:
			result, code = c.mcpCall(req.Method, req.Params)
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if code == 0 {
			reply["result"] = result
		} else {
			reply["error"] = map[string]any{"code": code, "message": messages[code]}
		}
		if err := enc.Encode(reply); err != nil {
			return err
		}
	}
	return s.Err()
}
