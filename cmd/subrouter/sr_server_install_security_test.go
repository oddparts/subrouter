package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSRServerStoreTightensStaleTemporaryFilePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "servers.json")
	if err := os.WriteFile(path+".tmp", []byte("stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := srServerStore{Path: path}
	if err := store.save(srServerFile{Servers: []srServerConfig{{
		Name:       "team",
		URL:        "https://subrouter.example.com",
		AdminToken: "secret-token",
	}}}); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("server config mode = %o, want 600", got)
	}
}
