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

const srV2Base = "/api/v2"
const srLegacyHealthPath = "/_subrouter/health"

type srV2Client struct {
	baseURL    string
	client     *http.Client
	authorize  func(*http.Request)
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
	authorization string
	apiKey        string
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

func srV2ClientForAuth(ctx context.Context, baseURL string, authorize func(*http.Request), client *http.Client) (*srV2Client, error) {
	v2 := newSRV2Transport(baseURL, authorize, client)
	result, err := v2.discoveryResult(ctx)
	if err != nil {
		return nil, err
	}
	result.once.Do(func() {
		result.operations, result.err = v2.discover(ctx, result)
	})
	if result.err != nil || result.operations == nil {
		return nil, result.err
	}
	v2.operations = result.operations
	return v2, nil
}

func newSRV2Transport(baseURL string, authorize func(*http.Request), client *http.Client) *srV2Client {
	secured := *client
	secured.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &srV2Client{baseURL: strings.TrimRight(baseURL, "/"), client: &secured, authorize: authorize}
}

func (c *srV2Client) discoveryResult(ctx context.Context) (*srV2DiscoveryResult, error) {
	result := new(srV2DiscoveryResult)
	if cache, ok := ctx.Value(srV2DiscoveryContextKey{}).(*sync.Map); ok {
		probe, err := c.request(ctx, http.MethodGet, srLegacyHealthPath, nil, nil)
		if err != nil {
			return nil, err
		}
		key := srV2DiscoveryKey{c.baseURL, probe.Header.Get("Authorization"), probe.Header.Get("X-Api-Key")}
		actual, _ := cache.LoadOrStore(key, result)
		result = actual.(*srV2DiscoveryResult)
	}
	return result, nil
}

func (c *srV2Client) readHealth(ctx context.Context, result *srV2DiscoveryResult, out any) error {
	result.healthOnce.Do(func() {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		result.healthErr = c.do(probeCtx, http.MethodGet, srLegacyHealthPath, nil, &result.health)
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
	if err := c.do(probeCtx, http.MethodGet, srV2Base+"/capabilities", nil, &capabilities); err != nil {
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
	return c != nil && c.operations[method+" "+strings.TrimPrefix(path, srV2Base)]
}

func (c *srV2Client) do(ctx context.Context, method, path string, body, out any) error {
	return c.doWithHeaders(ctx, method, path, body, out, nil)
}

func (c *srV2Client) request(ctx context.Context, method, path string, body any, headers http.Header) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode server API v2 request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, redactServerRequestError(err, srServerConfig{URL: c.baseURL})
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
	if c.authorize != nil {
		c.authorize(request)
	}
	return request, nil
}

func (c *srV2Client) doWithHeaders(ctx context.Context, method, path string, body, out any, headers http.Header) error {
	request, err := c.request(ctx, method, path, body, headers)
	if err != nil {
		return err
	}
	config := srServerConfig{
		URL: c.baseURL, AdminToken: strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "),
		AccountImportToken: request.Header.Get("X-Api-Key"),
	}
	response, err := c.client.Do(request)
	if err != nil {
		return redactServerRequestError(err, config)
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
				err.Detail = redactServerRequestError(errors.New(wire.Error.Message), config).Error()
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
		return fmt.Errorf("decode server API v2 response: %w", err)
	}
	return nil
}

func (r srRunner) serverV2Client(ctx context.Context, server srServerConfig, timeout time.Duration) (*srV2Client, error) {
	baseURL, err := serverControlBaseURL(server)
	if err != nil {
		return nil, err
	}
	return r.serverV2ClientAt(ctx, server, baseURL, timeout, addServerAdminAuth)
}

func (r srRunner) fetchLegacyServerHealth(ctx context.Context, server srServerConfig, out any) error {
	baseURL, err := serverControlBaseURL(server)
	if err != nil {
		return err
	}
	client, err := r.securedRequestClientForServer(server, baseURL, 10*time.Second)
	if err != nil {
		return err
	}
	transport := newSRV2Transport(baseURL, func(request *http.Request) { addServerAdminAuth(request, server) }, client)
	result, err := transport.discoveryResult(ctx)
	if err != nil {
		return err
	}
	return transport.readHealth(ctx, result, out)
}
