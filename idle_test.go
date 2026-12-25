package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIdleTimeout(t *testing.T) {
	const limit = 400 * time.Millisecond
	for _, tc := range []struct {
		name    string
		chunks  int
		hang    bool
		hangup  bool
		headers bool
	}{
		{name: "steady stream outlives the limit", chunks: 12, headers: true},
		{name: "silent stream is cut", chunks: 1, hang: true, headers: true},
		{name: "silent provider is cut before headers", hang: true},
		{name: "client hangup cancels the provider", chunks: 1, hang: true, hangup: true, headers: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wait := limit
			if tc.hangup {
				wait = time.Hour
			}
			canceled := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				for i := range tc.chunks {
					if i > 0 {
						time.Sleep(limit / 8)
					}
					io.WriteString(w, "data: x\n\n")
					http.NewResponseController(w).Flush()
				}
				if tc.hang {
					<-r.Context().Done()
					close(canceled)
				}
			}))
			defer up.Close()
			// A second candidate must stay unused once the response has started.
			spare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "spare") }))
			defer spare.Close()
			srv := httptest.NewServer(engine(func() []Target {
				return []Target{{Provider: "a", Model: "one", Base: up.URL}, {Provider: "b", Model: "two", Base: spare.URL}}
			}, nil, idleTransport{http.DefaultTransport, wait}))
			defer srv.Close()
			res, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"free","stream":true}`))
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if tc.hangup {
				io.ReadFull(res.Body, make([]byte, 9))
				res.Body.Close()
			} else {
				got, err := io.ReadAll(res.Body)
				want := strings.Repeat("data: x\n\n", tc.chunks)
				if !tc.headers {
					want = "spare"
				}
				if string(got) != want || (err != nil) != (tc.hang && tc.headers) {
					t.Fatalf("%q %v", got, err)
				}
			}
			if tc.hang {
				select {
				case <-canceled:
				case <-time.After(5 * time.Second):
					t.Fatal("provider request still running")
				}
			}
		})
	}
}
