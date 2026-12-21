package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRankingPreview(t *testing.T) {
	logs, err := openLogs(":memory:", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.db.Close()
	var state catalogStore
	state.Store(demoCatalog())
	h := state.routes("", remoteOptions{logs: logs})
	const path = "/admin/ranking?path=chat/completions&mode="
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost"+path+"auto", nil))
	if w.Code != 403 {
		t.Fatal("missing admin header accepted")
	}
	if logged(h, "GET", path+"free", "").Code != 400 {
		t.Fatal("invalid preview")
	}
	for range 3 {
		if logged(h, "POST", "/demo", "").Code != 200 {
			t.Fatal("failed replay")
		}
	}
	for mode, first := range map[string]string{"auto": "openrouter", "quality": "go"} {
		w := logged(h, "GET", path+mode, "")
		var rows []struct{ Provider, Reason string }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) < 3 || rows[0].Provider != first {
			t.Fatal(w.Body)
		}
		var got struct{ Provider, Reason string }
		for _, row := range rows {
			if row.Provider == "synthetic" {
				got.Provider, got.Reason = row.Provider, row.Reason
			}
		}
		if got.Provider != "synthetic" || !strings.Contains(got.Reason, "60%") || !strings.Contains(got.Reason, "54%") {
			t.Fatal(got)
		}
	}
}
