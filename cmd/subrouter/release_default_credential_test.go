//go:build !windows

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func usePrivateReleaseDefault(t *testing.T) {
	t.Helper()
	previous := defaultReleaseRepository
	defaultReleaseRepository = "https://releases.example.test/team/subrouter"
	t.Cleanup(func() { defaultReleaseRepository = previous })
}

func unsetReleaseEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateDefaultCredentialCannotChangeOrigin(t *testing.T) {
	usePrivateReleaseDefault(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	unsetReleaseEnv(t, "SUBROUTER_RELEASE_TOKEN_FILE")
	file := filepath.Join(home, ".config", "subrouter", "release-token")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("fixture-read-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if request.Header.Get("Authorization") != "" {
			t.Error("alternate origin received the private read credential")
		}
		fmt.Fprint(w, "public artifact")
	}))
	defer other.Close()
	t.Setenv("SUBROUTER_RELEASE_SOURCE", other.URL+"/owner/other")
	t.Setenv("SUBROUTER_RELEASE_AUTH_ORIGIN", other.URL)
	u := newDefaultUpdater(strings.NewReader(""), nil)
	if _, err := u.fetch(context.Background(), other.URL+"/artifact", 1024); err != nil {
		t.Fatalf("alternate unauthenticated release source: %v", err)
	}
	if calls.Load() != 1 || u.releaseTokenFile != "" {
		t.Fatalf("alternate source selected a default credential: calls=%d file=%q", calls.Load(), u.releaseTokenFile)
	}
	t.Setenv("SUBROUTER_RELEASE_SOURCE", defaultReleaseRepository)
	u = newDefaultUpdater(strings.NewReader(""), nil)
	if u.releaseTokenFile != file {
		t.Fatal("canonical release source did not select the credential file")
	}
	if _, err := u.fetch(context.Background(), other.URL+"/artifact", 1024); err == nil {
		t.Fatal("default credential followed the configured alternate auth origin")
	}
	if calls.Load() != 1 {
		t.Fatal("default credential sent a request outside the default release origin")
	}
}

func TestReleaseCredentialOverrideAndAbsence(t *testing.T) {
	usePrivateReleaseDefault(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUBROUTER_RELEASE_SOURCE", defaultReleaseRepository)
	unsetReleaseEnv(t, "SUBROUTER_RELEASE_TOKEN_FILE")
	defaults := newDefaultUpdater(strings.NewReader(""), nil)
	if defaults.releaseTokenFile != "" {
		t.Fatal("missing credential file required authentication")
	}
	file := filepath.Join(home, ".config", "subrouter", "release-token")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("default"), 0o644); err != nil {
		t.Fatal(err)
	}
	u := newDefaultUpdater(strings.NewReader(""), nil)
	if _, err := u.fetch(context.Background(), defaultReleaseRepository+"/artifact", 1024); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("insecure default credential was not rejected: %v", err)
	}
	t.Setenv("SUBROUTER_RELEASE_TOKEN_FILE", filepath.Join(home, "explicit-token"))
	u = newDefaultUpdater(strings.NewReader(""), nil)
	if u.releaseTokenFile != filepath.Join(home, "explicit-token") {
		t.Fatal("explicit credential path did not override the private default")
	}
	t.Setenv("SUBROUTER_RELEASE_TOKEN_FILE", "")
	u = newDefaultUpdater(strings.NewReader(""), nil)
	if u.releaseTokenFile != "" {
		t.Fatal("explicit empty credential path did not disable automatic discovery")
	}
}

func TestUpdateReusesPrivateDefaultReadCredential(t *testing.T) {
	usePrivateReleaseDefault(t)
	f := newUpdateFixture(t, "v1.0.0")
	fixtureURL, _ := url.Parse(f.u.latestURL)
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{"SUBROUTER_RELEASE_TOKEN_FILE", "SUBROUTER_RELEASE_SOURCE", "SUBROUTER_RELEASE_AUTH_ORIGIN", "SUBROUTER_RELEASE_LATEST_URL", "SUBROUTER_RELEASE_API_URL", "SUBROUTER_DOWNLOAD_BASE"} {
		unsetReleaseEnv(t, name)
	}
	file := filepath.Join(home, ".config", "subrouter", "release-token")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("fixture-read-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	defaults := newDefaultUpdater(strings.NewReader(""), f.out)
	f.u.releaseTokenFile, f.u.releaseAuthOrigin = defaults.releaseTokenFile, defaults.releaseAuthOrigin
	f.u.latestURL, f.u.apiLatestURL, f.u.downloadBase = defaults.latestURL, defaults.apiLatestURL, defaults.downloadBase
	var authenticated int
	f.u.client = &http.Client{Transport: srRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == "releases.example.test" {
			if request.Header.Get("Authorization") != "token fixture-read-token" {
				return &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized", Header: make(http.Header), Body: http.NoBody, Request: request}, nil
			}
			authenticated++
			request = request.Clone(request.Context())
			copyURL := *request.URL
			copyURL.Scheme, copyURL.Host = fixtureURL.Scheme, fixtureURL.Host
			copyURL.Path = strings.TrimPrefix(copyURL.Path, "/team/subrouter")
			copyURL.Path = strings.Replace(copyURL.Path, "/releases/download/", "/download/", 1)
			request.URL = &copyURL
		}
		return http.DefaultTransport.RoundTrip(request)
	})}
	if err := f.u.runUpdateArgs(context.Background(), []string{"--check"}); err != nil {
		t.Fatalf("ordinary update --check with a private release source: %v\n%s", err, f.out)
	}
	if authenticated == 0 || !strings.Contains(f.out.String(), "update available") {
		t.Fatalf("check did not use the private read credential: authenticated=%d\n%s", authenticated, f.out)
	}
	if _, err := f.u.fetch(context.Background(), defaults.downloadBase("v1.1.0")+"/SHA256SUMS", 64<<10); err != nil {
		t.Fatalf("ordinary release asset read with a private release source: %v", err)
	}
}
