package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

type keyScope struct{}

func scopedTargets(r *http.Request, targets []Target) []Target {
	key, ok := r.Context().Value(keyScope{}).(virtualKey)
	if !ok || len(key.Providers)+len(key.Models) == 0 {
		return targets
	}
	capacity := len(targets)
	if len(key.Models) > 0 {
		capacity = min(capacity, len(key.Models))
	}
	allowed := make([]Target, 0, capacity)
	for i := range targets {
		t := &targets[i]
		if len(key.Providers) > 0 && !slices.Contains(key.Providers, t.Provider) {
			continue
		}
		if len(key.Models) > 0 && !slices.Contains(key.Models, t.Provider+"/"+t.Model) {
			continue
		}
		allowed = append(allowed, *t)
	}
	return allowed
}

func apiKey(r *http.Request) string {
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return token
	}
	return r.Header.Get("X-Api-Key")
}

func remoteAPI(keys *keyStore, api http.Handler) http.Handler {
	return http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/models", "POST /v1/chat/completions", "POST /v1/messages", "POST /v1/responses":
		default:
			http.NotFound(w, r)
			return
		}
		addr, _ := netip.ParseAddrPort(r.RemoteAddr)
		peer := addr.Addr().Unmap()
		for _, header := range []string{"Forwarded", "X-Forwarded-For", "X-Real-IP", "CF-Connecting-IP", "True-Client-IP"} {
			if len(r.Header.Values(header)) > 0 {
				peer = netip.Addr{}
				break
			}
		}
		key, status := keys.authorizePeer(apiKey(r), r.Method == "POST", peer)
		if status != http.StatusOK {
			if status == 401 {
				w.Header().Set("WWW-Authenticate", "Bearer")
			}
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": http.StatusText(status)}})
			return
		}
		if r.Method == "POST" {
			defer keys.release(keyDigest(apiKey(r)), key.ID)
		}
		api.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), keyScope{}, key)))
	}))
}

func localAccess(secret string, local, virtual http.Handler, setup *setupService) http.Handler {
	protected := http.NewCrossOriginProtection().Handler(local)
	var agent http.Handler
	if setup != nil {
		agent = http.NewCrossOriginProtection().Handler(http.HandlerFunc(setup.agent))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Type", "application/json")
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = strings.Trim(r.Host, "[]")
		}
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			http.Error(w, "local only", 403)
			return
		}
		for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "CF-Connecting-IP"} {
			if r.Header.Get(name) != "" {
				http.Error(w, "use the API-only listener", 403)
				return
			}
		}
		if virtual != nil && strings.HasPrefix(apiKey(r), virtualPrefix) {
			virtual.ServeHTTP(w, r)
			return
		}
		if agent != nil && strings.HasPrefix(r.URL.Path, "/setup/") {
			agent.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("X-Quecto-Device") != "" || !validOwner(secret, r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="QuectoLLM"`)
			http.Error(w, "authentication required", 401)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

func validOwner(secret string, r *http.Request) bool {
	if secret == "" {
		return true
	}
	_, pass, ok := r.BasicAuth()
	if !ok {
		pass = apiKey(r)
	}
	return subtle.ConstantTimeCompare([]byte(secret), []byte(pass)) == 1
}
