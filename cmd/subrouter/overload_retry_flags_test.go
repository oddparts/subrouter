package main

import (
	"strings"
	"testing"
	"time"
)

func TestOverloadRetryIntervalEnvironment(t *testing.T) {
	for _, key := range []string{"SUBROUTER_CLAUDE_OVERLOAD_RETRY_INTERVAL", "SUBROUTER_CODEX_CAPACITY_RETRY_INTERVAL", "SUBROUTER_CLAUDE_OVERLOAD_RETRY_HEADER", "SUBROUTER_CLAUDE_OVERLOAD_MAX_WAIT", "SUBROUTER_CODEX_CAPACITY_RETRY_MAX_WAIT"} {
		t.Setenv(key, "")
	}
	claude, err := claudeOverloadRetryConfigFromEnvironment()
	if err != nil || claude.Interval != 0 || claude.AllowHeader {
		t.Fatalf("claude = %+v err = %v, want defaults with the header off", claude, err)
	}

	t.Setenv("SUBROUTER_CLAUDE_OVERLOAD_RETRY_INTERVAL", "2s")
	t.Setenv("SUBROUTER_CODEX_CAPACITY_RETRY_INTERVAL", "500ms")
	t.Setenv("SUBROUTER_CLAUDE_OVERLOAD_RETRY_HEADER", "1")
	if claude, err = claudeOverloadRetryConfigFromEnvironment(); err != nil || claude.Interval != 2*time.Second || !claude.AllowHeader {
		t.Fatalf("claude = %+v err = %v, want 2s with the header allowed", claude, err)
	}
	codex, err := codexOverloadFailoverConfigFromEnvironment()
	if err != nil || codex.StayInterval != 500*time.Millisecond {
		t.Fatalf("codex = %+v err = %v, want the 500ms floor accepted", codex, err)
	}

	// Below the floor is rejected, not clamped.
	for _, bad := range []string{"499ms", "0", "fast"} {
		t.Setenv("SUBROUTER_CLAUDE_OVERLOAD_RETRY_INTERVAL", bad)
		if _, err := claudeOverloadRetryConfigFromEnvironment(); err == nil {
			t.Fatalf("SUBROUTER_CLAUDE_OVERLOAD_RETRY_INTERVAL=%q accepted", bad)
		} else if bad == "499ms" && !strings.Contains(err.Error(), "at least 500ms") {
			t.Fatalf("error = %v, want it to name the 500ms floor", err)
		}
		t.Setenv("SUBROUTER_CLAUDE_OVERLOAD_RETRY_INTERVAL", "")
		t.Setenv("SUBROUTER_CODEX_CAPACITY_RETRY_INTERVAL", bad)
		if _, err := codexOverloadFailoverConfigFromEnvironment(); err == nil {
			t.Fatalf("SUBROUTER_CODEX_CAPACITY_RETRY_INTERVAL=%q accepted", bad)
		}
		t.Setenv("SUBROUTER_CODEX_CAPACITY_RETRY_INTERVAL", "")
	}
}
