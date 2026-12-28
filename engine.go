package main

import (
	"bytes"
	"context"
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
	raw = openingContent(raw)
	if len(raw) == 0 {
		return rand.Text()
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func NewEngine(targets func() []Target, log *journal) http.Handler {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 90 * time.Second
	tr.MaxIdleConnsPerHost = 128
	tr.MaxIdleConns = 256
	tr.IdleConnTimeout = 30 * time.Second
	return engine(targets, log, idleTransport{tr, 5 * time.Minute})
}

// Cancel an upstream request that makes no progress for limit, however long it has run.
type idleTransport struct {
	http.RoundTripper
	limit time.Duration
}

type idleBody struct {
	io.ReadCloser
	timer  *time.Timer
	limit  time.Duration
	cancel context.CancelFunc
}

func (t idleTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(r.Context())
	timer := time.AfterFunc(t.limit, cancel)
	res, err := t.RoundTripper.RoundTrip(r.WithContext(ctx))
	if err != nil {
		timer.Stop()
		cancel()
		return nil, err
	}
	res.Body = &idleBody{res.Body, timer, t.limit, cancel}
	return res, nil
}

func (b *idleBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.limit)
	return b.ReadCloser.Read(p)
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	b.cancel()
	return b.ReadCloser.Close()
}

func engine(targets func() []Target, log *journal, transport http.RoundTripper) http.Handler {
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	salt := []byte(rand.Text())
	var mu sync.Mutex
	paused := map[string]time.Time{}
	cooldown := func(t Target) time.Time {
		mu.Lock()
		defer mu.Unlock()
		until := paused[t.Provider+t.revision+"/"+t.Model]
		if paused[t.Provider+t.revision].After(until) {
			return paused[t.Provider+t.revision]
		}
		return until
	}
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
		const maxRequest = 32 << 20
		if r.ContentLength > maxRequest {
			fail(413, "Request exceeds 32 MiB")
			return
		}
		// Bound the eager allocation even if a client only sends headers.
		var buf bytes.Buffer
		buf.Grow(int(min(max(r.ContentLength, 0), 1<<20)) + bytes.MinRead)
		_, err := buf.ReadFrom(http.MaxBytesReader(w, r.Body, maxRequest))
		if err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				fail(413, "Request exceeds 32 MiB")
			} else {
				fail(400, "Cannot read request")
			}
			return
		}
		body := buf.Bytes()
		parsed, ok := parseRequest(body)
		if !ok {
			fail(400, "Expected JSON object with model")
			return
		}
		var store *policyStore
		if log != nil {
			store = log.policy
		}
		policy := store.snapshot()
		key, _ := r.Context().Value(keyScope{}).(virtualKey)
		key = policy.effective(key)
		subject := key.ID
		if subject == "" {
			subject = "local"
		}
		cleaned, changed := policy.protect(body, key.Privacy)
		if changed {
			if cleaned == nil {
				store.audit("privacy_block", subject)
				fail(403, "Request blocked by privacy policy")
				return
			}
			body = cleaned
			parsed, ok = parseRequest(body)
			if !ok {
				fail(400, "Invalid masked request")
				return
			}
			store.audit("privacy_mask", subject)
		}
		p, model := parsed.fields, parsed.model
		est, valid := policy.estimate(body, p)
		if !valid {
			fail(400, "Invalid output token count")
			return
		}
		all := scopedTargets(r, targets())
		adaptive := model == "auto" || model == "quality" || strings.HasPrefix(model, "group/")
		session := conversation(r, p, salt)
		trace := newTrace(r, model, path, session, salt)
		list := policy.candidates(all, model, path, log, key, est, trace.Session)
		if adaptive || model == "free" {
			defer releaseCandidates(list)
		}
		w.Header().Set("X-Quecto-Request-ID", trace.RequestID)
		cap := log.begin(body)
		cacheable := key.ID != "" && !changed && policy.cacheable(r, body)
		reason := "지정 모델"
		if adaptive || model == "free" {
			reason = trace.Requested + " · 우선순위"
		}

		preferred, _ := r.Context().Value(scheduledProvider{}).(string)
		if preferred != "" && adaptive {
			for i, t := range list {
				if t.Provider == preferred && !t.outage && t.allowed(p) && !time.Now().Before(cooldown(t)) {
					copy(list[1:i+1], list[:i])
					list[0] = t
					break
				}
			}
		}

		status := 503
		var detail, rejected []byte
		blocked := map[string]bool{}
		var earliest time.Time
		matched := false
		attempts := 0
		type budgetScope struct {
			provider string
			free     bool
		}
		denied := map[budgetScope]float64{}

		for _, t := range list {
			var prompt string
			var stream bool
			if t.Provider == "devin" {
				if !policy.DevinEnabled || (model != "devin/"+t.Model && !strings.HasPrefix(model, "group/")) {
					continue
				}
				var valid bool
				prompt, stream, valid = devinPrompt(p)
				if !valid {
					if adaptive {
						continue
					}
					fail(400, "Devin CLI supports one text chat without tools or structured output")
					return
				}
			}
			// A bad request must not spend money on another provider.
			if rejected != nil && t.Tier > 0 {
				continue
			}
			if blocked[t.Provider] || !t.allowed(p) {
				continue
			}
			matched = true
			id := t.Provider + "/" + t.Model
			until := cooldown(t)
			if time.Now().Before(until) {
				if earliest.IsZero() || until.Before(earliest) {
					earliest = until
				}
				continue
			}
			if attempts >= key.Attempts {
				break
			}

			scope := budgetScope{t.Provider, t.Tier == 0}
			if _, limited := key.ModelLimits[id]; limited {
				scope.provider = id
			}
			price := est.price(t)
			if rejected, ok := denied[scope]; ok && price >= rejected {
				continue
			}
			settle, decision := store.hold(policy, key, t, est)
			if decision == 503 {
				fail(503, "Budget storage unavailable")
				return
			}
			if decision != 200 {
				denied[scope] = price
				continue
			}
			if adaptive || (model == "free" && t.outage) {
				if attempts == 0 && t.Provider == preferred && !t.outage {
					reason = model + " · 시간대 우선"
				} else if info := t.rankReason(); info != "" {
					if attempts == 0 {
						reason = model
					}
					reason += " · " + info
				}
			}
			if key.Strategy != "default" && adaptive {
				reason += " · " + key.Strategy
			}
			trace.Attempt, trace.Tier = attempts+1, t.Tier
			trace.Provider, trace.Model, trace.Reason = t.Provider, t.Model, reason
			var remember func([]byte)
			if cacheable {
				cacheTrace := trace
				cacheTrace.Provider += t.revision
				id := cacheKey(cacheTrace, body)
				if hit := policy.cache.lookup(id); hit != nil {
					if settle != nil {
						settle(0, 0)
					}
					trace.CacheHit = true
					trace.Reason = "로컬 응답 캐시"
					trace.Cost = new(float64)
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Cache-Control", "no-store")
					w.Header().Set("X-Quecto-Model", t.Provider+"/"+t.Model)
					w.Header().Set("X-Quecto-Cache", "HIT")
					cap.appendResponse(hit)
					code := 200
					start := time.Now()
					if _, err := w.Write(hit); err != nil {
						code = 499
					}
					trace.finish(log, cap, code, start, time.Time{})
					return
				}
				remember = func(data []byte) { policy.remember(id, data) }
			}
			data, size := parsed.withModel(t.Model)
			req, err := http.NewRequestWithContext(r.Context(), "POST", t.endpoint(path), data)
			if err != nil {
				if settle != nil {
					settle(0, 0)
				}
				fail(500, "Invalid provider URL")
				return
			}
			req.ContentLength = size
			setCredential(req, t.Key, t.revision != "" && path == "messages")
			req.Header.Set("Content-Type", "application/json")
			if path == "messages" {
				req.Header.Set("Anthropic-Version", "2023-06-01")
				for _, key := range []string{"Anthropic-Version", "Anthropic-Beta"} {
					if v := r.Header.Get(key); v != "" {
						req.Header.Set(key, v)
					}
				}
			}
			spec := sourceFor(t.Provider)
			if spec.sessionHeader != "" {
				req.Header.Set(spec.sessionHeader, session)
			}
			if spec.userAgent != "" {
				req.Header.Set("User-Agent", spec.userAgent)
			}
			attempts++
			secret := t.Key
			t.Key = ""
			start := time.Now()
			var res *http.Response
			if t.Provider == "devin" {
				res, err = devinCompletion(r.Context(), t.Model, prompt, stream)
			} else {
				res, err = client.Do(req)
			}
			status, detail = 502, nil
			retry := ""
			if err == nil {
				status = res.StatusCode
				if status >= 200 && status < 300 {
					if t.revision != "" {
						protectCompatibleResponse(res, secret)
					}
					forwardResponse(w, res, t, start, log, trace, cap, settle, remember)
					return
				}
				retry = res.Header.Get("Retry-After")
				if status < 400 {
					status = 502
				} else {
					if t.revision != "" {
						detail = []byte(`{"error":{"message":"Compatible provider rejected request"}}`)
					} else {
						detail = providerError(res.Body, secret)
					}
				}
				res.Body.Close()
				if status == 400 {
					rejected = detail
				}
			}
			if settle != nil {
				if err == nil {
					settle(0, 0)
				} else {
					settle(-1, -1)
				}
			}
			if r.Context().Err() != nil {
				trace.finish(log, cap, 499, start, time.Time{})
				return
			}
			d := backoff(status, retry)
			until = time.Time{}
			if d > 0 {
				until = time.Now().Add(d)
				key := t.Provider + t.revision + "/" + t.Model
				if status == 401 || status == 402 || status == 403 {
					key = t.Provider + t.revision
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
			trace.finish(log, cap, status, start, until)
			reason = "HTTP " + strconv.Itoa(status) + " 이후 전환"
			if d < 0 {
				break
			}
		}
		if len(denied) > 0 && attempts == 0 {
			store.audit("budget_blocked", key.ID)
			fail(429, "No route within budget, price or provider reserve")
			return
		}
		if !matched && len(all) > 0 {
			fail(404, "No matching model for this endpoint")
			return
		}
		if rejected != nil {
			status, detail = 400, rejected
		} else if !earliest.IsZero() {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(time.Until(earliest).Seconds())+1)))
		}
		if detail == nil {
			fail(status, noRoute)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(detail)
	})
}

const noRoute = "No available route or upstream rejected request"

// Always return JSON. Provider HTML would run on the dashboard's origin.
func providerError(body io.ReadCloser, key string) []byte {
	// A stalled error body must not hold up the next candidate.
	defer time.AfterFunc(5*time.Second, func() { body.Close() }).Stop()
	data, _ := io.ReadAll(io.LimitReader(body, 64<<10))
	if key != "" {
		data = bytes.ReplaceAll(data, []byte(key), []byte("[redacted]"))
	}
	var fields payload
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		text := strings.TrimSpace(string(data))
		if text == "" {
			text = noRoute
		}
		data, _ = json.Marshal(map[string]any{"error": map[string]string{"message": text}})
	}
	data, _ = new(gatewayPolicy).protect(data, "mask")
	return data
}

var streamBuffers = sync.Pool{New: func() any { return new([32 << 10]byte) }}

// Once headers go out, a retry could duplicate tool calls.
func forwardResponse(w http.ResponseWriter, res *http.Response, t Target, start time.Time, log *journal, trace event, cap *capture, settle func(int64, float64), remember func([]byte)) {
	status := res.StatusCode
	defer res.Body.Close()
	w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Quecto-Model", t.Provider+"/"+t.Model)
	if remember != nil {
		w.Header().Set("X-Quecto-Cache", "MISS")
	}
	w.WriteHeader(status)
	reader := newUsageReader(res.Header.Get("Content-Type"))
	var first *int64
	rc := http.NewResponseController(w)
	buf := streamBuffers.Get().(*[32 << 10]byte)
	defer func() { clear(buf[:]); streamBuffers.Put(buf) }()
	for {
		n, readErr := res.Body.Read(buf[:])
		if n > 0 {
			if first == nil {
				ms := time.Since(start).Milliseconds()
				first = &ms
			}
			_, writeErr := w.Write(buf[:n])
			if writeErr == nil {
				writeErr = rc.Flush()
			}
			// Account for bytes received even if the client disconnected.
			reader.Feed(buf[:n])
			cap.appendResponse(buf[:n])
			if writeErr != nil {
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
		trace.FirstMS = first
		trace.MS = time.Since(start).Milliseconds()
		if remember != nil && status == 200 && !reader.stream && !reader.skip && strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") && !strings.Contains(strings.ToLower(res.Header.Get("Cache-Control")), "no-store") {
			remember(reader.buf)
		}
		trace.StreamOutcome = reader.outcome(trace.Endpoint, status)
		trace.measure(t, reader)
		settleUsage(settle, trace)
		// The client's HTTP status is already committed. Only change the
		// journal entry for a clean EOF without a completion event.
		recorded := status
		if trace.StreamOutcome == "interrupted" {
			recorded = http.StatusBadGateway
		}
		trace.finish(log, cap, recorded, start, time.Time{})
	}
	if status == 502 {
		panic(http.ErrAbortHandler)
	}
}
