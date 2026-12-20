package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type payload map[string]json.RawMessage

func conversation(r *http.Request, p payload, salt []byte) string {
	for _, name := range []string{"CommandCode-Session-Id", "X-OpenCode-Session", "X-Claude-Code-Session-Id", "Session-Id", "Session_Id", "X-Session-Affinity", "X-Deepseek-Harness-Session-Id", "Agent-Session-Id", "X-Session-Id"} {
		if id := r.Header.Get(name); id != "" && len(id) <= 256 && strings.IndexFunc(id, func(r rune) bool { return r < 32 || r > 126 }) < 0 {
			return id
		}
	}
	// shortcut: identical opening turns share affinity. Send X-Session-Id for separate conversations.
	raw := p["messages"]
	if raw == nil {
		raw = p["input"]
	}
	var turns []struct {
		Role    string
		Content json.RawMessage
	}
	if json.Unmarshal(raw, &turns) == nil {
		for _, turn := range turns {
			if turn.Role == "user" {
				raw = turn.Content
				break
			}
		}
	}
	if len(raw) == 0 {
		return rand.Text()
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func (t Target) accepts(model, path string) bool {
	if t.Endpoints == nil {
		if path != "chat/completions" {
			return false
		}
	} else if !slices.Contains(t.Endpoints, path) {
		return false
	}
	switch model {
	case "auto":
		return true
	case "quality":
		return t.Tier > 0
	case "free":
		return t.Tier == 0
	default:
		return model == t.Model || model == t.Provider+"/"+t.Model
	}
}

func backoff(status int, retry string) time.Duration {
	switch status {
	case 400:
		return 0 // Request-specific, keep the model available for other prompts.
	case 401, 402, 403:
		return 5 * time.Minute
	case 429:
		if seconds, err := strconv.ParseInt(retry, 10, 32); err == nil && seconds >= 0 {
			return time.Duration(seconds) * time.Second
		}
		if date, err := http.ParseTime(retry); err == nil && time.Until(date) > 0 {
			return time.Until(date)
		}
		return time.Minute
	case 500, 502, 503, 504:
		return 15 * time.Second
	default:
		return -1
	}
}

type recorder func(Target, int, time.Duration, time.Time, *int64, *usage)

func NewEngine(targets func() []Target, log recorder) http.Handler {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 90 * time.Second
	return engine(targets, log, tr)
}

func engine(targets func() []Target, log recorder, transport http.RoundTripper) http.Handler {
	client := &http.Client{Timeout: 15 * time.Minute, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	salt := []byte(rand.Text())
	var mu sync.Mutex
	paused := map[string]time.Time{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fail := func(status int, msg string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": msg}})
		}
		path, ok := strings.CutPrefix(r.URL.Path, "/v1/")
		if !ok || !slices.Contains([]string{"chat/completions", "responses", "messages"}, path) {
			http.NotFound(w, r)
			return
		}
		if r.Method != "POST" {
			w.Header().Set("Allow", "POST")
			fail(405, "POST required")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
		if err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				fail(413, "Request exceeds 32 MiB")
			} else {
				fail(400, "Cannot read request")
			}
			return
		}
		var p payload
		var model string
		if json.Unmarshal(body, &p) != nil || json.Unmarshal(p["model"], &model) != nil || model == "" {
			fail(400, "Expected JSON object with model")
			return
		}
		list := slices.Clone(targets())
		slices.SortStableFunc(list, func(a, b Target) int {
			if model == "quality" {
				return b.Tier - a.Tier
			}
			return a.Tier - b.Tier
		})
		if model == "auto" || model == "quality" {
			// Give each provider a turn within a tier before trying its other models.
			for start := 0; start < len(list); {
				end := start + 1
				for end < len(list) && list[end].Tier == list[start].Tier {
					end++
				}
				seen := map[string]bool{}
				first, rest := []Target{}, []Target{}
				for _, t := range list[start:end] {
					if !t.accepts(model, path) || seen[t.Provider] {
						rest = append(rest, t)
						continue
					}
					seen[t.Provider] = true
					first = append(first, t)
				}
				copy(list[start:end], append(first, rest...))
				start = end
			}
		}
		session := ""
		status := 503
		blocked := map[string]bool{}
		var earliest time.Time
		matched := false
		attempts := 0
		for _, t := range list {
			if t.Model == "stealth/crux-alpha:free" && !time.Now().Before(cruxExpiry) {
				continue
			}
			if !t.accepts(model, path) || blocked[t.Provider] {
				continue
			}
			// OpenRouter can override the selected route or add paid services.
			if t.Provider == "openrouter" && (p["models"] != nil || p["plugins"] != nil || p["preset"] != nil) {
				continue
			}
			matched = true
			id := t.Provider + "/" + t.Model
			mu.Lock()
			until := paused[id]
			if paused[t.Provider].After(until) {
				until = paused[t.Provider]
			}
			mu.Unlock()
			if time.Now().Before(until) {
				if earliest.IsZero() || until.Before(earliest) {
					earliest = until
				}
				continue
			}
			if attempts >= 8 {
				break
			}
			attempts++
			p["model"], _ = json.Marshal(t.Model)
			data, _ := json.Marshal(p)
			req, err := http.NewRequestWithContext(r.Context(), "POST", t.endpoint(path), bytes.NewReader(data))
			if err != nil {
				fail(500, "Invalid provider URL")
				return
			}
			req.Header.Set("Authorization", "Bearer "+t.Key)
			req.Header.Set("Content-Type", "application/json")
			if path == "messages" {
				req.Header.Set("Anthropic-Version", "2023-06-01")
				for _, key := range []string{"Anthropic-Version", "Anthropic-Beta"} {
					if v := r.Header.Get(key); v != "" {
						req.Header.Set(key, v)
					}
				}
			}
			if t.Provider == "command" || t.Provider == "go" {
				if session == "" {
					session = conversation(r, p, salt)
				}
				if t.Provider == "go" {
					req.Header.Set("X-OpenCode-Session", session)
					req.Header.Set("User-Agent", "QuectoLLM")
				} else {
					req.Header.Set("CommandCode-Session-Id", session)
				}
			}
			t.Key = ""
			start := time.Now()
			res, err := client.Do(req)
			status = 502
			retry := ""
			if err == nil {
				status = res.StatusCode
				if status >= 200 && status < 300 {
					defer res.Body.Close()
					w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
					w.Header().Set("Cache-Control", "no-store")
					w.Header().Set("X-Quecto-Model", id)
					w.WriteHeader(status)
					// Once headers go out, a retry could duplicate tool calls.
					reader := newUsageReader(res.Header.Get("Content-Type"))
					var first *int64
					rc := http.NewResponseController(w)
					buf := make([]byte, 32<<10)
					for {
						n, readErr := res.Body.Read(buf)
						if n > 0 {
							if first == nil {
								ms := time.Since(start).Milliseconds()
								first = &ms
							}
							reader.Feed(buf[:n])
							if _, e := w.Write(buf[:n]); e != nil {
								status = 499
								break
							}
							if e := rc.Flush(); e != nil {
								status = 499
								break
							}
						}
						if readErr != nil {
							if readErr != io.EOF {
								status = 502
							}
							break
						}
					}
					if log != nil {
						log(t, status, time.Since(start), time.Time{}, first, reader.Finish())
					}
					if status == 502 {
						panic(http.ErrAbortHandler)
					}
					return
				}
				retry = res.Header.Get("Retry-After")
				res.Body.Close()
				if status >= 300 && status < 400 {
					status = 502
				}
			}
			if r.Context().Err() != nil {
				return
			}
			d := backoff(status, retry)
			until = time.Time{}
			if d > 0 {
				until = time.Now().Add(d)
				key := id
				if status == 401 || status == 402 || status == 403 {
					key = t.Provider
					blocked[t.Provider] = true
				}
				mu.Lock()
				if until.After(paused[key]) {
					paused[key] = until
				}
				mu.Unlock()
				if earliest.IsZero() || until.Before(earliest) {
					earliest = until
				}
			}
			if log != nil {
				log(t, status, time.Since(start), until, nil, nil)
			}
			if d < 0 {
				break
			}
		}
		if !matched && len(list) > 0 {
			fail(404, "No matching model for this endpoint")
			return
		}
		if !earliest.IsZero() {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(time.Until(earliest).Seconds())+1)))
		}
		fail(status, "No available route or upstream rejected request")
	})
}
