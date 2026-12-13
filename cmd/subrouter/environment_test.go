package main

import (
	"os"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestMain(m *testing.M) {
	// Tests opt in to host identity and Claude config overrides.
	os.Unsetenv(accounts.HostIDEnv)
	os.Unsetenv("CLAUDE_CONFIG_DIR")
	os.Unsetenv("CLAUDE_CODE_REMOTE_MEMORY_DIR")
	// Launch-config tests compare exact headers without host-specific values.
	srClientName = func() string { return "" }
	srClientVersion = func() string { return "" }
	os.Exit(m.Run())
}
