package main

import (
	"strings"
	"testing"
)

func TestUsageReader(t *testing.T) {
	for _, tc := range []struct {
		name, media, body string
		want              usage
	}{
		{"chat", "application/json", `{"usage":{"prompt_tokens":19,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":12}}}`, usage{Input: 19, Output: 4, Cached: 12, CacheKnown: true}},
		{"responses", "text/event-stream; charset=utf-8", `data: {"type":"response.completed","response":{"usage":{"input_tokens":23,"output_tokens":6,"input_tokens_details":{"cached_tokens":7}}}}`, usage{Input: 23, Output: 6, Cached: 7, CacheKnown: true}},
		{"messages", "text/event-stream", "event: message_start\r\n" + `data: {"message":{"usage":{"input_tokens":3,"cache_read_input_tokens":9,"cache_creation_input_tokens":2,"output_tokens":1}}}

data: {"type":"message_delta","usage":{"output_tokens":7}}

data: {"type":"message_delta","usage":{"output_tokens":7}}

data: [DONE]
`, usage{Input: 14, Output: 7, Cached: 9, CacheWrite: 2, CacheKnown: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUsageReader(tc.media)
			for _, b := range []byte(tc.body) {
				r.Feed([]byte{b})
			}
			if got := r.Finish(); got == nil || *got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestUsageBounds(t *testing.T) {
	for _, body := range []string{`{"usage":{}}`, `{"usage":{"output_tokens":"bad"}}`, strings.Repeat(" ", maxUsageBytes) + `{"usage":{"output_tokens":5}}`} {
		r := newUsageReader("application/json")
		r.Feed([]byte(body))
		if r.Finish() != nil {
			t.Fatal("expected unknown usage")
		}
	}
	r := newUsageReader("text/event-stream")
	r.Feed([]byte(strings.Repeat("x", maxUsageBytes+1)))
	r.Feed([]byte("data: {\"usage\":{\"output_tokens\":9}}\ndata: {\"usage\":{\"output_tokens\":0}}\n"))
	if got := r.Finish(); got == nil || *got != (usage{}) {
		t.Fatalf("expected explicit zero after oversized line, got %+v", got)
	}
}

func TestStreamNullUsage(t *testing.T) {
	r := newUsageReader("text/event-stream")
	r.Feed([]byte(`data: {"model":"actual","usage":null}
data: {"model":"actual","usage" : null}
data: {"usage":null,"response":{"usage":{"input_tokens":24,"output_tokens":6}}}
`))
	if got := r.Finish(); r.actual != "actual" || got == nil || got.Input != 24 || got.Output != 6 {
		t.Fatal("missing nested usage")
	}
}
