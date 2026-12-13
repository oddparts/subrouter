package main

import (
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/proxy"
)

func TestDefaultSRClientVersionIsNormalized(t *testing.T) {
	got := defaultSRClientVersion()
	if got == "" || proxy.NormalizeClientVersion(got) != got {
		t.Fatalf("defaultSRClientVersion() = %q, want a non-empty normalized version", got)
	}
}

func TestShortClientHostName(t *testing.T) {
	for host, want := range map[string]string{
		"Leos-MacBook-Pro.local": "Leos-MacBook-Pro",
		"build-01.example.com":   "build-01",
		"plain":                  "plain",
		"has space.local":        "",
		"":                       "",
		strings.Repeat("h", 80):  "",
		"trailing-dot.example.":  "trailing-dot",
	} {
		if got := shortClientHostName(host); got != want {
			t.Errorf("shortClientHostName(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestDefaultSRClientNameHonorsValidOverride(t *testing.T) {
	t.Setenv(clientNameEnv, "ci-runner-7")
	if got := defaultSRClientName(); got != "ci-runner-7" {
		t.Fatalf("override = %q, want ci-runner-7", got)
	}
	t.Setenv(clientNameEnv, "not valid!")
	if got := defaultSRClientName(); got == "not valid!" {
		t.Fatal("an invalid override must not be sent")
	}
}
