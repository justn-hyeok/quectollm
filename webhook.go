package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

type alertHook struct {
	mu     sync.Mutex
	url    string
	locked bool
	save   func(string) bool
	recent map[string]time.Time
}

func (s *policyStore) manageHook(w http.ResponseWriter, r *http.Request) {
	h := &s.webhook
	var in struct {
		URL *string `json:"url"`
	}
	if r.Method == "POST" {
		if !decodeKeyInput(w, r, &in) || in.URL == nil || (*in.URL != "" && !validHook(*in.URL)) {
			w.WriteHeader(400)
			return
		}
	}
	h.mu.Lock()
	if in.URL != nil {
		if h.save != nil && !h.save(*in.URL) {
			h.mu.Unlock()
			w.WriteHeader(503)
			return
		}
		h.url, h.locked = *in.URL, false
		clear(h.recent)
	}
	state := map[string]bool{"enabled": h.url != "", "locked": h.locked, "persistent": h.save != nil}
	h.mu.Unlock()
	if in.URL != nil {
		s.audit("webhook", "local")
	}
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(state)
}

func validHook(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 4096 || u.Scheme != "https" || u.User != nil || u.Hostname() == "" ||
		strings.ContainsAny(raw, "#\\ \t\r\n") || strings.HasSuffix(u.Host, ":") || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		return publicHookIP(ip)
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return strings.Contains(host, ".") && !strings.HasSuffix(host, ".localhost") && !strings.HasSuffix(host, ".local")
}

var routedIPv6 = netip.MustParsePrefix("2000::/3")
var reservedHookRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
}

func publicHookIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || (ip.Is6() && !routedIPv6.Contains(ip)) {
		return false
	}
	for _, block := range reservedHookRanges {
		if block.Contains(ip) {
			return false
		}
	}
	return true
}

// Check the actual socket destination after DNS resolution on every dial.
func checkHookPeer(_, address string, _ syscall.RawConn) error {
	peer, err := netip.ParseAddrPort(address)
	if err != nil || peer.Port() != 443 || !publicHookIP(peer.Addr()) {
		return errors.New("invalid webhook destination")
	}
	local, err := net.InterfaceAddrs()
	if err != nil {
		return err
	}
	for _, addr := range local {
		if p, ok := addr.(*net.IPNet); ok && p.IP.Equal(net.IP(peer.Addr().AsSlice())) {
			return errors.New("local webhook destination")
		}
	}
	return nil
}

var hookClient = &http.Client{
	Timeout:       5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport:     &http.Transport{DialContext: (&net.Dialer{Control: checkHookPeer}).DialContext, DisableKeepAlives: true},
}

func (h *alertHook) notify(action, provider string, audit func(string, string), client *http.Client) {
	switch action {
	case "공식 장애", "공식 장애 복구", "공식 상태 일부 영향", "장애 · 오류 누적", "지연 · 첫 응답":
	default:
		return
	}
	if sourceFor(provider).id == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	endpoint := h.url
	now := time.Now()
	key := provider + "/" + action
	if endpoint == "" || !validHook(endpoint) || now.Before(h.recent[key]) {
		return
	}
	if h.recent == nil {
		h.recent = map[string]time.Time{}
	}
	h.recent[key] = now.Add(time.Minute)
	go func() {
		body, _ := json.Marshal(map[string]string{"provider": provider, "event": action, "time": now.UTC().Format(time.RFC3339)})
		resp, err := client.Post(endpoint, "application/json", bytes.NewReader(body))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return
			}
		}
		audit("webhook_failed", provider)
	}()
}
