package main

import (
	"bytes"
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/tenant"
)

const testTenantKey = "srt_0123456789abcdef0123456789abcdef"

func TestSRServerAddStoresTenantKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := accounts.DefaultCodexStore()

	var out bytes.Buffer
	runner := srRunner{store: store, out: &out, errOut: &out}
	err := runner.run(context.Background(), []string{
		"server", "add", "hosted",
		"--url", "https://router.example",
		"--tenant-key", testTenantKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	server, ok, err := defaultSRServerStore(store).find("hosted")
	if err != nil || !ok {
		t.Fatalf("server missing: %v", err)
	}
	if server.TenantKey != testTenantKey {
		t.Fatalf("tenant key = %q", server.TenantKey)
	}

	// Updating other metadata without --tenant-key preserves the stored key.
	err = runner.run(context.Background(), []string{
		"server", "add", "hosted",
		"--url", "https://router.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	server, _, _ = defaultSRServerStore(store).find("hosted")
	if server.TenantKey != testTenantKey {
		t.Fatalf("tenant key not preserved: %q", server.TenantKey)
	}
}

func TestSRServerAddRejectsMalformedTenantKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var out bytes.Buffer
	runner := srRunner{store: accounts.DefaultCodexStore(), out: &out, errOut: &out}
	err := runner.run(context.Background(), []string{
		"server", "add", "hosted",
		"--url", "http://100.64.0.1:31415",
		"--tenant-key", "srt_nothex",
	})
	if err == nil || !strings.Contains(err.Error(), "srt_") {
		t.Fatalf("err = %v", err)
	}
}

func TestTenantScopedBaseURLs(t *testing.T) {
	server := srServerConfig{Name: "hosted", URL: "https://router.example", TenantKey: testTenantKey}
	got, err := codexBaseURLForServer(server)
	if err != nil || got != "https://router.example/t/"+testTenantKey+"/v1" {
		t.Fatalf("codex base URL = %q", got)
	}
	got, err = serverControlBaseURL(server)
	if err != nil || got != "https://router.example/t/"+testTenantKey {
		t.Fatalf("control base URL = %q", got)
	}
	// A stored URL that already ends in /v1 keeps the tenant prefix at the root.
	server.URL = "https://router.example/v1"
	got, err = codexBaseURLForServer(server)
	if err != nil || got != "https://router.example/t/"+testTenantKey+"/v1" {
		t.Fatalf("codex base URL with /v1 suffix = %q", got)
	}
	got, err = serverControlBaseURL(server)
	if err != nil || got != "https://router.example/t/"+testTenantKey {
		t.Fatalf("control base URL with /v1 suffix = %q", got)
	}
	server.URL = "https://router.example/backend-api"
	got, err = serverControlBaseURL(server)
	if err != nil || got != "https://router.example/t/"+testTenantKey {
		t.Fatalf("control base URL with /backend-api suffix = %q", got)
	}
	// Without a tenant key nothing changes.
	legacy := srServerConfig{Name: "team", URL: "http://100.64.0.1:31415"}
	got, err = codexBaseURLForServer(legacy)
	if err != nil || got != "http://100.64.0.1:31415/v1" {
		t.Fatalf("legacy codex base URL = %q", got)
	}
	got, err = serverControlBaseURL(legacy)
	if err != nil || got != "http://100.64.0.1:31415" {
		t.Fatalf("legacy control base URL = %q", got)
	}
}

func TestTenantScopedLegacyURLsFailClosed(t *testing.T) {
	for _, server := range []srServerConfig{
		{URL: "http://192.168.1.10:31415", TenantKey: testTenantKey},
		{URL: "http://192.168.1.10:31415/t/" + testTenantKey},
	} {
		if got, err := codexBaseURLForServer(server); err == nil || got != "" {
			t.Fatalf("legacy Codex URL = %q, err = %v", got, err)
		}
		if got, err := serverControlBaseURL(server); err == nil || got != "" {
			t.Fatalf("legacy control URL = %q, err = %v", got, err)
		}
	}
}

func TestTenantScopedHTTPAllowsAndPinsSafeAddresses(t *testing.T) {
	for _, rawURL := range []string{
		"http://127.0.0.1:31415/t/" + testTenantKey,
		"http://[::1]:31415/t/" + testTenantKey,
	} {
		got, err := secureTenantProxyURL(t.Context(), rawURL, "")
		if err != nil || got != rawURL {
			t.Fatalf("secureTenantProxyURL(%q) = %q, %v", rawURL, got, err)
		}
	}
	loopbackLookup := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	got, err := secureTenantServerURLWithLookup(
		t.Context(), "http://rebinding.example:31415/t/"+testTenantKey,
		srServerConfig{TenantKey: testTenantKey}, loopbackLookup,
	)
	if err != nil || got != "http://127.0.0.1:31415/t/"+testTenantKey {
		t.Fatalf("loopback DNS URL was not pinned: %q, %v", got, err)
	}
	ipv6Lookup := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("::1")}}, nil
	}
	got, err = secureTenantServerURLWithLookup(
		t.Context(), "http://localhost:31415/t/"+testTenantKey,
		srServerConfig{TenantKey: testTenantKey}, ipv6Lookup,
	)
	if err != nil || got != "http://[::1]:31415/t/"+testTenantKey {
		t.Fatalf("IPv6-only localhost URL was not pinned: %q, %v", got, err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dualLookup := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("::1")}, {IP: net.ParseIP("127.0.0.1")}}, nil
	}
	got, err = secureTenantServerURLWithLookup(
		t.Context(), "http://localhost:"+port+"/t/"+testTenantKey,
		srServerConfig{TenantKey: testTenantKey}, dualLookup,
	)
	if err != nil || got != "http://127.0.0.1:"+port+"/t/"+testTenantKey {
		t.Fatalf("dual-stack localhost did not select reachable IPv4: %q, %v", got, err)
	}

}

func TestTenantScopedHTTPRejectsHostileOrMixedDNS(t *testing.T) {
	tests := []struct {
		name      string
		addresses []net.IPAddr
	}{
		{name: "public address", addresses: []net.IPAddr{{IP: net.ParseIP("203.0.113.10")}}},
		{name: "mixed loopback and public", addresses: []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}, {IP: net.ParseIP("203.0.113.10")}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(context.Context, string) ([]net.IPAddr, error) { return tc.addresses, nil }
			_, err := secureTenantServerURLWithLookup(
				t.Context(),
				"http://router.example.com/t/"+testTenantKey,
				srServerConfig{TenantKey: testTenantKey},
				lookup,
			)
			if err == nil {
				t.Fatal("hostile DNS result was accepted")
			}
		})
	}
}

func TestSRTenantLocalCreateListRevoke(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := filepath.Join(home, ".subrouter")
	t.Setenv("SUBROUTER_STATE_DIR", stateDir)
	store := accounts.CodexStore{Dir: filepath.Join(stateDir, "codex", "accounts")}

	var out bytes.Buffer
	runner := srRunner{store: store, out: &out, errOut: &out}
	if err := runner.run(context.Background(), []string{"tenant", "create", "acme"}); err != nil {
		t.Fatal(err)
	}
	created := out.String()
	if !strings.Contains(created, "Created tenant acme") || !strings.Contains(created, "srt_") {
		t.Fatalf("create output = %q", created)
	}

	registry := tenant.NewRegistry(stateDir)
	tenants, err := registry.List()
	if err != nil || len(tenants) != 1 {
		t.Fatalf("tenants = %+v, err %v", tenants, err)
	}

	out.Reset()
	if err := runner.run(context.Background(), []string{"tenant", "list"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "acme") {
		t.Fatalf("list output = %q", out.String())
	}

	out.Reset()
	if err := runner.run(context.Background(), []string{"tenant", "key", "revoke", "acme", tenants[0].Keys[0].Prefix}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Revoked 1 key(s)") {
		t.Fatalf("revoke output = %q", out.String())
	}
}
