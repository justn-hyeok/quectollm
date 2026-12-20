package main

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var page []byte

type event struct {
	Usage    *usage `json:"usage,omitempty"`
	FirstMS  *int64 `json:"first_ms,omitempty"`
	Time     string `json:"time"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Status   int    `json:"status"`
	MS       int64  `json:"ms"`
	Until    string `json:"until"`
}
type journal struct {
	sync.Mutex
	history   []event
	listeners map[chan event]bool
}

func (j *journal) record(t Target, status int, d time.Duration, until time.Time, first *int64, tokens *usage) {
	e := event{Time: time.Now().Format(time.RFC3339Nano), Provider: t.Provider, Model: t.Model, Status: status, MS: d.Milliseconds(), FirstMS: first, Usage: tokens}
	if !until.IsZero() {
		e.Until = until.Format(time.RFC3339)
	}
	j.Lock()
	defer j.Unlock()
	j.history = append(j.history, e)
	if len(j.history) > 100 {
		j.history = j.history[1:]
	}
	for ch := range j.listeners {
		select {
		case ch <- e:
		default:
		}
	}
}

func (j *journal) stream(w http.ResponseWriter, r *http.Request) {
	ch := make(chan event, 32)
	j.Lock()
	j.listeners[ch] = true
	j.Unlock()
	defer func() { j.Lock(); delete(j.listeners, ch); j.Unlock() }()
	w.Header().Set("Content-Type", "text/event-stream")
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	fmt.Fprint(w, ": connected\n\n")
	rc := http.NewResponseController(w)
	for rc.Flush() == nil {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			fmt.Fprint(w, ": heartbeat\n\n")
		case e := <-ch:
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
	}
}

func (current *catalogStore) routes(secret string) http.Handler {
	j := &journal{listeners: make(map[chan event]bool), history: []event{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	mux.HandleFunc("GET /events", j.stream)
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		j.Lock()
		events := append([]event{}, j.history...)
		j.Unlock()
		c := current.Load()
		json.NewEncoder(w).Encode(map[string]any{"providers": c.providers, "events": events, "quotas": c.quotas, "free_only": c.freeOnly, "demo": c.demo})
	})
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		c := current.Load()
		ids := []string{"auto", "free", "quality"}
		if c.freeOnly {
			ids = []string{"free"}
		}
		for _, t := range c.targets {
			ids = append(ids, t.Provider+"/"+t.Model)
		}
		var data []map[string]string
		for _, id := range ids {
			data = append(data, map[string]string{"id": id, "object": "model", "owned_by": "quectollm"})
		}
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	})
	if current.Load().demo {
		mux.HandleFunc("POST /demo", func(w http.ResponseWriter, r *http.Request) {
			replay(w, r, j, current.Load().targets)
		})
	} else {
		mux.Handle("/v1/", NewEngine(func() []Target { return current.Load().targets }, j.record))
	}
	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if secret == "" && host != "localhost" && host != "127.0.0.1" && host != "::1" {
			http.Error(w, "local only", 403)
			return
		}
		if secret != "" {
			_, pass, ok := r.BasicAuth()
			if !ok {
				pass, ok = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
				if !ok {
					pass = r.Header.Get("X-Api-Key")
				}
			}
			if subtle.ConstantTimeCompare([]byte(secret), []byte(pass)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="QuectoLLM"`)
				http.Error(w, "authentication required", 401)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Type", "application/json")
		protected.ServeHTTP(w, r)
	})
}

func main() {
	addr := flag.String("listen", "127.0.0.1:8787", "listen address")
	tray := flag.Bool("tray", false, "macOS menu bar")
	demo := flag.Bool("demo", false, "offline dashboard and fallback simulation")
	freeOnly := flag.Bool("free-only", false, "allow only models classified as free")
	flag.Parse()
	if *demo && *freeOnly {
		log.Fatal("choose -demo or -free-only")
	}
	if flag.NArg() != 0 {
		log.Fatal("usage: quectollm [flags]")
	}
	secret := os.Getenv("QUECTO_TOKEN")
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	if !ln.Addr().(*net.TCPAddr).IP.IsLoopback() && secret == "" {
		log.Fatal("QUECTO_TOKEN required for non-loopback")
	}
	var current catalogStore
	if *demo {
		current.Store(demoCatalog())
	} else {
		current.refresh(*freeOnly)
		go func() {
			for range time.Tick(time.Minute) {
				current.refresh(*freeOnly)
			}
		}()
	}
	srv := &http.Server{Handler: current.routes(secret), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 90 * time.Second, IdleTimeout: 90 * time.Second}
	url := "http://" + ln.Addr().String()
	log.Print(url)
	if *tray {
		go func() { log.Fatal(srv.Serve(ln)) }()
		menu(url)
		return
	}
	log.Fatal(srv.Serve(ln))
}
