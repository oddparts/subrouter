package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestSRAccountRenameUsesSelectedServerAndQualifiedPath(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.EscapedPath() != "/_subrouter/accounts/claude/old%2Fprofile/rename" {
			t.Errorf("request=%s %s", r.Method, r.URL.EscapedPath())
		}
		if r.Header.Get("Authorization") != "Bearer admin-secret" {
			t.Error("selected server authentication lost")
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["name"] != "new@example.test" {
			t.Errorf("rename body=%v error=%v", body, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"new@example.test"}`))
	}))
	defer upstream.Close()
	store := accounts.CodexStore{Dir: t.TempDir()}
	if err := defaultSRServerStore(store).save(srServerFile{Default: "team", Servers: []srServerConfig{{Name: "team", URL: upstream.URL, AdminToken: "admin-secret"}}}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	runner := srRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(t.Context(), []string{"account", "rename", "claude", "old/profile", "new@example.test"}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !strings.Contains(out.String(), "Renamed Claude account old/profile to new@example.test.") {
		t.Fatalf("calls=%d output=%s", calls, out.String())
	}
	for _, args := range [][]string{{"account", "rename", "codex", "old", "new"}, {"account", "rename", "claude", "old", "bad/name"}} {
		if err := runner.run(t.Context(), args); err == nil {
			t.Fatalf("invalid rename accepted: %v", args)
		}
	}
	if calls != 1 {
		t.Fatal("invalid rename contacted selected server")
	}
}
