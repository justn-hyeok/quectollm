package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

const virtualPrefix = "qllm_"

type virtualKey struct {
	Owner     string   `json:"owner,omitempty"`
	Project   string   `json:"project,omitempty"`
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	RPM       int      `json:"rpm"`
	Limit     int64    `json:"limit"`
	Providers []string `json:"providers"`
	Models    []string `json:"models"`
	Paused    bool     `json:"paused"`
	Requests  int64    `json:"requests"`
	minute    int64
	count     int
}

func (k virtualKey) valid() bool {
	if k.Providers == nil || k.Models == nil || k.ID == "" || k.RPM < 0 || k.Limit < 0 || k.Requests < 0 {
		return false
	}
	for _, label := range []string{k.Owner, k.Project} {
		if len(label) > 128 || strings.IndexFunc(label, unicode.IsControl) >= 0 {
			return false
		}
	}
	if strings.TrimSpace(k.Name) == "" || len(k.Name) > 256 || strings.IndexFunc(k.Name, unicode.IsControl) >= 0 {
		return false
	}
	for _, id := range k.Providers {
		if sourceFor(id).id == "" {
			return false
		}
	}
	for _, id := range k.Models {
		provider, model, ok := strings.Cut(id, "/")
		if !ok || model == "" || sourceFor(provider).id == "" || (len(k.Providers) > 0 && !slices.Contains(k.Providers, provider)) || len(id) > 512 || strings.IndexFunc(id, unicode.IsSpace) >= 0 || strings.IndexFunc(id, unicode.IsControl) >= 0 {
			return false
		}
	}
	return true
}

type keyCharge struct {
	hash   string
	key    virtualKey
	status int
}

type keyStore struct {
	queueMu sync.Mutex
	pending []*keyCharge
	done    chan struct{}

	mu   sync.Mutex
	path string
	keys map[string]virtualKey // SHA-256 digest to metadata
}

func openKeys(path string) (*keyStore, error) {
	s := &keyStore{path: path, keys: make(map[string]virtualKey)}
	if path == "" {
		return s, nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	d, err := os.Lstat(dir)
	if err != nil || !d.IsDir() || d.Mode().Perm()&0077 != 0 {
		return nil, errors.New("key directory must be private")
	}
	f, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil || !f.Mode().IsRegular() || f.Mode().Perm()&0077 != 0 {
		return nil, errors.New("key file must be private and regular")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(data, &s.keys) != nil || s.keys == nil {
		return nil, errors.New("invalid key store")
	}
	seen := map[string]bool{}
	for hash, k := range s.keys {
		raw, err := hex.DecodeString(hash)
		if err != nil || len(raw) != sha256.Size || !k.valid() || seen[k.ID] {
			return nil, errors.New("invalid key record")
		}
		seen[k.ID] = true
	}
	return s, nil
}

func keyDigest(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// Caller holds mu. Publish only after the replacement file is durable.
func (s *keyStore) save(hash string, k virtualKey) error {
	before, exists := s.keys[hash]
	if k.ID == "" {
		delete(s.keys, hash)
	} else {
		s.keys[hash] = k
	}
	if s.path == "" {
		return nil
	}
	if err := s.write(); err != nil {
		if exists {
			s.keys[hash] = before
		} else {
			delete(s.keys, hash)
		}
		return err
	}
	return nil
}

func (s *keyStore) write() error {
	f, err := os.CreateTemp(filepath.Dir(s.path), ".keys-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(s.keys)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
}

func (s *keyStore) authorize(secret string, charge bool) (virtualKey, int) {
	if !strings.HasPrefix(secret, virtualPrefix) {
		return virtualKey{}, 401
	}
	hash := keyDigest(secret)
	if !charge || s.path == "" {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.checkKey(hash, charge, time.Now().Unix()/60)
	}

	// The first arrival during a write leads the next batch, with no timer or background worker.
	q := &keyCharge{hash: hash}
	s.queueMu.Lock()
	leader := len(s.pending) == 0
	if leader {
		s.done = make(chan struct{})
	}
	done := s.done
	s.pending = append(s.pending, q)
	s.queueMu.Unlock()
	if leader {
		s.commitCharges()
		close(done)
	} else {
		<-done
	}
	return q.key, q.status
}

func (s *keyStore) commitCharges() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queueMu.Lock()
	batch := s.pending
	s.pending = nil
	s.queueMu.Unlock()

	minute := time.Now().Unix() / 60
	before := make(map[string]virtualKey)
	for _, q := range batch {
		old := s.keys[q.hash]
		q.key, q.status = s.checkKey(q.hash, true, minute)
		if _, saved := before[q.hash]; q.status == 200 && !saved {
			before[q.hash] = old
		}
	}
	if len(before) > 0 && s.write() != nil {
		for hash, k := range before {
			s.keys[hash] = k
		}
		for _, q := range batch {
			if _, changed := before[q.hash]; changed {
				q.key, q.status = virtualKey{}, 503
			}
		}
	}
}

// Caller holds mu. A disk-backed charge stays private until the batch commits.
func (s *keyStore) checkKey(hash string, charge bool, minute int64) (virtualKey, int) {
	k, ok := s.keys[hash]
	if !ok || k.Paused {
		return virtualKey{}, 401
	}
	if charge {
		if k.minute != minute {
			k.minute, k.count = minute, 0
		}
		if (k.RPM > 0 && k.count >= k.RPM) || (k.Limit > 0 && k.Requests >= k.Limit) {
			return virtualKey{}, 429
		}
		k.count++
		k.Requests++
		s.keys[hash] = k
	}
	return k, 200
}

func decodeKeyInput(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	dec.DisallowUnknownFields()
	return dec.Decode(dst) == nil && dec.Decode(new(any)) == io.EOF
}

func (s *keyStore) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/keys", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		list := make([]virtualKey, 0, len(s.keys))
		for _, k := range s.keys {
			list = append(list, k)
		}
		s.mu.Unlock()
		slices.SortFunc(list, func(a, b virtualKey) int { return strings.Compare(a.ID, b.ID) })
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(list)
	})
	mux.HandleFunc("POST /admin/keys", func(w http.ResponseWriter, r *http.Request) {
		k := virtualKey{RPM: 60, Providers: []string{}, Models: []string{}}
		if !decodeKeyInput(w, r, &k) || k.ID != "" || k.Requests != 0 || k.Paused {
			w.WriteHeader(400)
			return
		}
		k.Name, k.Owner, k.Project = strings.TrimSpace(k.Name), strings.TrimSpace(k.Owner), strings.TrimSpace(k.Project)
		k.ID = rand.Text()
		if !k.valid() {
			w.WriteHeader(400)
			return
		}
		secret := virtualPrefix + rand.Text()
		s.mu.Lock()
		err := s.save(keyDigest(secret), k)
		s.mu.Unlock()
		if err != nil {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]string{"secret": secret})
	})
	mux.HandleFunc("PATCH /admin/keys/{id}", s.change)
	mux.HandleFunc("DELETE /admin/keys/{id}", s.change)
}

func (s *keyStore) change(w http.ResponseWriter, r *http.Request) {
	var patch struct {
		Paused *bool `json:"paused"`
	}
	if r.Method == "PATCH" && (!decodeKeyInput(w, r, &patch) || patch.Paused == nil) {
		w.WriteHeader(400)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for hash, k := range s.keys {
		if k.ID != r.PathValue("id") {
			continue
		}
		if patch.Paused == nil {
			k = virtualKey{}
		} else {
			k.Paused = *patch.Paused
		}
		if s.save(hash, k) != nil {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
		return
	}
	w.WriteHeader(404)
}
