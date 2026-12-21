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

type modelLimit struct {
	RPM           int64 `json:"rpm"`
	TPM           int64 `json:"tpm"`
	MonthlyTokens int64 `json:"monthly_tokens"`
}

type virtualKey struct {
	Owner          string             `json:"owner,omitempty"`
	Project        string             `json:"project,omitempty"`
	ID             string             `json:"id"`
	Name           string             `json:"name"`
	RPM            int                `json:"rpm"`
	Limit          int64              `json:"limit"`
	Providers      []string           `json:"providers"`
	Models         []string           `json:"models"`
	Paused         bool               `json:"paused"`
	Requests       int64              `json:"requests"`
	Expires        string             `json:"expires,omitempty"`
	Concurrent     int                `json:"concurrent,omitempty"`
	TPM            int64              `json:"tpm,omitempty"`
	DailyTokens    int64              `json:"daily_tokens,omitempty"`
	WeeklyTokens   int64              `json:"weekly_tokens,omitempty"`
	MonthlyTokens  int64              `json:"monthly_tokens,omitempty"`
	DailyUSD       float64            `json:"daily_usd,omitempty"`
	WeeklyUSD      float64            `json:"weekly_usd,omitempty"`
	MonthlyUSD     float64            `json:"monthly_usd,omitempty"`
	WarnPct        int                `json:"warn_pct,omitempty"`
	Overflow       string             `json:"overflow,omitempty"`
	SharePct       map[string]float64 `json:"share_pct,omitempty"`
	ReservePct     map[string]float64 `json:"reserve_pct,omitempty"`
	ProviderTokens map[string]int64   `json:"provider_tokens,omitempty"`
	Strategy       string             `json:"strategy,omitempty"`
	Attempts       int                `json:"attempts,omitempty"`
	Privacy        string             `json:"privacy,omitempty"`

	ModelLimits  map[string]modelLimit `json:"model_limits,omitempty"`
	SharedBudget string                `json:"shared_budget,omitempty"`
	ExtraTokens  int64                 `json:"extra_tokens,omitempty"`
	ExtraUntil   string                `json:"extra_until,omitempty"`

	active int
	minute int64
	count  int
}

func (k virtualKey) valid() bool {
	if k.Providers == nil || k.Models == nil || k.ID == "" || k.RPM < 0 || k.Limit < 0 || k.Requests < 0 {
		return false
	}
	if k.Expires != "" {
		if _, err := time.Parse(time.RFC3339, k.Expires); err != nil {
			return false
		}
	}
	if max(k.DailyUSD, k.WeeklyUSD, k.MonthlyUSD) > 1e9 || k.Concurrent < 0 || min(k.TPM, k.DailyTokens, k.WeeklyTokens, k.MonthlyTokens) < 0 ||
		min(k.DailyUSD, k.WeeklyUSD, k.MonthlyUSD) < 0 || k.WarnPct < 0 || k.WarnPct > 100 ||
		k.Attempts < 0 || k.Attempts > 8 ||
		!slices.Contains([]string{"", "block", "free"}, k.Overflow) ||
		!slices.Contains([]string{"", "default", "cost", "speed", "cache", "measured"}, k.Strategy) ||
		!slices.Contains([]string{"", "off", "mask", "block"}, k.Privacy) {
		return false
	}
	if k.SharedBudget != "" && !groupName.MatchString(k.SharedBudget) {
		return false
	}
	if k.ExtraTokens < 0 || k.ExtraTokens > 9007199254740991 || (k.ExtraUntil == "") != (k.ExtraTokens == 0) {
		return false
	}
	if k.ExtraTokens > 0 {
		if _, err := time.Parse(time.RFC3339, k.ExtraUntil); err != nil || max(k.DailyTokens, k.WeeklyTokens, k.MonthlyTokens) == 0 {
			return false
		}
	}
	for id, m := range k.ModelLimits {
		if !modelPath(id) || min(m.RPM, m.TPM, m.MonthlyTokens) < 0 || max(m.RPM, m.TPM, m.MonthlyTokens) > 9007199254740991 || m == (modelLimit{}) {
			return false
		}
	}
	for _, limits := range []map[string]float64{k.ReservePct, k.SharePct} {
		for id, pct := range limits {
			if sourceFor(id).id == "" || pct < 0 || pct > 100 {
				return false
			}
		}
	}
	for id, tokens := range k.ProviderTokens {
		if sourceFor(id).id == "" || tokens < 0 {
			return false
		}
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
	defaults func() *gatewayPolicy
	audit    func(action, id string)
	queueMu  sync.Mutex
	pending  []*keyCharge
	done     chan struct{}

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
		return s.checkKey(hash, charge, time.Now())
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

	now := time.Now()
	before := make(map[string]virtualKey)
	for _, q := range batch {
		old := s.keys[q.hash]
		q.key, q.status = s.checkKey(q.hash, true, now)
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
func (s *keyStore) checkKey(hash string, charge bool, now time.Time) (virtualKey, int) {
	k, ok := s.keys[hash]
	if !ok || k.Paused {
		return virtualKey{}, 401
	}
	if k.Expires != "" {
		expiry, err := time.Parse(time.RFC3339, k.Expires)
		if err != nil || !now.Before(expiry) {
			return virtualKey{}, 401
		}
	}
	if charge {
		if k.Concurrent > 0 && k.active >= k.Concurrent {
			return virtualKey{}, 429
		}
		minute := now.Unix() / 60
		if k.minute != minute {
			k.minute, k.count = minute, 0
		}
		if (k.RPM > 0 && k.count >= k.RPM) || (k.Limit > 0 && k.Requests >= k.Limit) {
			return virtualKey{}, 429
		}
		k.active++
		k.count++
		k.Requests++
		s.keys[hash] = k
	}
	return k, 200
}

func (s *keyStore) release(hash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A key can be deleted during an open stream.
	if k, ok := s.keys[hash]; ok && k.active > 0 {
		k.active--
		s.keys[hash] = k
	}
}

func decodeKeyInput(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	dec.DisallowUnknownFields()
	return dec.Decode(dst) == nil && dec.Decode(new(any)) == io.EOF
}

func (s *keyStore) readKeySettings(w http.ResponseWriter, r *http.Request, id string) (virtualKey, bool) {
	// Shadow server-owned fields so even zero-valued overrides are rejected.
	in := struct {
		virtualKey
		ID       json.RawMessage `json:"id"`
		Requests json.RawMessage `json:"requests"`
		Paused   json.RawMessage `json:"paused"`
	}{virtualKey: virtualKey{ID: id, RPM: 60, Providers: []string{}, Models: []string{}}}
	if s.defaults != nil {
		in.RPM = s.defaults().RPM
	}
	if !decodeKeyInput(w, r, &in) || in.ID != nil || in.Requests != nil || in.Paused != nil {
		return virtualKey{}, false
	}
	k := in.virtualKey
	k.Name, k.Owner, k.Project = strings.TrimSpace(k.Name), strings.TrimSpace(k.Owner), strings.TrimSpace(k.Project)
	if k.SharedBudget != "" && (s.defaults == nil || s.defaults().SharedBudgets[k.SharedBudget] == (sharedBudget{})) {
		return virtualKey{}, false
	}
	return k, k.valid()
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
		k, ok := s.readKeySettings(w, r, rand.Text())
		if !ok {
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
		if s.audit != nil {
			s.audit("create", k.ID)
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]string{"secret": secret})
	})
	mux.HandleFunc("PUT /admin/keys/{id}", s.change)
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
	id := r.PathValue("id")
	var next virtualKey
	if r.Method == "PUT" {
		var ok bool
		next, ok = s.readKeySettings(w, r, id)
		if !ok {
			w.WriteHeader(400)
			return
		}
	}
	action := "delete"
	s.mu.Lock()
	for hash, k := range s.keys {
		if k.ID != id {
			continue
		}
		switch r.Method {
		case "PUT":
			action = "update"
			next.Requests, next.Paused = k.Requests, k.Paused
			next.minute, next.count, next.active = k.minute, k.count, k.active
		case "PATCH":
			action = "resume"
			next = k
			next.Paused = *patch.Paused
			if next.Paused {
				action = "pause"
			}
		}
		err := s.save(hash, next)
		s.mu.Unlock()
		if err != nil {
			w.WriteHeader(503)
			return
		}
		if s.audit != nil {
			s.audit(action, id)
		}
		w.WriteHeader(204)
		return
	}
	s.mu.Unlock()
	w.WriteHeader(404)
}
