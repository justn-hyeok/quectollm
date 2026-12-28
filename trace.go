package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type event struct {
	at time.Time

	StreamOutcome string `json:"stream_outcome,omitempty"`

	CacheHit  bool     `json:"cache_hit,omitempty"`
	Tier      int      `json:"tier"`
	RequestID string   `json:"request_id"`
	Attempt   int      `json:"attempt"`
	KeyID     string   `json:"key_id"`
	KeyName   string   `json:"key_name"`
	Owner     string   `json:"owner,omitempty"`
	Project   string   `json:"project,omitempty"`
	Requested string   `json:"requested"`
	Actual    string   `json:"actual,omitempty"`
	Client    string   `json:"client"`
	Endpoint  string   `json:"endpoint"`
	Session   string   `json:"session"`
	Reason    string   `json:"reason"`
	Cost      *float64 `json:"cost_usd,omitempty"`
	Estimated bool     `json:"estimated,omitempty"`
	TPS       *float64 `json:"tps,omitempty"`
	Usage     *usage   `json:"usage,omitempty"`
	FirstMS   *int64   `json:"first_ms,omitempty"`
	Time      string   `json:"time"`
	Provider  string   `json:"provider"`
	Model     string   `json:"model"`
	Status    int      `json:"status"`
	MS        int64    `json:"ms"`
	Until     string   `json:"until"`
}

func validModelLabel(s string) bool {
	return s != "" && len(s) <= 256 && !strings.ContainsAny(s, "\n\r\t ") && !sensitive.MatchString(s)
}

func newTrace(r *http.Request, model, path, session string, salt []byte) event {
	key, ok := r.Context().Value(keyScope{}).(virtualKey)
	if !ok {
		key.ID = "local"
		key.Name = "로컬"
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte(session))
	client := "기타"
	ua := strings.ToLower(r.UserAgent())
	for _, name := range []string{"claude", "codex", "cursor", "openai", "anthropic", "curl", "python", "go-http-client", "node"} {
		if strings.Contains(ua, name) {
			client = name
			break
		}
	}
	if !validModelLabel(model) {
		model = "[redacted]"
	}
	return event{RequestID: rand.Text(), Requested: model, Endpoint: path, Session: hex.EncodeToString(mac.Sum(nil)[:8]), Client: client, KeyID: key.ID, KeyName: maskBody([]byte(key.Name)), Owner: maskBody([]byte(key.Owner)), Project: maskBody([]byte(key.Project))}
}

type rates struct {
	input, output float64
	cached        *float64
}

func modelRates(id string, m model) *rates {
	if id == "go" {
		c := m.Cost.Text
		if c.Input.Price == nil || c.Output.Price == nil {
			return nil
		}
		r := &rates{*c.Input.Price / 1e6, *c.Output.Price / 1e6, nil}
		if c.Input.Cache.Read != nil {
			v := *c.Input.Cache.Read / 1e6
			r.cached = &v
		}
		return r
	}
	if id != "synthetic" && id != "openrouter" {
		return nil
	}
	price := func(field string) *float64 {
		v, err := strconv.ParseFloat(strings.TrimPrefix(strings.Trim(string(m.Pricing[field]), "\""), "$"), 64)
		if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
		return &v
	}
	in, out := price("prompt"), price("completion")
	if in == nil || out == nil {
		return nil
	}
	return &rates{*in, *out, price("input_cache_reads")}
}

func (e *event) measure(t Target, reader *usageReader) {
	e.Usage = reader.Finish()
	e.Actual = reader.actual
	e.Cost = reader.cost
	u := e.Usage
	if u == nil {
		return
	}
	if e.MS > 0 && u.Output > 0 {
		v := float64(u.Output) * 1000 / float64(e.MS)
		e.TPS = &v
	}
	if e.Cost != nil {
		return
	}
	if t.Tier == 0 {
		e.Cost = new(float64)
		e.Estimated = true
		return
	}
	if r := t.rates; r != nil {
		value := float64(u.Input)*r.input + float64(u.Output)*r.output
		if r.cached != nil && u.Cached <= u.Input {
			value += float64(u.Cached) * (*r.cached - r.input)
		}
		if value >= 0 && !math.IsInf(value, 0) {
			e.Cost = &value
			e.Estimated = true
		}
	}
}

func (e event) finish(log *journal, cap *capture, status int, start, until time.Time) {
	e.at = time.Now().UTC()
	e.Time = e.at.Format(time.RFC3339Nano)
	if !validModelLabel(e.Model) {
		e.Model = "[redacted]"
	}
	e.Status = status
	if e.FirstMS == nil {
		e.MS = time.Since(start).Milliseconds()
	}
	if !until.IsZero() {
		e.Until = until.Format(time.RFC3339)
	}
	log.record(e, cap)
}
