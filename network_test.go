package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNetworkAPI(t *testing.T) {
	cancelled := make(chan struct{})
	n := newNetwork(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(": streaming\n\n"))
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(cancelled)
	}), 0, "", "", "")
	defer n.set("local", "")
	mux := http.NewServeMux()
	n.register(mux)
	call := func(method, body string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, "/admin/network", strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("got %d, want %d", w.Code, want)
		}
		return w.Body.String()
	}
	if !strings.Contains(call("GET", "", 200), `"mode":"local"`) {
		t.Fatal("unexpected startup mode")
	}
	call("POST", `{"mode":"tunnel"}{}`, 400)
	call("POST", `{"mode":"lan"}`, 400)
	call("POST", `{"mode":"public"}`, 400)
	out := call("POST", `{"mode":"tunnel","url":"https://example.test/"}`, 200)
	var state struct{ Mode, URL, Origin string }
	if json.Unmarshal([]byte(out), &state) != nil || state.Mode != "tunnel" || !strings.HasPrefix(state.Origin, "http://127.0.0.1:") || state.URL != "https://example.test/v1" {
		t.Fatal(out)
	}
	call("POST", `{"mode":"lan"}`, 400)
	client := http.Client{Timeout: 5 * time.Second}
	res, err := client.Get(state.Origin + "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	call("POST", `{"mode":"local"}`, 200)
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("stream not cancelled")
	}
}

func TestNetworkGuards(t *testing.T) {
	for _, raw := range []string{"http://example.test", "https://example.test:65536", "https://x@y.test", "https://example.test/#frag", "https://example.test/v1?q", "https://example.test/admin", "https://"} {
		if _, err := apiURL(raw); err == nil {
			t.Fatal(raw)
		}
	}
	for _, host := range []string{"0.0.0.0", "::", "127.0.0.1", "8.8.8.8", "192.168.2.3"} {
		n := newNetwork(http.NotFoundHandler(), 0, host, "", "")
		if n.set("lan", "") == nil {
			n.set("local", "")
			t.Fatal("LAN opened without TLS")
		}
	}
}
