package main

import (
	"bytes"
	"encoding/json"
	"strings"
)

type usage struct {
	CacheKnown bool  `json:"cache_known"`
	CacheWrite int64 `json:"cache_write,omitempty"`
	Reasoning  int64 `json:"reasoning,omitempty"`
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	Cached     int64 `json:"cached"`
}

// Bound the observer independently of the body forwarded to the client.
const maxUsageBytes = 256 << 10

type usageReader struct {
	stream bool

	terminal, pending string
	oversized         bool

	skip   bool
	buf    []byte
	counts *usage
	actual string
	cost   *float64
}

func newUsageReader(contentType string) *usageReader {
	media, _, _ := strings.Cut(contentType, ";")
	return &usageReader{stream: strings.EqualFold(strings.TrimSpace(media), "text/event-stream")}
}

func (r *usageReader) Feed(chunk []byte) {
	for len(chunk) > 0 {
		part, rest, end := chunk, []byte(nil), false
		if r.stream {
			part, rest, end = bytes.Cut(chunk, []byte("\n"))
		}
		if len(part) > maxUsageBytes-len(r.buf) {
			r.skip = true
			r.oversized = true
			r.buf = nil
		}
		if end && !r.skip && len(r.buf) == 0 {
			r.consume(part)
		} else {
			if !r.skip {
				r.buf = append(r.buf, part...)
			}
			if end {
				r.consume(r.buf)
				r.buf = r.buf[:0]
				r.skip = false
			}
		}
		chunk = rest
	}
}

// A terminal SSE event must end with an empty line. A partial final
// line may contain usage but must not count as a delivered event.
func (r *usageReader) outcome(endpoint string, status int) string {
	switch {
	case !r.stream || status == 499:
		return ""
	case status == 502:
		return "interrupted"
	case r.terminal == endpoint && endpoint != "":
		return "complete"
	case r.oversized:
		return "unknown"
	default:
		return "interrupted"
	}
}

func (r *usageReader) Finish() *usage {
	r.consume(r.buf)
	r.buf = nil
	return r.counts
}

type tokenDetails struct {
	Cached    *int64 `json:"cached_tokens"`
	Reasoning int64  `json:"reasoning_tokens"`
}

type tokenCounts struct {
	Prompt            *int64       `json:"prompt_tokens"`
	Completion        *int64       `json:"completion_tokens"`
	Input             *int64       `json:"input_tokens"`
	Output            *int64       `json:"output_tokens"`
	PromptDetails     tokenDetails `json:"prompt_tokens_details"`
	InputDetails      tokenDetails `json:"input_tokens_details"`
	Read              *int64       `json:"cache_read_input_tokens"`
	CompletionDetails tokenDetails `json:"completion_tokens_details"`
	OutputDetails     tokenDetails `json:"output_tokens_details"`
	Cost              *float64     `json:"cost"`
	Created           int64        `json:"cache_creation_input_tokens"`
}

func (r *usageReader) consume(data []byte) {
	if r.stream {
		if len(bytes.TrimSuffix(data, []byte("\r"))) == 0 {
			if r.pending != "" {
				r.terminal = r.pending
				r.pending = ""
			}
			return
		}
		var ok bool
		data, ok = bytes.CutPrefix(data, []byte("data:"))
		if !ok {
			return
		}
	}
	if r.stream {
		switch {
		case bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")):
			r.pending = "chat/completions"
			return
		case bytes.Contains(data, []byte("message_stop")), bytes.Contains(data, []byte("response.completed")):
			var marker struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(data, &marker) == nil {
				switch marker.Type {
				case "message_stop":
					r.pending = "messages"
				case "response.completed":
					r.pending = "responses"
				}
			}
		}
	}
	// Providers often send usage:null with every token until the final chunk.
	if r.actual != "" || !bytes.Contains(data, []byte(`"model"`)) {
		_, tail, found := bytes.Cut(data, []byte(`"usage"`))
		if !found {
			return
		}
		if value, ok := bytes.CutPrefix(bytes.TrimSpace(tail), []byte(":")); ok && bytes.HasPrefix(bytes.TrimSpace(value), []byte("null")) && !bytes.Contains(tail, []byte(`"usage"`)) {
			return
		}
	}
	type envelope struct {
		Model string       `json:"model"`
		Usage *tokenCounts `json:"usage"`
	}
	var event struct {
		envelope
		Message  envelope `json:"message"`
		Response envelope `json:"response"`
	}
	if json.Unmarshal(data, &event) != nil {
		return
	}
	for _, id := range []string{event.Model, event.Message.Model, event.Response.Model} {
		if validModelLabel(id) {
			r.actual = id
			break
		}
	}
	u := event.Usage
	if u == nil {
		u = event.Message.Usage
	}
	if u == nil {
		u = event.Response.Usage
	}
	if u == nil || (u.Input == nil && u.Output == nil && u.Prompt == nil && u.Completion == nil) {
		return
	}
	if u.Cost != nil && *u.Cost >= 0 {
		r.cost = u.Cost
	}
	if r.counts == nil {
		r.counts = &usage{}
	}
	for _, n := range []*int64{u.Read, u.PromptDetails.Cached, u.InputDetails.Cached} {
		if n != nil && *n >= 0 {
			r.counts.CacheKnown = true
			r.counts.Cached = max(r.counts.Cached, *n)
		}
	}
	r.counts.CacheWrite = max(r.counts.CacheWrite, u.Created)
	r.counts.Reasoning = max(r.counts.Reasoning, u.CompletionDetails.Reasoning, u.OutputDetails.Reasoning)
	// Anthropic reports cache reads and writes separately from uncached input.
	if u.Input != nil {
		total := *u.Input
		if u.Read != nil {
			total += *u.Read
		}
		r.counts.Input = max(r.counts.Input, total+u.Created)
	}
	if u.Prompt != nil {
		r.counts.Input = max(r.counts.Input, *u.Prompt)
	}
	if u.Output != nil {
		r.counts.Output = max(r.counts.Output, *u.Output)
	}
	if u.Completion != nil {
		r.counts.Output = max(r.counts.Output, *u.Completion)
	}

}
