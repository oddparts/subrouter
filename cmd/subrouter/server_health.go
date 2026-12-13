package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"oddparts.dev/subrouter/internal/accounts"
)

// runServerHealth reports reachability of local and configured servers.
func runServerHealth(ctx context.Context, out io.Writer) error {
	client := fallbackHTTPClient()
	local := localBaseURL()
	fmt.Fprintf(out, "%-40s %s\n", redactedServerURL(local), healthLabel(serverHealthy(ctx, client, local)))

	configured, err := defaultCodexBaseURLForHealth()
	if err != nil {
		return err
	}
	if configured != "" && !sameEndpoint(configured, local) {
		fmt.Fprintf(out, "%-40s %s\n", redactedServerURL(configured), healthLabel(serverHealthy(ctx, client, configured)))
	}
	return nil
}

func healthLabel(ok bool) string {
	if ok {
		return "healthy"
	}
	return "UNREACHABLE"
}

// defaultCodexBaseURLForHealth resolves the configured server without applying
// fallback, so the health report shows what is configured rather than what a
// probe would substitute.
func defaultCodexBaseURLForHealth() (string, error) {
	config, err := loadRoutingConfig()
	if err != nil {
		return "", err
	}
	if config.EffectiveCredentialSource() == credentialSourceLocal {
		return localBaseURL(), nil
	}
	store := defaultSRServerStore(accounts.DefaultCodexStore())
	file, err := store.load()
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(file.Default) == "" {
		return "", nil
	}
	server, ok := file.find(file.Default)
	if !ok {
		return "", nil
	}
	return codexBaseURLForServer(server)
}
