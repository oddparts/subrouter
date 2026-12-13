package main

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Release downloads can use a different host from the module source.
var defaultReleaseRepository = "https://github.com/oddparts/subrouter"

func envOrDefault(key string, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func releaseReadCredential(home, repository string) (string, string) {
	origin := envOrDefault("SUBROUTER_RELEASE_AUTH_ORIGIN", repository)
	if configured, ok := os.LookupEnv("SUBROUTER_RELEASE_TOKEN_FILE"); ok {
		// An explicit empty value disables automatic credential discovery.
		return strings.TrimSpace(configured), origin
	}
	defaultOrigin, _ := releaseOrigin(defaultReleaseRepository)
	selectedOrigin, err := releaseOrigin(repository)
	if home == "" || err != nil || selectedOrigin != defaultOrigin || defaultOrigin == "https://github.com" {
		return "", origin
	}
	file := filepath.Join(home, ".config", "subrouter", "release-token")
	if _, err := os.Stat(file); os.IsNotExist(err) {
		return "", origin
	}
	// Bootstrap and ordinary updates share this file. Its default authority is
	// fixed to the default release origin; URL overrides cannot retarget that credential.
	// releaseDo still checks permissions and reports unreadable files.
	return file, defaultOrigin
}

func releaseRepository() string {
	return strings.TrimRight(envOrDefault("SUBROUTER_RELEASE_SOURCE", defaultReleaseRepository), "/")
}

func releaseAPIURL(repository string) string {
	u, err := url.Parse(repository)
	if err != nil {
		return repository // Report malformed configuration when constructing the request.
	}
	repoPath := strings.Trim(u.Path, "/")
	if u.Scheme == "https" && u.Host == "github.com" {
		u.Host = "api.github.com"
		u.Path = "/repos/" + repoPath + "/releases/latest"
	} else {
		u.Path = "/api/v1/repos/" + repoPath + "/releases/latest"
	}
	return u.String()
}

func releaseOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("release URL must be an HTTP(S) URL without user credentials")
	}
	return strings.ToLower(u.Scheme + "://" + u.Host), nil
}

func releaseCredentialOrigin(raw string) (string, error) {
	origin, err := releaseOrigin(raw)
	if err != nil {
		return "", err
	}
	u, _ := url.Parse(origin)
	if u.Scheme != "https" && u.Hostname() != "localhost" && !net.ParseIP(u.Hostname()).IsLoopback() {
		return "", fmt.Errorf("release credentials require HTTPS outside loopback")
	}
	return origin, nil
}

// releaseDo keeps read credentials out of URLs, arguments and other origins.
// Copy the client so release redirects cannot change health-request behavior.
func (u *updater) releaseDo(req *http.Request) (*http.Response, error) {
	client := *u.client
	origin, err := releaseOrigin(req.URL.String())
	if err != nil {
		return nil, err
	}
	if u.releaseTokenFile != "" {
		configuredOrigin, err := releaseCredentialOrigin(u.releaseAuthOrigin)
		if err != nil || !releaseCredentialMatches(configuredOrigin, origin) {
			return nil, fmt.Errorf("release request is outside the configured credential origin")
		}
		info, err := os.Stat(u.releaseTokenFile)
		if err != nil {
			return nil, fmt.Errorf("read release credential file: %w", err)
		}
		if !info.Mode().IsRegular() || info.Size() > 16<<10 || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
			return nil, fmt.Errorf("release credential file must be a private regular file (mode 0600)")
		}
		data, err := os.ReadFile(u.releaseTokenFile)
		if err != nil {
			return nil, fmt.Errorf("read release credential file: %w", err)
		}
		token := strings.TrimSpace(string(data))
		if token == "" || strings.ContainsAny(token, "\r\n\x00") {
			return nil, fmt.Errorf("release credential file must contain one nonempty token")
		}
		req.Header.Set("Authorization", "token "+token)
	}
	previousRedirect := client.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		nextOrigin, err := releaseOrigin(next.URL.String())
		if err != nil {
			return fmt.Errorf("invalid release redirect: %w", err)
		}
		if nextOrigin != origin {
			if !githubReleaseAssetRedirect(origin, nextOrigin) {
				return fmt.Errorf("release redirect left the selected origin")
			}
			next.Header.Del("Authorization")
		}
		if previousRedirect != nil {
			return previousRedirect(next, via)
		}
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		return nil
	}
	return client.Do(req)
}

// GitHub serves release assets from a different origin than release pages.
func githubReleaseAssetRedirect(origin, next string) bool {
	if origin != "https://github.com" && origin != "https://api.github.com" {
		return false
	}
	return next == "https://release-assets.githubusercontent.com" ||
		next == "https://objects.githubusercontent.com"
}

func releaseCredentialMatches(origin, target string) bool {
	return origin == target || (origin == "https://github.com" && target == "https://api.github.com")
}
