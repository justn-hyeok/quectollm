package main

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

type cachedResponse struct {
	expires time.Time
	data    []byte
}
type responseCache struct {
	mu      sync.Mutex
	timer   *time.Timer
	entries map[[32]byte]cachedResponse
}

// Both operator and caller must opt in. Only ordinary text chat can be replayed.
func (p *gatewayPolicy) cacheable(r *http.Request, body []byte) bool {
	if p.cache == nil || r.URL.Path != "/v1/chat/completions" || r.Header.Get("X-Quecto-Cache") != "use" || r.Header.Get("Cache-Control") != "" || len(body) > maxUsageBytes {
		return false
	}
	var obj payload
	if json.Unmarshal(body, &obj) != nil {
		return false
	}
	for name, v := range obj {
		switch name {
		case "model", "temperature", "max_tokens", "max_completion_tokens", "top_p", "stop", "seed":
		case "stream":
			if string(v) != "false" {
				return false
			}
		case "messages":
			var messages []map[string]string
			if json.Unmarshal(v, &messages) != nil || len(messages) == 0 {
				return false
			}
			for _, m := range messages {
				if len(m) != 2 || m["content"] == "" || (m["role"] != "user" && m["role"] != "assistant" && m["role"] != "system") {
					return false
				}
			}
		default:
			return false
		}
	}
	return obj["messages"] != nil
}

func cacheKey(e event, body []byte) [32]byte {
	h := sha256.New()
	json.NewEncoder(h).Encode([4]string{e.KeyID, e.Session, e.Provider, e.Model})
	h.Write(body)
	return [32]byte(h.Sum(nil))
}

func (c *responseCache) lookup(id [32]byte) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[id]
	if time.Now().Before(entry.expires) {
		return entry.data
	}
	return nil
}

func (p *gatewayPolicy) remember(id [32]byte, data []byte) {
	var result struct {
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message map[string]json.RawMessage
		}
	}
	if json.Unmarshal(data, &result) != nil || len(result.Choices) != 1 {
		return
	}
	choice := result.Choices[0]
	if choice.Finish != "stop" || len(choice.Message["content"]) == 0 || choice.Message["tool_calls"] != nil || choice.Message["function_call"] != nil {
		return
	}
	c := p.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.entries == nil {
		return
	}
	if len(c.entries) >= 64 {
		var oldest [32]byte
		var first time.Time
		for k, item := range c.entries {
			if first.IsZero() || item.expires.Before(first) {
				first = item.expires
				oldest = k
			}
		}
		delete(c.entries, oldest)
	}
	ttl := time.Duration(p.CacheSeconds) * time.Second
	c.entries[id] = cachedResponse{now.Add(ttl), data}
	if c.timer == nil {
		c.timer = time.AfterFunc(ttl, c.expire)
	}
}

func (c *responseCache) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	var next time.Time
	for id, entry := range c.entries {
		if !entry.expires.After(now) {
			delete(c.entries, id)
		} else if next.IsZero() || entry.expires.Before(next) {
			next = entry.expires
		}
	}
	if next.IsZero() {
		c.timer = nil
	} else {
		c.timer.Reset(time.Until(next))
	}
}

func (c *responseCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
	}
	c.entries = nil
}
