package main

import (
	"bytes"
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func emptyStore(t *testing.T) accounts.CodexStore {
	t.Helper()
	return accounts.CodexStore{Dir: t.TempDir()}
}

func isolateCloudConfig(t *testing.T) {
	t.Helper()
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(t.TempDir(), "cloud.json"))
}

func TestDoctorFailsWithoutAccounts(t *testing.T) {
	isolateCloudConfig(t)
	t.Setenv("SUBROUTER_SERVER", "local")
	local := healthServer(t, http.StatusOK)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", local.URL+"/v1")

	var out bytes.Buffer
	err := runDoctor(context.Background(), emptyStore(t), &out)
	if err == nil {
		t.Fatal("expected doctor to fail with no accounts stored")
	}
	if !strings.Contains(out.String(), "FAIL") {
		t.Fatalf("expected a FAIL line, got %q", out.String())
	}
}

func TestDoctorFailsProviderEgressWhenLocalDaemonIsDown(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", configPath)
	saveLegacyRoutingFixture(t, filepath.Join(filepath.Dir(configPath), "routing.json"), routingConfig{
		CredentialSource: credentialSourceLocal,
	})
	dead := healthServer(t, http.StatusServiceUnavailable)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", dead.URL+"/v1")

	var out bytes.Buffer
	_ = runDoctor(context.Background(), emptyStore(t), &out)
	if !strings.Contains(out.String(), "FAIL  provider egress") {
		t.Fatalf(
			"provider egress did not fail with the local daemon:\n%s",
			out.String(),
		)
	}
	if !strings.Contains(out.String(), " serve'") {
		t.Fatalf("doctor did not show how to start an explicit server:\n%s", &out)
	}
}
