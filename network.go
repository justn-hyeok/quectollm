package main

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

type network struct {
	policy                   *policyStore
	mu                       sync.Mutex
	remote                   http.Handler
	port                     int
	lanIP, certFile, keyFile string
	server                   *http.Server
	mode, origin, publicURL  string
}

func newNetwork(remote http.Handler, port int, lanIP, certFile, keyFile string) *network {
	return &network{remote: remote, port: port, lanIP: lanIP, certFile: certFile, keyFile: keyFile, mode: "local"}
}

func apiURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#%\\") || strings.HasSuffix(u.Host, ":") || (u.Path != "" && u.Path != "/" && u.Path != "/v1" && u.Path != "/v1/") {
		return "", errors.New("https://호스트 또는 https://호스트/v1 형식으로 입력하세요.")
	}
	if port := u.Port(); port != "" {
		if v, err := strconv.ParseUint(port, 10, 16); err != nil || v == 0 {
			return "", errors.New("포트 번호를 확인하세요.")
		}
	}
	return "https://" + u.Host + "/v1", nil
}

func (n *network) set(mode, raw string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if mode == "local" {
		if n.server != nil {
			n.server.Close()
		}
		n.server, n.mode, n.origin, n.publicURL = nil, "local", "", ""
		return nil
	}
	if mode != "tunnel" && mode != "lan" {
		return errors.New("연결 방식을 확인하세요.")
	}
	base, err := apiURL(raw)
	if err != nil {
		return err
	}
	if mode == n.mode {
		if mode == "lan" && base == "" {
			base = n.origin + "/v1"
		}
		n.publicURL = base
		return nil
	}
	host, scheme := "127.0.0.1", "http"
	var cert tls.Certificate
	if mode == "lan" {
		ip, err := netip.ParseAddr(n.lanIP)
		if err != nil || !ip.IsPrivate() || ip.Zone() != "" {
			return errors.New("LAN 연결에는 이 기기의 사설 IP 주소를 지정하세요.")
		}
		cert, err = tls.LoadX509KeyPair(n.certFile, n.keyFile)
		if err != nil {
			return errors.New("LAN 연결용 TLS 인증서와 개인 키를 확인하세요.")
		}
		host, scheme = ip.String(), "https"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(n.port)))
	if err != nil {
		return errors.New("API 포트를 열 수 없습니다. IP 주소와 포트 사용 여부를 확인하세요.")
	}
	if mode == "lan" {
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	}
	// Keep the previous listener until the replacement is ready.
	if n.server != nil {
		n.server.Close()
	}
	handler := n.remote
	if mode == "tunnel" {
		// The tunnel peer is the local relay, never a verified client address.
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = ""
			n.remote.ServeHTTP(w, r)
		})
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 90 * time.Second, IdleTimeout: 90 * time.Second}
	n.server, n.mode, n.origin, n.publicURL = srv, mode, scheme+"://"+ln.Addr().String(), base
	if mode == "lan" && base == "" {
		n.publicURL = n.origin + "/v1"
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Print("remote API: ", err)
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.server == srv {
				srv.Close()
				n.server, n.mode, n.origin, n.publicURL = nil, "local", "", ""
			}
		}
	}()
	return nil
}

func (n *network) register(mux *http.ServeMux) {
	status := func(w http.ResponseWriter, r *http.Request) {
		_, tailscaleErr := exec.LookPath("tailscale")
		const macCLI = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"
		_, appErr := os.Stat(macCLI)
		cli := "tailscale"
		if tailscaleErr != nil && appErr == nil {
			cli = macCLI
		}
		_, cloudErr := exec.LookPath("cloudflared")
		addresses := []string{}
		addrs, _ := net.InterfaceAddrs()
		for _, addr := range addrs {
			if ip, ok := addr.(*net.IPNet); ok && ip.IP.IsPrivate() {
				addresses = append(addresses, ip.IP.String())
			}
		}
		n.mu.Lock()
		body := map[string]any{"mode": n.mode, "origin": n.origin, "url": n.publicURL, "tailscale": tailscaleErr == nil || appErr == nil, "cloudflared": cloudErr == nil, "addresses": addresses, "tailscale_cli": cli}
		n.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(body)
	}
	mux.HandleFunc("GET /admin/network", status)
	mux.HandleFunc("POST /admin/network", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Mode, URL string }
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "연결 설정 형식을 확인하세요.", 400)
			return
		}
		if err := n.set(req.Mode, req.URL); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		n.policy.audit("network", req.Mode)
		status(w, r)
	})
}
