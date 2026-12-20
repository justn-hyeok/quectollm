package main

import (
	"bytes"
	"encoding/json"
	"strings"
)

type usage struct {
	Input  int64 `json:"input"`
	Output int64 `json:"output"`
	Cached int64 `json:"cached"`
}

// Bound the observer independently of the body forwarded to the client.
const maxUsageBytes = 256 << 10

type usageReader struct {
	stream bool
	skip   bool
	buf    []byte
	counts *usage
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
			r.buf = nil
		}
		if !r.skip {
			r.buf = append(r.buf, part...)
		}
		if end {
			r.consume()
		}
		chunk = rest
	}
}

func (r *usageReader) Finish() *usage {
	r.consume()
	r.buf = nil
	return r.counts
}

type tokenDetails struct {
	Cached int64 `json:"cached_tokens"`
}

type tokenCounts struct {
	Prompt        *int64       `json:"prompt_tokens"`
	Completion    *int64       `json:"completion_tokens"`
	Input         *int64       `json:"input_tokens"`
	Output        *int64       `json:"output_tokens"`
	PromptDetails tokenDetails `json:"prompt_tokens_details"`
	InputDetails  tokenDetails `json:"input_tokens_details"`
	Read          int64        `json:"cache_read_input_tokens"`
	Created       int64        `json:"cache_creation_input_tokens"`
}

func (r *usageReader) consume() {
	data := r.buf
	r.buf = r.buf[:0]
	r.skip = false
	if r.stream {
		var ok bool
		data, ok = bytes.CutPrefix(data, []byte("data:"))
		if !ok {
			return
		}
	}
	if !bytes.Contains(data, []byte(`"usage"`)) {
		return
	}
	type envelope struct {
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
	if r.counts == nil {
		r.counts = &usage{}
	}
	// Anthropic reports cache reads and writes separately from uncached input.
	if u.Input != nil {
		r.counts.Input = max(r.counts.Input, *u.Input+u.Read+u.Created)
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
	r.counts.Cached = max(r.counts.Cached, u.Read, u.PromptDetails.Cached, u.InputDetails.Cached)
}
