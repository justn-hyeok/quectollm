package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

type stats struct {
	KeyID      string   `json:"key_id,omitempty"`
	KeyName    string   `json:"key_name,omitempty"`
	Owner      string   `json:"owner,omitempty"`
	Project    string   `json:"project,omitempty"`
	Model      string   `json:"model,omitempty"`
	Provider   string   `json:"provider,omitempty"`
	Hour       string   `json:"hour,omitempty"`
	Top        string   `json:"top_model,omitempty"`
	Requests   int      `json:"requests"`
	Attempts   int      `json:"attempts"`
	Success    int      `json:"success"`
	Recovered  int      `json:"recovered"`
	Input      *int64   `json:"input"`
	Output     *int64   `json:"output"`
	Cached     *int64   `json:"cached"`
	CacheWrite *int64   `json:"cache_write"`
	Reasoning  *int64   `json:"reasoning"`
	CachePct   *float64 `json:"cache_pct"`
	AvgMS      *float64 `json:"avg_ms"`
	P50        *int64   `json:"p50_ms"`

	Streams        int      `json:"streams"`
	Interrupted    int      `json:"interrupted"`
	InterruptedPct *float64 `json:"interrupted_pct"`

	SuccessPct  *float64 `json:"success_pct"`
	LocalHits   int      `json:"local_hits"`
	MissingCost int      `json:"missing_cost"`
	P95         *int64   `json:"p95_ms"`
	First       *float64 `json:"first_ms"`
	TPS         *float64 `json:"tps"`
	Cost        *float64 `json:"cost_usd"`
	Estimated   bool     `json:"estimated"`

	seen                                                    map[string]bool
	models                                                  map[string]int
	latency                                                 []int64
	ms, firstMS, firstCount, cacheInput, generated, elapsed int64
}

func addCount(n **int64, v int64) {
	if *n == nil {
		*n = new(int64)
	}
	**n += v
}
func ratio(n, d int64) *float64 {
	if d == 0 {
		return nil
	}
	v := float64(n) / float64(d)
	return &v
}
func (s *stats) add(e event) {
	if s.seen == nil {
		s.seen = map[string]bool{}
		s.models = map[string]int{}
	}
	s.seen[e.RequestID] = true
	s.Attempts++
	switch e.StreamOutcome {
	case "interrupted":
		s.Interrupted++
		fallthrough
	case "complete":
		s.Streams++
	}
	if e.CacheHit {
		s.LocalHits++
	}
	if e.Status >= 200 && e.Status < 300 {
		s.latency = append(s.latency, e.MS)
		s.ms += e.MS
		if e.FirstMS != nil {
			s.firstMS += *e.FirstMS
			s.firstCount++
		}
		s.Success++
		if e.Attempt > 1 {
			s.Recovered++
		}
		id := e.Provider + "/" + e.Model
		s.models[id]++
		if s.models[id] > s.models[s.Top] || s.models[id] == s.models[s.Top] && id < s.Top {
			s.Top = id
		}
		if e.Cost == nil {
			s.MissingCost++
		}
	}
	if e.Cost != nil {
		if s.Cost == nil {
			s.Cost = new(float64)
		}
		*s.Cost += *e.Cost
		s.Estimated = s.Estimated || e.Estimated
	}
	if u := e.Usage; u != nil {
		addCount(&s.Input, u.Input)
		addCount(&s.Output, u.Output)
		if u.CacheKnown && u.Cached <= u.Input {
			s.cacheInput += u.Input
			addCount(&s.Cached, u.Cached)
		}
		if u.CacheWrite > 0 {
			addCount(&s.CacheWrite, u.CacheWrite)
		}
		if u.Reasoning > 0 {
			addCount(&s.Reasoning, u.Reasoning)
		}
		if e.Status >= 200 && e.Status < 300 && e.MS > 0 && u.Output > 0 {
			s.generated += u.Output
			s.elapsed += e.MS
		}
	}
}
func (s *stats) finish() {
	s.Requests = len(s.seen)
	s.AvgMS = ratio(s.ms, int64(s.Success))
	s.First = ratio(s.firstMS, s.firstCount)
	s.TPS = ratio(1000*s.generated, s.elapsed)
	if s.Cached != nil {
		s.CachePct = ratio(*s.Cached*100, s.cacheInput)
	}
	s.InterruptedPct = ratio(int64(s.Interrupted)*100, int64(s.Streams))
	s.SuccessPct = ratio(int64(s.Success)*100, int64(s.Attempts))
	if s.MissingCost > 0 {
		s.Cost = nil
	}
	if len(s.latency) > 0 {
		slices.Sort(s.latency)
		s.P50 = &s.latency[(len(s.latency)-1)/2]
		s.P95 = &s.latency[(len(s.latency)*95-1)/100]
	}
}

type groups map[string]*stats

func (g groups) add(id string, labels stats, e event) {
	if g[id] == nil {
		g[id] = &labels
	}
	g[id].add(e)
}
func (g groups) list() []*stats {
	out := make([]*stats, 0, len(g))
	for _, s := range g {
		s.finish()
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b *stats) int {
		if a.Hour != b.Hour {
			return strings.Compare(b.Hour, a.Hour)
		}
		if a.Success != b.Success {
			return b.Success - a.Success
		}
		return strings.Compare(a.KeyID+a.Provider+a.Model, b.KeyID+b.Provider+b.Model)
	})
	return out
}

func csvCell(v string) string {
	if strings.ContainsRune(v, 0) {
		return ""
	}
	if strings.ContainsRune("=+-@", rune((strings.TrimSpace(v) + " ")[0])) || strings.HasPrefix(v, "\t") || strings.HasPrefix(v, "\r") || strings.HasPrefix(v, "\n") {
		return "'" + v
	}
	return v
}
func exportRow(e event) []string {
	row := []string{e.Time, e.RequestID, strconv.Itoa(e.Attempt), e.KeyID, e.KeyName, e.Owner, e.Project, e.Provider, e.Model, e.Actual, e.Requested, strconv.Itoa(e.Status), strconv.FormatInt(e.MS, 10), "", "", "", "", "", "", "", "", ""}
	if e.FirstMS != nil {
		row[13] = fmt.Sprint(*e.FirstMS)
	}
	if u := e.Usage; u != nil {
		row[14], row[15] = fmt.Sprint(u.Input), fmt.Sprint(u.Output)
		if u.CacheKnown {
			row[16] = fmt.Sprint(u.Cached)
		}
		row[17], row[18] = fmt.Sprint(u.CacheWrite), fmt.Sprint(u.Reasoning)
	}
	if e.TPS != nil {
		row[19] = fmt.Sprint(*e.TPS)
	}
	if e.Cost != nil {
		row[20], row[21] = fmt.Sprint(*e.Cost), fmt.Sprint(e.Estimated)
	}
	for i, v := range row {
		row[i] = csvCell(v)
	}
	return row
}

func (s *logStore) history(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, to := int64(0), int64(1<<63-1)
	for name, dst := range map[string]*int64{"from": &from, "to": &to} {
		if q.Get(name) != "" {
			t, err := time.Parse(time.RFC3339Nano, q.Get(name))
			if err != nil {
				w.WriteHeader(400)
				return
			}
			*dst = t.UnixMilli()
		}
	}
	limit, offset := 100, 0
	for name, dst := range map[string]*int{"limit": &limit, "offset": &offset} {
		if q.Has(name) {
			n, err := strconv.Atoi(q.Get(name))
			if err != nil {
				w.WriteHeader(400)
				return
			}
			*dst = n
		}
	}
	format := q.Get("format")
	metrics := r.URL.Path == "/admin/analytics"
	if from >= to || limit < 1 || limit > 500 || offset < 0 || (format != "" && (metrics || format != "csv" && format != "jsonl")) {
		w.WriteHeader(400)
		return
	}
	where := " FROM events WHERE at>=? AND at<?"
	args := []any{from, to}
	if k := q.Get("key"); k != "" {
		if !validClientID(k) {
			w.WriteHeader(400)
			return
		}
		where += " AND keyid=?"
		args = append(args, k)
	}
	filters := args
	query := "SELECT meta" + where + " ORDER BY at DESC,rowid DESC"
	var count int
	if !metrics && format == "" {
		if err := s.db.QueryRowContext(r.Context(), "SELECT count(*)"+where, args...).Scan(&count); err != nil {
			w.WriteHeader(500)
			return
		}
		query += " LIMIT ? OFFSET ?"
		args = append(args, limit, offset)
	}
	rows, err := s.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		w.WriteHeader(500)
		return
	}
	defer rows.Close()
	var total stats
	keys, models, providers, hours := groups{}, groups{}, groups{}, groups{}
	events := []event{}
	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	if format == "csv" {
		cw.Write(strings.Split("time,request_id,attempt,key_id,key_name,owner,project,provider,model,actual,requested,status,ms,first_ms,input,output,cached,cache_write,reasoning,tps,cost_usd,estimated", ","))
	}
	for rows.Next() {
		var meta []byte
		var e event
		if rows.Scan(&meta) != nil || json.Unmarshal(meta, &e) != nil {
			w.WriteHeader(500)
			return
		}
		switch {
		case metrics:
			total.add(e)
			keys.add(e.KeyID, stats{KeyID: e.KeyID, KeyName: e.KeyName, Owner: e.Owner, Project: e.Project}, e)
			models.add(e.Provider+"/"+e.Model, stats{Provider: e.Provider, Model: e.Model}, e)
			providers.add(e.Provider, stats{Provider: e.Provider}, e)
			t, _ := time.Parse(time.RFC3339Nano, e.Time)
			h := t.UTC().Truncate(time.Hour).Format(time.RFC3339)
			hours.add(h, stats{Hour: h}, e)
		case format == "csv":
			cw.Write(exportRow(e))
		case format == "jsonl":
			buf.Write(meta)
			buf.WriteByte('\n')
		default:
			events = append(events, e)
		}
	}
	if rows.Err() != nil {
		w.WriteHeader(500)
		return
	}
	if format != "" {
		cw.Flush()
		w.Header().Set("Content-Disposition", "attachment; filename=quectollm."+format)
		w.Header().Set("Content-Type", map[string]string{"csv": "text/csv; charset=utf-8", "jsonl": "application/x-ndjson"}[format])
		w.Write(buf.Bytes())
		return
	}
	if metrics {
		total.finish()
		json.NewEncoder(w).Encode(map[string]any{"total": total, "keys": keys.list(), "models": models.list(), "providers": providers.list(), "hours": hours.list()})
	} else {
		page := map[string]any{"events": events, "count": count}
		if q.Get("include_keys") == "1" {
			// Read just one label per key instead of aggregating every event.
			rows, err := s.db.QueryContext(r.Context(), "SELECT meta FROM events WHERE rowid IN (SELECT max(rowid)"+where+" GROUP BY keyid) ORDER BY keyid", filters...)
			if err != nil {
				w.WriteHeader(500)
				return
			}
			defer rows.Close()
			type label struct {
				ID      string `json:"key_id"`
				Name    string `json:"key_name"`
				Owner   string `json:"owner"`
				Project string `json:"project"`
			}
			labels := []label{}
			for rows.Next() {
				var raw []byte
				var k label
				if rows.Scan(&raw) != nil || json.Unmarshal(raw, &k) != nil {
					w.WriteHeader(500)
					return
				}
				labels = append(labels, k)
			}
			if rows.Err() != nil {
				w.WriteHeader(500)
				return
			}
			page["keys"] = labels
		}
		json.NewEncoder(w).Encode(page)
	}
}
