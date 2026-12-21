package main

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise both HTTP hops and the real journal without contacting a provider.
func BenchmarkProxy(b *testing.B) {
	for _, tc := range []struct {
		name          string
		size, clients int
		virtual       bool
	}{
		{"Short", 1024, 1, false}, {"Stream", 1024, 1, false}, {"Long", 256 << 10, 1, false}, {"Concurrent", 16 << 10, 8, false}, {"Virtual", 16 << 10, 8, true}, {"Direct", 16 << 10, 1, true},
		{"Load", 16 << 10, 256, true}, {"Burst", 1024, 256, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			reply := "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: {\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"
			if tc.name == "Stream" {
				reply = strings.Repeat("data: "+`{"model":"target","choices":[{"delta":{"content":"word"}}],"usage":null}`+"\n\n", 512) + reply
			}
			prompt := strings.Repeat("code ", tc.size/5)
			body := `{"model":"auto","stream":true,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"` + prompt + `"},{"role":"user","content":"continue"}]}`
			if tc.name == "Direct" {
				body = strings.Replace(body, `"model":"auto"`, `"model":"target"`, 1)
			}
			var received, connections atomic.Int64
			up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Contains(raw, []byte(`"model":"target"`)) || !bytes.Contains(raw, []byte(prompt)) {
					b.Error("bad upstream request")
					w.WriteHeader(400)
					return
				}
				received.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, reply)
			}))
			up.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					connections.Add(1)
				}
			}
			up.Start()
			defer up.Close()
			dir := b.TempDir()
			logs, err := openLogs(filepath.Join(dir, "usage.sqlite"), false, false)
			if err != nil {
				b.Fatal(err)
			}
			defer logs.db.Close()
			keys, err := openKeys("")
			if err != nil {
				b.Fatal(err)
			}
			token := virtualPrefix + rand.Text()
			if tc.virtual {
				keys, err = openKeys(filepath.Join(dir, "private", "keys.json"))
				if err != nil {
					b.Fatal(err)
				}
				if err := keys.save(keyDigest(token), virtualKey{ID: "bench", Name: "bench", Providers: []string{}, Models: []string{}}); err != nil {
					b.Fatal(err)
				}
			}
			c := newCatalog()
			for i := 0; i < 130; i++ {
				p := &c.providers[i%4]
				model := fmt.Sprintf("model%d", i)
				if i == 0 {
					model = "target"
				}
				p.Models = append(p.Models, Target{Provider: p.ID, Model: model, Base: up.URL, Tier: 1})
			}
			c.prepare()
			var state catalogStore
			state.Store(c)
			srv := httptest.NewServer(state.routes("", remoteOptions{logs: logs, keys: keys, port: 8788}))
			defer srv.Close()
			client := srv.Client()
			client.Timeout = 30 * time.Second
			tr := client.Transport.(*http.Transport)
			tr.MaxIdleConnsPerHost = tc.clients
			tr.MaxIdleConns = tc.clients
			request := func() (time.Duration, time.Duration) {
				req, _ := http.NewRequest("POST", srv.URL+"/v1/chat/completions", strings.NewReader(body))
				if tc.virtual {
					req.Header.Set("X-Api-Key", token)
				}
				start := time.Now()
				res, err := client.Do(req)
				if err != nil {
					b.Error(err)
					return 0, 0
				}
				var first [1]byte
				_, err = io.ReadFull(res.Body, first[:])
				ttfb := time.Since(start)
				rest, readErr := io.ReadAll(res.Body)
				res.Body.Close()
				total := time.Since(start)
				if err != nil || readErr != nil || res.StatusCode != 200 || first[0] != reply[0] || string(rest) != reply[1:] {
					b.Error("invalid stream")
				}
				return ttfb, total
			}
			for range 100 {
				request()
			}
			first, total := make([]time.Duration, b.N), make([]time.Duration, b.N)
			var wg sync.WaitGroup
			b.ReportAllocs()
			connections.Store(0)
			b.ResetTimer()
			for k := 0; k < tc.clients; k++ {
				wg.Go(func() {
					for i := k; i < b.N; i += tc.clients {
						first[i], total[i] = request()
					}
				})
			}
			wg.Wait()
			b.StopTimer()
			b.ReportMetric(float64(connections.Load()), "new-conns")
			var count int
			if err := logs.db.QueryRow("SELECT count(*) FROM events WHERE json_extract(meta,'$.usage.output')=2").Scan(&count); err != nil || count != 100+b.N || received.Load() != int64(count) {
				b.Fatalf("journal mismatch %d: %v", count, err)
			}
			if tc.virtual {
				saved, err := openKeys(keys.path)
				if err != nil || saved.keys[keyDigest(token)].Requests != int64(count) || keys.keys[keyDigest(token)].Requests != int64(count) {
					b.Fatalf("key counter mismatch: %v", err)
				}
				var tokens int64
				if err := logs.db.QueryRow("SELECT sum(tokens) FROM budget_usage WHERE owner='bench' AND scope='month'").Scan(&tokens); err != nil || tokens != 22*int64(count) {
					b.Fatalf("budget mismatch: %d (%v)", tokens, err)
				}
			}
			for label, d := range map[string][]time.Duration{"first": first, "total": total} {
				slices.Sort(d)
				for _, pct := range []int{50, 95} {
					b.ReportMetric(float64(d[(pct*len(d)-1)/100])/1000, fmt.Sprintf("%s-p%d-us", label, pct))
				}
			}
		})
	}
}

func BenchmarkStreamUsage(b *testing.B) {
	data := []byte(strings.Repeat("data: "+`{"id":"example","model":"example","choices":[{"delta":{"content":"word"}}],"usage":null}`+"\n\n", 512) + "data: " + `{"usage":{"prompt_tokens":150,"completion_tokens":512}}` + "\n\ndata: [DONE]\n\n")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		reader := newUsageReader("text/event-stream")
		for chunk := range slices.Chunk(data, 173) {
			reader.Feed(chunk)
		}
		if u := reader.Finish(); u == nil || u.Output != 512 || reader.actual != "example" {
			b.Fatal("stream accounting")
		}
	}
}
