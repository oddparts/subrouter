package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestServerAddPreservesSSHHostOnUpdate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.DefaultCodexStore()

	var out bytes.Buffer
	runner := srRunner{program: "sr", store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(context.Background(), []string{
		"server", "add", "mac-mini",
		"--url", "http://100.64.0.9:31415",
		"--ssh-host", "worker@mac-mini",
	}); err != nil {
		t.Fatal(err)
	}
	if err := runner.run(context.Background(), []string{
		"server", "add", "mac-mini",
		"--url", "http://100.64.0.10:31415",
	}); err != nil {
		t.Fatal(err)
	}

	server, ok, err := defaultSRServerStore(store).find("mac-mini")
	if err != nil || !ok {
		t.Fatalf("server lookup failed: %v", err)
	}
	if server.SSHHost != "worker@mac-mini" {
		t.Fatalf("ssh host = %q, want it preserved across an update", server.SSHHost)
	}
	if server.URL != "http://100.64.0.10:31415" {
		t.Fatalf("url = %q, want the updated value", server.URL)
	}
}
