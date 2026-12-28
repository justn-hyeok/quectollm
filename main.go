package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"sync"
	"syscall"
	"time"
)

//go:embed index.html
var page []byte

type journal struct {
	totals map[string]providerTotals
	store  *logStore
	policy *policyStore
	sync.Mutex
	history   []event
	listeners map[chan event]bool
}

func (j *journal) record(e event, body *capture) {
	if j == nil {
		return
	}
	if j.store != nil {
		if err := j.store.insert(e, body); err != nil {
			log.Print("usage storage write failed")
		}
	}
	j.policy.observe(e)
	j.Lock()
	defer j.Unlock()
	j.count(e)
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

type remoteOptions struct {
	headless         bool
	logs             *logStore
	schedule         *scheduleStore
	setup            *setupService
	keys             *keyStore
	port             int
	lanIP, cert, key string
}

func (current *catalogStore) routes(secret string, opts remoteOptions) http.Handler {
	j := &journal{policy: current.policy, store: opts.logs, listeners: make(map[chan event]bool), history: []event{}}
	if opts.logs != nil {
		j.policy = opts.logs.policy
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	mux.HandleFunc("GET /events", j.stream)
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		events := j.recentEvents()
		c := current.Load()
		var configured, locked []string
		if opts.setup != nil {
			for _, spec := range sources {
				if _, ok := opts.setup.locked.Load(spec.id); ok {
					locked = append(locked, spec.id)
				}
				if current.credential(spec) != "" || (spec.id == "devin" && current.policy.snapshot().DevinEnabled) {
					configured = append(configured, spec.id)
				}
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"locked": locked, "configured": configured, "providers": c.providers, "events": events, "quotas": c.quotas, "free_only": c.freeOnly, "demo": c.demo, "setup": opts.setup != nil})
	})
	api := http.NewServeMux()
	api.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		c := current.Load()
		ids := []string{"auto", "free", "quality"}
		if c.freeOnly {
			ids = []string{"free"}
		}
		permitted := scopedTargets(r, c.targets)
		p := j.policy.snapshot()
		for _, g := range p.Groups {
			name := "group/" + g.Name
			if len(p.groupTargets(permitted, name)) > 0 {
				ids = append(ids, name)
			}
		}
		for _, t := range permitted {
			ids = append(ids, t.Provider+"/"+t.Model)
		}
		var data []map[string]string
		for _, id := range ids {
			data = append(data, map[string]string{"id": id, "object": "model", "owned_by": "quectollm"})
		}
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	})
	if current.Load().demo {
		mux.Handle("POST /demo", opts.schedule.apply(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			replay(w, r, j, current.Load().targets)
		})))
	} else {
		api.Handle("/v1/", opts.schedule.apply(NewEngine(func() []Target { return current.Load().targets }, j)))
	}
	if opts.headless {
		return http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if secret == "" || !validOwner(secret, r) {
				http.Error(w, "authentication required", 401)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json")
			api.ServeHTTP(w, r)
		}))
	}
	mux.Handle("/v1/", api)
	var remote http.Handler
	admin := http.NewServeMux()
	if opts.logs != nil {
		opts.logs.register(admin)
		if j.policy != nil {
			j.policy.register(admin)
			mux.HandleFunc("GET /metrics", j.metrics)
			if opts.schedule != nil {
				admin.HandleFunc("GET /admin/backup", opts.schedule.backup)
				admin.HandleFunc("POST /admin/backup", opts.schedule.backup)
			}
		}
		admin.HandleFunc("GET /admin/ranking", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			mode, path := q.Get("mode"), q.Get("path")
			if (mode != "auto" && mode != "quality") || (path != chat && path != "messages" && path != "responses") {
				w.WriteHeader(400)
				return
			}
			type choice struct {
				Provider string `json:"provider"`
				Model    string `json:"model"`
				Tier     int    `json:"tier"`
				Reason   string `json:"reason"`
			}
			choices := []choice{}
			seen := map[rankGroup]bool{}
			p := j.policy.snapshot()
			list := p.candidates(current.Load().targets, mode, path, j, p.effective(virtualKey{}), estimate{1000, int64(p.OutputReserve)}, "")
			defer releaseCandidates(list)
			for _, t := range list {
				key := rankGroup{t.Provider, t.Tier}
				if !seen[key] {
					seen[key] = true
					choices = append(choices, choice{t.Provider, t.Model, t.Tier, t.rankReason()})
				}
			}
			json.NewEncoder(w).Encode(choices)
		})
	}
	if opts.schedule != nil {
		admin.HandleFunc("GET /admin/schedule", opts.schedule.admin)
		admin.HandleFunc("POST /admin/schedule", opts.schedule.admin)
	}
	if opts.keys != nil && !current.Load().demo {
		opts.keys.audit = j.policy.audit
		opts.keys.defaults = j.policy.snapshot
		remote = remoteAPI(opts.keys, api)
		n := newNetwork(remote, opts.port, opts.lanIP, opts.cert, opts.key)

		if opts.setup != nil {
			opts.setup.register(admin)
		}
		n.policy = j.policy
		if current.connections != nil {
			for _, pattern := range []string{"GET /admin/connections", "POST /admin/connections", "PUT /admin/connections/{id}", "DELETE /admin/connections/{id}"} {
				admin.HandleFunc(pattern, current.manageConnections)
			}
		}
		opts.keys.register(admin)
		n.register(admin)
	}
	if opts.keys != nil || opts.logs != nil {
		mux.HandleFunc("/admin/", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Quecto-Admin") != "1" {
				http.Error(w, "local dashboard required", 403)
				return
			}
			limit := int64(64 << 10)
			if r.URL.Path == "/admin/backup" {
				limit = 512 << 10
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			admin.ServeHTTP(w, r)
		})
	}
	return localAccess(secret, mux, remote, opts.setup)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "start" {
		os.Args = append(os.Args[:1], os.Args[2:]...)
	}

	if len(os.Args) > 1 && os.Args[1] == "setup" {
		if err := setupClient(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if handled, err := runClient(os.Args[1:]); handled {
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	addr := flag.String("listen", "127.0.0.1:8787", "listen address")
	tray := flag.Bool("tray", false, "macOS menu bar")
	demo := flag.Bool("demo", false, "offline dashboard and fallback simulation")
	freeOnly := flag.Bool("free-only", false, "allow only models classified as free")
	var opts remoteOptions
	flag.IntVar(&opts.port, "api-port", 8788, "dedicated API port, disabled until selected in dashboard")
	flag.StringVar(&opts.lanIP, "lan-ip", "", "private interface IP for LAN mode")
	flag.StringVar(&opts.cert, "tls-cert", "", "LAN server certificate file")
	flag.StringVar(&opts.key, "tls-key", "", "LAN server private key file")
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
	loopback := ln.Addr().(*net.TCPAddr).IP.IsLoopback()
	if !loopback && (secret == "" || *demo) {
		log.Fatal("non-loopback is API-only and requires QUECTO_TOKEN")
	}
	if opts.port < 1 || opts.port > 65535 {
		log.Fatal("invalid API port")
	}
	if loopback && !*demo {
		dir, err := os.UserConfigDir()
		if err != nil {
			log.Fatal(err)
		}
		dir = filepath.Join(dir, "QuectoLLM")
		if err := os.MkdirAll(dir, 0700); err != nil {
			log.Fatal(err)
		}
		lock, err := os.OpenFile(filepath.Join(dir, "keys.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			log.Fatal(err)
		}
		defer lock.Close()
		if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			log.Fatal("key store in use or unavailable")
		}
		opts.keys, err = openKeys(filepath.Join(dir, "keys.json"))
		if err != nil {
			log.Fatal(err)
		}
	}
	if loopback {
		dbPath := ":memory:"
		if !*demo {
			dbPath = filepath.Join(filepath.Dir(opts.keys.path), "usage.sqlite")
		}
		opts.logs, err = openLogs(dbPath, *demo, *tray && !*demo)
		if err != nil {
			log.Fatal("cannot open private usage store: ", err)
		}
		defer opts.logs.db.Close()
		opts.schedule, err = openSchedule(opts.logs)
		if err != nil {
			log.Fatal("cannot open schedule: ", err)
		}
	}
	var current catalogStore
	if opts.logs != nil {
		current.policy = opts.logs.policy
	}
	if opts.keys != nil {
		current.connections, err = openConnections(filepath.Dir(opts.keys.path))
		if err != nil {
			log.Fatal("cannot open private connection store")
		}
	}
	if loopback && *tray && !*demo {
		opts.setup = localSetup(&current)
	}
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
	opts.headless = !loopback
	handler := current.routes(secret, opts)
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 90 * time.Second, IdleTimeout: 90 * time.Second}
	url := "http://" + ln.Addr().String()
	log.Print(url)
	if *tray && loopback {
		go func() { log.Fatal(srv.Serve(ln)) }()
		menu(url)
		return
	}
	log.Fatal(srv.Serve(ln))
}
