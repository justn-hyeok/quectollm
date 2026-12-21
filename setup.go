package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"

	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

type setupService struct {
	mu        sync.Mutex
	locked    sync.Map // provider IDs requiring explicit Keychain approval
	readKey   func(string, bool) (string, bool)
	current   *catalogStore
	session   *pairing
	busy      bool
	reload    func()
	clipboard func(source) (string, func())
	verify    func(source, string) string
	save      func(string, string) bool
}

type pairing struct {
	code, control, device string
	attempts              int
	Prompt                string            `json:"prompt,omitempty"`
	Match                 string            `json:"match,omitempty"`
	Approved              bool              `json:"approved"`
	Expires               time.Time         `json:"expires"`
	Providers             []string          `json:"providers"`
	Links                 map[string]string `json:"links,omitempty"`
}

func (s *setupService) active() *pairing {
	if s.session != nil && !time.Now().Before(s.session.Expires) {
		s.session = nil
	}
	return s.session
}

func (s *setupService) loadSaved() {
	for _, spec := range sources {
		if spec.id == "workbuddy" || s.current.credential(spec) != "" {
			continue
		}
		key, blocked := s.readKey(spec.id, false)
		if blocked {
			s.locked.Store(spec.id, true)
		} else if key != "" {
			s.current.saved.Store(spec.id, key)
		}
	}
}

func (s *setupService) unlock(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, locked := s.locked.Load(id); !locked {
		w.WriteHeader(404)
		return
	}
	if !s.mu.TryLock() {
		w.WriteHeader(409)
		return
	}
	defer s.mu.Unlock()
	if _, locked := s.locked.Load(id); !locked || s.busy || s.active() != nil {
		w.WriteHeader(409)
		return
	}
	key, blocked := s.readKey(id, true)
	if blocked {
		w.WriteHeader(403)
		return
	}
	s.locked.Delete(id)
	if key != "" {
		s.current.saved.Store(id, key)
		s.reload()
	}
	w.Write([]byte("{}"))
}

func (s *setupService) register(m *http.ServeMux) {
	m.HandleFunc("POST /admin/setup/{action}", s.admin)
	m.HandleFunc("POST /admin/keychain/{id}", s.unlock)
}

func (s *setupService) admin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Control, Provider string
		Providers         []string
	}
	if !decodeKeyInput(w, r, &in) {
		w.WriteHeader(400)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.active()
	out := json.NewEncoder(w)
	action := r.PathValue("action")
	if action == "start" {
		if p != nil || s.busy {
			w.WriteHeader(409)
			return
		}
		if len(in.Providers) == 0 || len(in.Providers) > len(sources) {
			w.WriteHeader(400)
			return
		}
		for i, id := range in.Providers {
			spec := sourceFor(id)
			if _, locked := s.locked.Load(id); locked || spec.id == "" || spec.id == "workbuddy" || slices.Contains(in.Providers[:i], id) || s.current.credential(spec) != "" {
				w.WriteHeader(400)
				return
			}
		}
		code := strings.ToUpper(rand.Text()[:8])
		p = &pairing{code: code[:4] + "-" + code[4:], control: rand.Text(), Expires: time.Now().Add(5 * time.Minute), Providers: in.Providers}
		exe, err := os.Executable()
		if err != nil {
			w.WriteHeader(500)
			return
		}
		p.Prompt = fmt.Sprintf("이 맥에서 QuectoLLM 공급자 연결을 도와줘. 실행 파일은 %q 경로에 있어. http://%s/setup/agent.md 안내를 따라줘. 일회용 코드 %s 는 표준 입력으로만 전달해. 키와 클립보드는 직접 읽지 말고 로그인과 키 복사는 나에게 맡겨줘.", exe, r.Host, p.code)
		s.session = p
		out.Encode(map[string]any{"control": p.control, "session": p})
		return
	}
	if p == nil || p.control != in.Control {
		w.WriteHeader(410)
		return
	}
	switch action {
	case "status":
	case "cancel":
		s.session = nil
	case "approve":
		if p.device == "" || p.Approved {
			w.WriteHeader(409)
			return
		}
		p.Approved = true
		p.Links = make(map[string]string)
		for _, id := range p.Providers {
			p.Links[id] = sourceFor(id).portal
		}
		p.Expires = time.Now().Add(15 * time.Minute)
	case "import":
		if s.busy || !p.Approved || !slices.Contains(p.Providers, in.Provider) {
			w.WriteHeader(403)
			return
		}
		spec := sourceFor(in.Provider)
		s.busy = true
		defer func() { s.busy = false }()
		s.mu.Unlock()
		key, clearClipboard := s.clipboard(spec)
		key = strings.TrimSpace(key)
		s.mu.Lock()
		if s.active() != p || r.Context().Err() != nil {
			w.WriteHeader(410)
			return
		}
		if clearClipboard == nil || len(key) < 12 || len(key) > 4096 || strings.IndexFunc(key, func(c rune) bool { return c < 33 || c > 126 }) >= 0 || strings.HasPrefix(key, virtualPrefix) || (strings.HasPrefix(key, "sk-or-") != (spec.id == "openrouter")) {
			w.WriteHeader(422)
			return
		}
		s.mu.Unlock()
		problem := s.verify(spec, key)
		s.mu.Lock()
		if s.active() != p || r.Context().Err() != nil {
			w.WriteHeader(410)
			return
		}
		if problem != "" {
			http.Error(w, problem, 502)
			return
		}
		if s.current.credential(spec) != "" || !s.save(spec.id, key) {
			w.WriteHeader(409)
			return
		}
		s.current.saved.Store(spec.id, key)
		delete(p.Links, spec.id)
		p.Providers = slices.DeleteFunc(p.Providers, func(id string) bool { return id == spec.id })
		if len(p.Providers) == 0 {
			s.session = nil
		}
		clearClipboard()
		if s.reload != nil {
			go s.reload()
		}
	default:
		w.WriteHeader(404)
		return
	}
	out.Encode(s.session)
}

func (s *setupService) agent(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" && r.URL.Path == "/setup/agent.md" {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		fmt.Fprintf(w, `# QuectoLLM 로컬 설정
프롬프트의 실행 파일 경로를 사용해 이 맥에서 다음 명령을 실행하세요.
    quectollm setup http://%s
프롬프트의 일회용 코드를 표준 입력으로 전달하세요. 명령 인자나 파일에 넣지 마세요.
표시된 확인 번호를 사용자에게 알려 대시보드에서 대조 후 승인하도록 하세요.
승인 후 표시되는 공식 링크만 안내하세요. 로그인, 키 복사, 가져오기와 macOS 확인은 사용자에게 맡기세요.
키, 클립보드, 키체인 또는 관리자 API에 접근하지 마세요. 출력된 진행 상태만 보고하세요.
`, r.Host)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.active()
	switch r.Method + " " + r.URL.Path {
	case "POST /setup/device":
		var in struct{ Code string }
		if r.Header.Get("Content-Type") != "application/json" || !decodeKeyInput(w, r, &in) {
			w.WriteHeader(400)
			return
		}
		if p == nil || p.code == "" {
			w.WriteHeader(410)
			return
		}
		if p.code != in.Code {
			p.attempts++
			if p.attempts >= 5 {
				s.session = nil
			}
			w.WriteHeader(403)
			return
		}
		p.device = rand.Text()
		p.Match = strings.ToUpper(rand.Text()[:6])
		p.code, p.Prompt = "", ""
		json.NewEncoder(w).Encode(map[string]string{"device": p.device, "match": p.Match})
	case "GET /setup/status":
		if p == nil || p.device == "" || p.device != r.Header.Get("X-Quecto-Device") {
			w.WriteHeader(410)
			return
		}
		if !p.Approved {
			w.WriteHeader(202)
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		fmt.Fprintln(w, "# 연결 대기 중인 공급자")
		for _, id := range p.Providers {
			spec := sourceFor(id)
			fmt.Fprintf(w, "- %s · %s\n", spec.name, spec.portal)
		}
		fmt.Fprintln(w, "사용자가 키를 복사하고 대시보드에서 해당 공급자의 가져오기를 누르면 자동으로 검증됩니다.")
	default:
		w.WriteHeader(404)
	}
}

func verifyProvider(spec source, key string) string {
	if spec.id == "workbuddy" {
		if _, err := fetch(spec, key); err != nil {
			return "공급자 응답 형식 확인 필요"
		}
		return ""
	}
	url := spec.quotaURL
	if spec.id == "openrouter" {
		url = openRouterBase + "/key"
	}
	data, problem := accountInfo(url, key)
	if problem != "" {
		return problem
	}
	if spec.id == "openrouter" {
		var body struct{ Data struct{ Label string } }
		if json.Unmarshal(data, &body) == nil && body.Data.Label != "" {
			return ""
		}
	} else if spec.id == "command" {
		// The authenticated credits endpoint also serves plans without usage windows.
		var body map[string]json.RawMessage
		if json.Unmarshal(data, &body) == nil && body["error"] == nil {
			for _, field := range []string{"windowLimits", "credits", "balance", "remainingCredits", "totalCredits"} {
				if body[field] != nil {
					return ""
				}
			}
		}
	} else if len(parseQuota(spec.id, data)) > 0 {
		return ""
	}
	return "공급자 응답 형식 확인 필요"
}
