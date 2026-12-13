package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const srLegacyHealthPath = "/_subrouter/health"

type srV2Client struct {
	baseURL    string
	client     *http.Client
	server     srServerConfig
	token      string
	operations map[string]bool
}

type srV2HTTPError struct {
	StatusCode int
	Type       string
	Detail     string
}

func (e *srV2HTTPError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("server API v2 returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("server API v2 returned HTTP %d: %s", e.StatusCode, e.Detail)
}

type srV2DiscoveryKey struct {
	baseURL       string
	token         string
	privateSocket bool
}

type srV2DiscoveryResult struct {
	once       sync.Once
	operations map[string]bool
	err        error
	healthOnce sync.Once
	health     json.RawMessage
	healthErr  error
}

type srV2DiscoveryContextKey struct{}

func withSRV2Discovery(ctx context.Context) context.Context {
	if ctx.Value(srV2DiscoveryContextKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, srV2DiscoveryContextKey{}, new(sync.Map))
}

func (r srRunner) serverV2ClientAt(ctx context.Context, server srServerConfig, base string, timeout time.Duration, token string) (*srV2Client, error) {
	v2, err := r.serverV2Transport(server, base, timeout, token)
	if err != nil {
		return nil, err
	}
	result := v2.discoveryResult(ctx)
	result.once.Do(func() {
		result.operations, result.err = v2.discover(ctx, result)
	})
	if result.err != nil || result.operations == nil {
		return nil, result.err
	}
	v2.operations = result.operations
	return v2, nil
}

func (r srRunner) serverV2Transport(server srServerConfig, base string, timeout time.Duration, token string) (*srV2Client, error) {
	client, err := r.securedRequestClientForServer(server, base, timeout)
	if err != nil {
		return nil, err
	}
	if server.requestClient != nil {
		secured := *client
		secured.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &secured
	}
	return &srV2Client{baseURL: strings.TrimRight(base, "/"), client: client, server: server, token: token}, nil
}

func (c *srV2Client) discoveryResult(ctx context.Context) *srV2DiscoveryResult {
	result := new(srV2DiscoveryResult)
	if cache, ok := ctx.Value(srV2DiscoveryContextKey{}).(*sync.Map); ok {
		key := srV2DiscoveryKey{c.baseURL, c.token, c.server.requestClient != nil}
		actual, _ := cache.LoadOrStore(key, result)
		result = actual.(*srV2DiscoveryResult)
	}
	return result
}

func (c *srV2Client) readHealth(ctx context.Context, result *srV2DiscoveryResult, out any) error {
	result.healthOnce.Do(func() {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		result.healthErr = c.doJSON(probeCtx, http.MethodGet, srLegacyHealthPath, nil, &result.health, nil)
	})
	if result.healthErr != nil {
		return result.healthErr
	}
	return json.Unmarshal(result.health, out)
}

func (c *srV2Client) discover(ctx context.Context, result *srV2DiscoveryResult) (map[string]bool, error) {
	// Old daemons can proxy an unknown v2 path to a provider.
	var health struct {
		APIV2 bool `json:"api_v2"`
	}
	if err := c.readHealth(ctx, result, &health); err != nil || !health.APIV2 {
		return nil, ctx.Err()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var capabilities struct {
		Operations []string `json:"operations"`
	}
	if err := c.do(probeCtx, http.MethodGet, "/capabilities", nil, &capabilities); err != nil {
		return nil, err
	}
	if capabilities.Operations == nil {
		return nil, errors.New("server API v2 returned invalid capabilities")
	}
	operations := make(map[string]bool, len(capabilities.Operations))
	for _, operation := range capabilities.Operations {
		operations[operation] = true
	}
	return operations, nil
}

func (c *srV2Client) supports(method, path string) bool {
	return c != nil && c.operations[method+" "+path]
}

func (c *srV2Client) do(ctx context.Context, method, path string, body, out any) error {
	return c.doWithHeaders(ctx, method, path, body, out, nil)
}

func (c *srV2Client) request(ctx context.Context, method, path string, body any, headers http.Header) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, redactServerRequestError(fmt.Errorf("encode server API v2 request: %w", err), c.server)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, redactServerRequestError(err, c.server)
	}
	if headers != nil {
		request.Header = headers.Clone()
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet && method != http.MethodHead {
		// A replayable body plus Idempotency-Key permits transport retries.
		request.GetBody = nil
		if request.Body == nil && request.Header.Get("Idempotency-Key") != "" {
			request.Body = io.NopCloser(bytes.NewReader(nil))
		}
	}
	addServerBearer(request, c.token)
	return request, nil
}

func (c *srV2Client) doWithHeaders(ctx context.Context, method, path string, body, out any, headers http.Header) error {
	return c.doJSON(ctx, method, "/api/v2"+path, body, out, headers)
}

func (c *srV2Client) doJSON(ctx context.Context, method, path string, body, out any, headers http.Header) error {
	request, err := c.request(ctx, method, path, body, headers)
	if err != nil {
		return err
	}
	response, err := c.client.Do(request)
	if err != nil {
		return redactServerRequestError(err, c.server)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var wire struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		err := &srV2HTTPError{StatusCode: response.StatusCode}
		if json.NewDecoder(io.LimitReader(response.Body, 16<<10)).Decode(&wire) == nil {
			err.Type = wire.Error.Code
			if wire.Error.Message != "" {
				err.Detail = redactServerRequestError(errors.New(wire.Error.Message), c.server).Error()
			}
		}
		return err
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
		return nil
	}
	limit := int64(16 << 20)
	if path == srLegacyHealthPath {
		limit = 256 << 10
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, limit)).Decode(out); err != nil {
		return redactServerRequestError(fmt.Errorf("decode server API v2 response: %w", err), c.server)
	}
	return nil
}

func (r srRunner) serverV2Client(ctx context.Context, server srServerConfig, timeout time.Duration) (*srV2Client, error) {
	baseURL, err := serverControlBaseURL(server)
	if err != nil {
		return nil, err
	}
	return r.serverV2ClientAt(ctx, server, baseURL, timeout, serverAdminToken(server))
}

func (r srRunner) fetchLegacyServerHealth(ctx context.Context, server srServerConfig, out any) error {
	baseURL, err := serverControlBaseURL(server)
	if err != nil {
		return err
	}
	transport, err := r.serverV2Transport(server, baseURL, 10*time.Second, serverAdminToken(server))
	if err != nil {
		return err
	}
	return transport.readHealth(ctx, transport.discoveryResult(ctx), out)
}
