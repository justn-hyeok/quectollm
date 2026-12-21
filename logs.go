package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

var sensitive = regexp.MustCompile(`(?i)(?:\b(?:sk-|qllm_)[a-z0-9_.-]{6,}|bearer\s+[^\s"\\,]+|(?:api[_-]?key|authorization|(?:access|refresh)[_-]?token|password|secret|token)\b[\\"]*\s*[:=]\s*(?:\\"[^"]*\\"|"[^"]*"|[^\s,}]+))`)

type bodies struct {
	Request   string `json:"request"`
	Response  string `json:"response"`
	Truncated bool   `json:"truncated"`
}
type capture struct {
	bodies
	raw        []byte
	generation uint64
}
type logStore struct {
	policy        *policyStore
	db            *sql.DB
	mu            sync.Mutex
	mode          string
	days          int
	fullAvailable bool
	generation    uint64
	box           cipher.AEAD
	recent        map[string]bodies
	order         []string
	nextPurge     time.Time
}

func openLogs(path string, demo, fullAvailable bool) (*logStore, error) {
	if !demo {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return nil, err
		}
		if stat, err := f.Stat(); err != nil || !stat.Mode().IsRegular() {
			f.Close()
			return nil, errors.New("invalid usage file")
		}
		err = f.Chmod(0600)
		f.Close()
		if err != nil {
			return nil, err
		}
	}
	dsn := path
	if !demo {
		u := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout(5000)"}
		dsn = u.String()
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if demo {
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(4)
	}
	s := &logStore{db: db, mode: "metadata", fullAvailable: fullAvailable}
	if demo {
		s.mode = "session"
		s.recent = make(map[string]bodies)
	}
	_, err = db.Exec(`PRAGMA journal_mode=WAL;
 PRAGMA secure_delete=ON;
 CREATE TABLE IF NOT EXISTS settings (id INTEGER PRIMARY KEY, days INTEGER NOT NULL);
 INSERT OR IGNORE INTO settings VALUES(1,30);
 CREATE TABLE IF NOT EXISTS events (at INTEGER NOT NULL, keyid TEXT NOT NULL, request TEXT NOT NULL, attempt INTEGER NOT NULL, meta TEXT NOT NULL, body BLOB, UNIQUE(request,attempt));
 CREATE INDEX IF NOT EXISTS timeline ON events(at);
 CREATE INDEX IF NOT EXISTS bykey ON events(keyid,at);`)
	if err == nil {
		err = db.QueryRow("SELECT days FROM settings WHERE id=1").Scan(&s.days)
	}
	if err == nil && !demo {
		s.policy, err = openPolicy(db)
	}
	if err == nil {
		err = s.purge(s.days)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *logStore) purge(days int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("UPDATE settings SET days=? WHERE id=1", days); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM events WHERE at < ?", time.Now().Add(-time.Duration(days)*24*time.Hour).UnixMilli()); err != nil {
		return err
	}
	if s.policy != nil {
		if _, err = tx.Exec("DELETE FROM audit WHERE at < ?", time.Now().Add(-time.Duration(days)*24*time.Hour).UnixMilli()); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.days = days
	s.nextPurge = time.Now().Add(time.Hour)
	return nil
}

func (j *journal) begin(req []byte) *capture {
	if j == nil || j.store == nil {
		return nil
	}
	s := j.store
	s.mu.Lock()
	if s.mode == "metadata" {
		s.mu.Unlock()
		return nil
	}
	c := &capture{generation: s.generation}
	s.mu.Unlock()
	if len(req) > maxUsageBytes {
		c.Truncated = true
	} else {
		c.Request = maskBody(req)
	}
	return c
}

func maskBody(data []byte) string {
	if sensitive.Match(data) {
		return "[redacted]"
	}
	return string(data)
}

func (c *capture) appendResponse(p []byte) {
	if c == nil || c.Truncated {
		return
	}
	if len(c.raw)+len(p) > maxUsageBytes {
		c.raw = nil
		c.Truncated = true
		return
	}
	c.raw = append(c.raw, p...)
}

func (s *logStore) insert(e event, c *capture) error {
	meta, err := json.Marshal(e)
	if err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339Nano, e.Time)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if time.Now().After(s.nextPurge) {
		if err = s.purge(s.days); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	// Keep body writes serialized with capture-mode changes.
	if c == nil {
		s.mu.Unlock()
	} else {
		defer s.mu.Unlock()
	}
	var blob []byte
	if c != nil && c.generation == s.generation {
		b := c.bodies
		b.Response = maskBody(c.raw)
		if s.mode == "session" {
			if _, ok := s.recent[e.RequestID]; !ok {
				s.order = append(s.order, e.RequestID)
			}
			if len(s.order) > 32 {
				delete(s.recent, s.order[0])
				s.order = s.order[1:]
			}
			s.recent[e.RequestID] = b
		} else if s.mode == "full" {
			if e.Attempt > 1 {
				b.Request = ""
			}
			data, err := json.Marshal(b)
			if err != nil {
				return err
			}
			blob = s.box.Seal(nil, nil, data, []byte(e.RequestID))
		}
	}
	const insert = "INSERT INTO events VALUES(?,?,?,?,?,?)"
	args := []any{at.UnixMilli(), e.KeyID, e.RequestID, e.Attempt, string(meta), blob}
	if s.policy == nil {
		_, err = s.db.Exec(insert, args...)
		return err
	}
	return s.policy.ledger.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(insert, args...)
		return err
	})
}

func bodyCipher() (cipher.AEAD, error) {
	const account = "usage-body-v1"
	encoded, blocked := readProviderKey(account, true)
	if !blocked && encoded == "" {
		var key [32]byte
		rand.Read(key[:])
		encoded = base64.StdEncoding.EncodeToString(key[:])
		if !saveProviderKey(account, encoded) {
			return nil, errors.New("keychain unavailable")
		}
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if blocked || err != nil || len(key) != 32 {
		return nil, errors.New("invalid keychain item")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (s *logStore) logging(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" {
		var v struct {
			Mode string
			Days int
		}
		if !decodeKeyInput(w, r, &v) || v.Days < 1 || v.Days > 365 || (v.Mode != "metadata" && v.Mode != "session" && !(v.Mode == "full" && s.fullAvailable)) {
			http.Error(w, "invalid logging settings", 400)
			return
		}
		var box cipher.AEAD
		if v.Mode == "full" {
			var err error
			box, err = bodyCipher()
			if err != nil {
				http.Error(w, "keychain unavailable", 503)
				return
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.purge(v.Days); err != nil {
			w.WriteHeader(500)
			return
		}
		if s.mode != v.Mode {
			s.generation++
			s.order = nil
			s.recent = make(map[string]bodies)
		}
		s.mode, s.box = v.Mode, box
		s.policy.audit("logging", "local")
	} else {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	json.NewEncoder(w).Encode(map[string]any{"mode": s.mode, "days": s.days, "full_available": s.fullAvailable})
}

func (s *logStore) detail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	recent, box := s.recent[id], s.box
	s.mu.Unlock()
	rows, err := s.db.QueryContext(r.Context(), "SELECT meta,body FROM events WHERE request=? ORDER BY attempt", id)
	if err != nil {
		w.WriteHeader(500)
		return
	}
	defer rows.Close()
	result := struct {
		bodies
		Events []event `json:"events"`
	}{bodies: recent}
	for rows.Next() {
		var meta, blob []byte
		var e event
		if rows.Scan(&meta, &blob) != nil || json.Unmarshal(meta, &e) != nil {
			w.WriteHeader(500)
			return
		}
		result.Events = append(result.Events, e)
		if len(blob) > 0 && box != nil {
			data, err := box.Open(nil, nil, blob, []byte(id))
			var b bodies
			if err != nil || json.Unmarshal(data, &b) != nil {
				w.WriteHeader(500)
				return
			}
			if b.Request != "" {
				result.Request = b.Request
			}
			result.Response = b.Response
			result.Truncated = result.Truncated || b.Truncated
		}
	}
	if rows.Err() != nil {
		w.WriteHeader(500)
		return
	}
	if len(result.Events) == 0 {
		w.WriteHeader(404)
		return
	}
	json.NewEncoder(w).Encode(result)
}

func (s *logStore) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/logging", s.logging)
	mux.HandleFunc("POST /admin/logging", s.logging)
	mux.HandleFunc("GET /admin/logs/{id}", s.detail)
	mux.HandleFunc("GET /admin/logs", s.history)
	mux.HandleFunc("GET /admin/analytics", s.history)
}
