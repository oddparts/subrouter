package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPrivateReleaseAuthenticationCoversLookupAndAssets(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "token fixture-read-only" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/latest":
			http.Redirect(w, r, "/releases/tag/v1.0.1-rc.2", http.StatusFound)
		default:
			fmt.Fprint(w, "checked bytes")
		}
	}))
	defer server.Close()
	file := filepath.Join(t.TempDir(), "read-token")
	if err := os.WriteFile(file, []byte("fixture-read-only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u := &updater{client: server.Client(), latestURL: server.URL + "/latest", releaseTokenFile: file, releaseAuthOrigin: server.URL}
	if tag, err := u.resolveTag(context.Background(), ""); err != nil || tag != "v1.0.1-rc.2" {
		t.Fatalf("resolve = %q, %v", tag, err)
	}
	if body, err := u.fetch(context.Background(), server.URL+"/asset", 1024); err != nil || string(body) != "checked bytes" {
		t.Fatalf("fetch = %q, %v", body, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestPrivateReleaseRejectsCrossOriginRedirectBeforeSendingCredential(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
	}))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/asset", http.StatusFound)
	}))
	defer server.Close()
	file := filepath.Join(t.TempDir(), "read-token")
	if err := os.WriteFile(file, []byte("fixture-read-only"), 0o600); err != nil {
		t.Fatal(err)
	}
	u := &updater{client: server.Client(), releaseTokenFile: file, releaseAuthOrigin: server.URL}
	if _, err := u.fetch(context.Background(), server.URL+"/asset", 1024); err == nil || !strings.Contains(err.Error(), "selected origin") {
		t.Fatalf("fetch error = %v", err)
	}
	if _, err := u.fetch(context.Background(), other.URL+"/asset", 1024); err == nil {
		t.Fatal("accepted a request outside the credential origin")
	}
	if leaked.Load() != 0 {
		t.Fatalf("cross-origin requests = %d", leaked.Load())
	}
}

func TestDefaultUpdaterUsesOnePrivateReleaseSource(t *testing.T) {
	t.Setenv("SUBROUTER_RELEASE_SOURCE", "https://forge.example.test/owner/project")
	t.Setenv("SUBROUTER_RELEASE_LATEST_URL", "")
	t.Setenv("SUBROUTER_RELEASE_API_URL", "")
	t.Setenv("SUBROUTER_DOWNLOAD_BASE", "")
	u := newDefaultUpdater(strings.NewReader(""), nil)
	if u.latestURL != "https://forge.example.test/owner/project/releases/latest" || u.apiLatestURL != "https://forge.example.test/api/v1/repos/owner/project/releases/latest" || u.downloadBase("v1.0.0") != "https://forge.example.test/owner/project/releases/download/v1.0.0" {
		t.Fatalf("release URLs disagree: %q %q %q", u.latestURL, u.apiLatestURL, u.downloadBase("v1.0.0"))
	}
}

func TestPrivateReleaseFailureDoesNotTryAnotherOrigin(t *testing.T) {
	var outsideCalls atomic.Int32
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { outsideCalls.Add(1) }))
	defer outside.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/latest" {
			http.Redirect(w, r, outside.URL+"/releases/tag/v1.0.0", http.StatusFound)
			return
		}
		http.Error(w, "private release requires a read credential", http.StatusUnauthorized)
	}))
	defer server.Close()
	u := &updater{client: server.Client(), latestURL: server.URL + "/latest", apiLatestURL: server.URL + "/api/latest"}
	if _, err := u.resolveTag(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("missing credential error = %v", err)
	}
	if outsideCalls.Load() != 0 {
		t.Fatalf("unauthenticated private lookup changed origin: %d requests", outsideCalls.Load())
	}
	u.releaseAuthOrigin, u.releaseTokenFile = server.URL, filepath.Join(t.TempDir(), "missing")
	if _, err := u.resolveTag(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "credential file") {
		t.Fatalf("missing credential file error = %v", err)
	}
}

func TestGitHubReleaseAssetRedirectStripsCredentials(t *testing.T) {
	file := filepath.Join(t.TempDir(), "release-token")
	if err := os.WriteFile(file, []byte("fixture-read-only"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := releaseAPIURL("https://github.com/oddparts/subrouter"); got != "https://api.github.com/repos/oddparts/subrouter/releases/latest" {
		t.Fatalf("GitHub API URL = %q", got)
	}
	u := &updater{
		releaseTokenFile: file, releaseAuthOrigin: "https://github.com",
		client: &http.Client{Transport: srRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Host {
			case "github.com":
				if req.Header.Get("Authorization") != "token fixture-read-only" {
					t.Error("release request did not use its configured credential")
				}
				return &http.Response{StatusCode: http.StatusFound, Header: http.Header{
					"Location": {"https://release-assets.githubusercontent.com/binary"},
				}, Body: http.NoBody, Request: req}, nil
			case "release-assets.githubusercontent.com":
				if req.Header.Get("Authorization") != "" {
					t.Error("asset origin received the repository credential")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader("binary")), Request: req}, nil
			default:
				return nil, fmt.Errorf("unexpected origin %s", req.URL.Host)
			}
		})},
	}
	body, err := u.fetch(context.Background(), "https://github.com/oddparts/subrouter/releases/download/v1.0.0/binary", 1024)
	if err != nil || string(body) != "binary" {
		t.Fatalf("GitHub asset fetch = %q, %v", body, err)
	}
}
