package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

type serverIPLookup func(context.Context, string) ([]net.IPAddr, error)

const secureTenantTransportRequirement = "tenant-scoped server URL must use HTTPS or loopback HTTP"

func codexBaseURLForServer(server srServerConfig) (string, error) {
	if isRetiredServerName(server.Name) {
		return "", errRetiredTeamRouting
	}
	root, err := serverProxyRootURL(server)
	if err != nil {
		return "", err
	}
	return root + "/v1", nil
}

// serverProxyRootURL is the data-plane root for a server entry: the bare URL,
// or the tenant-scoped /t/<key> root when the entry carries a tenant key.
func serverProxyRootURL(server srServerConfig) (string, error) {
	root := canonicalServerProxyRootURL(server)
	return secureTenantServerURL(context.Background(), root, server)
}

func canonicalServerProxyRootURL(server srServerConfig) string {
	root := codexProxyRootURL(server.URL)
	if key := strings.TrimSpace(server.TenantKey); key != "" {
		root += "/t/" + key
	}
	return root
}

func codexProxyRootURL(baseURL string) string {
	root := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	for _, suffix := range []string{"/v1", "/backend-api"} {
		if strings.HasSuffix(root, suffix) {
			return strings.TrimRight(strings.TrimSuffix(root, suffix), "/")
		}
	}
	return root
}

func secureTenantProxyURL(ctx context.Context, rawURL, tenantKey string) (string, error) {
	server := srServerConfig{URL: rawURL, TenantKey: tenantKey}
	return secureTenantServerURL(ctx, rawURL, server)
}

func secureTenantServerURL(ctx context.Context, rawURL string, server srServerConfig) (string, error) {
	return secureTenantServerURLWithLookup(ctx, rawURL, server, net.DefaultResolver.LookupIPAddr)
}

func secureTenantServerURLWithLookup(ctx context.Context, rawURL string, server srServerConfig, lookup serverIPLookup) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" {
		return "", errors.New("tenant-scoped server URL must be absolute")
	}
	if !requiresSecureServerTransport(server, parsed) || strings.EqualFold(parsed.Scheme, "https") {
		return parsed.String(), nil
	}
	if !strings.EqualFold(parsed.Scheme, "http") {
		return "", errors.New(secureTenantTransportRequirement)
	}
	addresses, err := safeAddressesForTenantURL(ctx, parsed, lookup)
	if err != nil {
		return "", err
	}
	selected := addresses[0].IP
	if len(addresses) > 1 {
		selected, err = reachableLoopbackAddress(ctx, parsed, addresses)
		if err != nil {
			return "", err
		}
	}
	return pinParsedURL(parsed, selected), nil
}

func requiresSecureServerTransport(server srServerConfig, parsed *url.URL) bool {
	return strings.TrimSpace(server.TenantKey) != "" || tenantKeyFromURL(parsed) != "" ||
		strings.TrimSpace(server.RetiredTailscaleNodeID) != ""
}

func reachableLoopbackAddress(ctx context.Context, parsed *url.URL, addresses []net.IPAddr) (net.IP, error) {
	port := parsed.Port()
	if port == "" {
		port = "80"
	}
	var lastErr error
	for _, address := range addresses {
		dialCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		conn, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", net.JoinHostPort(address.IP.String(), port))
		cancel()
		if err == nil {
			_ = conn.Close()
			return address.IP, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("no resolved loopback address is reachable: %w", lastErr)
}

func safeAddressesForTenantURL(ctx context.Context, parsed *url.URL, lookup serverIPLookup) ([]net.IPAddr, error) {
	host := parsed.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if !ip.IsLoopback() {
			return nil, errors.New(secureTenantTransportRequirement)
		}
		return []net.IPAddr{{IP: ip}}, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addresses, err := lookup(lookupCtx, host)
	if err != nil || len(addresses) == 0 {
		return nil, errors.New(secureTenantTransportRequirement)
	}
	for _, address := range addresses {
		if !address.IP.IsLoopback() {
			return nil, errors.New(secureTenantTransportRequirement)
		}
	}
	return addresses, nil
}

func pinParsedURL(parsed *url.URL, ip net.IP) string {
	pinned := ip.String()
	if port := parsed.Port(); port != "" {
		parsed.Host = net.JoinHostPort(pinned, port)
	} else if strings.Contains(pinned, ":") {
		parsed.Host = "[" + pinned + "]"
	} else {
		parsed.Host = pinned
	}
	return parsed.String()
}

func tenantKeyFromURL(parsed *url.URL) string {
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "t" && strings.TrimSpace(parts[i+1]) != "" {
			return parts[i+1]
		}
	}
	return ""
}

func validateTenantServerConfig(ctx context.Context, server srServerConfig) error {
	return validateTenantServerConfigWithLookup(ctx, server, net.DefaultResolver.LookupIPAddr)
}

func validateTenantServerConfigWithLookup(ctx context.Context, server srServerConfig, lookup serverIPLookup) error {
	parsed, err := url.Parse(strings.TrimSpace(server.URL))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" {
		return errors.New("tenant-scoped server URL must be absolute")
	}
	if !requiresSecureServerTransport(server, parsed) || strings.EqualFold(parsed.Scheme, "https") {
		return nil
	}
	if !strings.EqualFold(parsed.Scheme, "http") {
		return errors.New(secureTenantTransportRequirement)
	}
	_, err = safeAddressesForTenantURL(ctx, parsed, lookup)
	return err
}
