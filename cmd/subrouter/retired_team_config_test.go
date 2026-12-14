package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestRetiredTeamConfigRequiresExplicitRoutingSelection(t *testing.T) {
	for _, source := range []string{"team", "hosted", "local", "legacy", ""} {
		t.Run(source, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cloud.json")
			t.Setenv("SUBROUTER_CLOUD_CONFIG", path)
			t.Setenv("SUBROUTER_SERVER", "")
			t.Setenv("SUBROUTER_CODEX_SERVER", "")
			legacy := []byte(`{"credentialSource":"` + source + `","accessToken":"fixture","refreshToken":"fixture","teamId":"fixture","hostedUrl":"https://example.test","tenantKey":"srt_0123456789abcdef0123456789abcdef"}`)
			if err := os.WriteFile(path, legacy, 0600); err != nil {
				t.Fatal(err)
			}
			store := accounts.CodexStore{Dir: t.TempDir()}
			server := srServerConfig{Name: "loreland", URL: "https://loreland.example.test"}
			if err := defaultSRServerStore(store).save(srServerFile{Default: server.Name, Servers: []srServerConfig{server}}); err != nil {
				t.Fatal(err)
			}
			r := srRunner{program: "sr", store: store, out: io.Discard, errOut: io.Discard}
			for _, args := range [][]string{{"status"}, {"account", "list"}} {
				if err := r.run(t.Context(), args); err == nil || !strings.Contains(err.Error(), "legacy routing settings require explicit selection") {
					t.Fatalf("%v returned %v, want retired routing error", args, err)
				}
			}
			if err := r.run(t.Context(), []string{"server", "use", "loreland", "--no-codex-config"}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(data, legacy) {
				t.Fatalf("legacy config changed or disappeared: %v", err)
			}
			got, ok, err := r.selectedRemoteServer()
			if err != nil || !ok || got.Name != server.Name {
				t.Fatalf("selected server = %q, found=%t, err=%v", got.Name, ok, err)
			}
		})
	}
}

func saveLegacyRoutingFixture(t *testing.T, path string, value any) {
	t.Helper()
	payload, raw := value.(string)
	if !raw {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		payload = string(data)
	}
	if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
}
