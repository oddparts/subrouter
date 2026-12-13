// Command subrouter-transport-observer proxies HTTP and WebSocket traffic
// and records transport metadata.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type transportEvent struct {
	Kind         string `json:"kind"`
	Timestamp    string `json:"timestamp"`
	Transport    string `json:"transport,omitempty"`
	Method       string `json:"method,omitempty"`
	Path         string `json:"path,omitempty"`
	RequestID    string `json:"request_id,omitempty"`
	ConnectionID string `json:"connection_id,omitempty"`
	Direction    string `json:"direction,omitempty"`
	Bytes        int64  `json:"bytes,omitempty"`
	StatusCode   int    `json:"status_code,omitempty"`
}

type eventRecorder struct {
	mu     sync.Mutex
	writer io.Writer
}

func (r *eventRecorder) record(event transportEvent) {
	event.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	r.mu.Lock()
	defer r.mu.Unlock()
	_ = json.NewEncoder(r.writer).Encode(event)
}

type observer struct {
	recorder              *eventRecorder
	requestSeq            atomic.Uint64
	connectionSeq         atomic.Uint64
	connectionsMu         sync.Mutex
	connections           map[string]string
	upstreamConnectionsMu sync.Mutex
	upstreamConnections   map[string]*countingUpstreamConn
}

func newObserver(events io.Writer) *observer {
	return &observer{
		recorder:            &eventRecorder{writer: events},
		connections:         make(map[string]string),
		upstreamConnections: make(map[string]*countingUpstreamConn),
	}
}

func (o *observer) emit(event transportEvent) {
	o.recorder.record(event)
}

func socketEndpointID(endpoint string) string {
	endpoint = strings.ToLower(strings.TrimSpace(endpoint))
	if endpoint == "" {
		return ""
	}
	hash := sha256.Sum256([]byte(endpoint))
	return hex.EncodeToString(hash[:])
}

func (o *observer) registerUpstreamConnection(connection net.Conn, meta requestEvidence) *countingUpstreamConn {
	if connection == nil || connection.LocalAddr() == nil {
		return nil
	}
	id := socketEndpointID(connection.LocalAddr().String())
	if id == "" {
		return nil
	}
	wrapped := &countingUpstreamConn{Conn: connection, observer: o, id: id}
	o.upstreamConnectionsMu.Lock()
	o.upstreamConnections[id] = wrapped
	o.upstreamConnectionsMu.Unlock()
	if meta.requestID != "" {
		event := meta.event("upstream_connection_opened")
		event.ConnectionID = id
		o.emit(event)
	}
	return wrapped
}

func (o *observer) bindUpstreamConnection(connection net.Conn, meta requestEvidence) *countingUpstreamConn {
	if connection == nil || connection.LocalAddr() == nil {
		return nil
	}
	id := socketEndpointID(connection.LocalAddr().String())
	if id == "" {
		return nil
	}
	o.upstreamConnectionsMu.Lock()
	wrapped := o.upstreamConnections[id]
	o.upstreamConnectionsMu.Unlock()
	if wrapped == nil {
		return nil
	}
	wrapped.bind(meta)
	event := meta.event("upstream_connection_used")
	event.ConnectionID = id
	o.emit(event)
	return wrapped
}

func (o *observer) forgetUpstreamConnection(id string, connection *countingUpstreamConn) {
	if id == "" || connection == nil {
		return
	}
	o.upstreamConnectionsMu.Lock()
	if o.upstreamConnections[id] == connection {
		delete(o.upstreamConnections, id)
	}
	o.upstreamConnectionsMu.Unlock()
}

func (o *observer) requestID() string {
	return fmt.Sprintf("request-%06d", o.requestSeq.Add(1))
}

func (o *observer) connectionID(request *http.Request) string {
	// Hash the endpoint so the evidence omits the address.
	key := request.RemoteAddr
	if key == "" {
		key = fmt.Sprintf("request:%p", request)
	}
	o.connectionsMu.Lock()
	defer o.connectionsMu.Unlock()
	if id := o.connections[key]; id != "" {
		return id
	}
	id := socketEndpointID(key)
	if id == "" {
		id = fmt.Sprintf("connection-%06d", o.connectionSeq.Add(1))
	}
	o.connections[key] = id
	o.emit(transportEvent{Kind: "connection_opened", ConnectionID: id})
	return id
}

func (o *observer) closeConnection(remoteAddress string) {
	key := strings.TrimSpace(remoteAddress)
	if key == "" {
		return
	}
	o.connectionsMu.Lock()
	id := o.connections[key]
	delete(o.connections, key)
	o.connectionsMu.Unlock()
	if id != "" {
		o.emit(transportEvent{Kind: "connection_closed", ConnectionID: id})
	}
}

func observedTransport(request *http.Request) string {
	if headerHasToken(request.Header, "Connection", "upgrade") &&
		strings.EqualFold(strings.TrimSpace(request.Header.Get("Upgrade")), "websocket") {
		return "websocket"
	}
	return "http"
}

func headerHasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for _, candidate := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(candidate), token) {
				return true
			}
		}
	}
	return false
}

// observedPath returns only a fixed route template. In particular, tenant and
// lease identifiers are removed even if a caller sends them to the observer.
func observedPath(raw string) string {
	parts := strings.Split(strings.TrimPrefix(raw, "/"), "/")
	if len(parts) >= 2 && parts[0] == "t" {
		parts = parts[2:]
	}
	path := "/" + strings.Join(parts, "/")
	switch path {
	case "/v1/responses", "/responses", "/api/subrouter/leases", "/_subrouter/leases", "/_subrouter/health", "/_subrouter/ready":
		return path
	}
	if strings.HasPrefix(path, "/api/subrouter/leases/") && strings.HasSuffix(path, "/events") {
		return "/api/subrouter/leases/:id/events"
	}
	if strings.HasPrefix(path, "/_subrouter/leases/") && strings.HasSuffix(path, "/events") {
		return "/_subrouter/leases/:id/events"
	}
	return "/other"
}

type requestEvidence struct {
	transport    string
	method       string
	path         string
	requestID    string
	connectionID string
}

type requestEvidenceContextKey struct{}

func (m requestEvidence) event(kind string) transportEvent {
	return transportEvent{
		Kind:         kind,
		Transport:    m.transport,
		Method:       m.method,
		Path:         m.path,
		RequestID:    m.requestID,
		ConnectionID: m.connectionID,
	}
}

type countingReadCloser struct {
	io.ReadCloser
	observer *observer
	meta     requestEvidence
}

func (r *countingReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		event := r.meta.event("request_chunk")
		event.Direction = "client_to_upstream"
		event.Bytes = int64(n)
		r.observer.emit(event)
	}
	return n, err
}

type countingResponseWriter struct {
	http.ResponseWriter
	observer   *observer
	meta       requestEvidence
	statusCode int
}

func (w *countingResponseWriter) WriteHeader(statusCode int) {
	w.ResponseWriter.WriteHeader(statusCode)
	if statusCode >= http.StatusOK || statusCode == http.StatusSwitchingProtocols {
		w.recordFinalStatus(statusCode)
	}
}

func (w *countingResponseWriter) Write(p []byte) (int, error) {
	if w.statusCode == 0 {
		w.recordFinalStatus(http.StatusOK)
	}

	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		event := w.meta.event("response_chunk")
		event.Direction = "upstream_to_client"
		event.Bytes = int64(n)
		w.observer.emit(event)
	}
	return n, err
}

func (w *countingResponseWriter) recordFinalStatus(statusCode int) {
	if w.statusCode != 0 {
		return
	}
	w.statusCode = statusCode
	event := w.meta.event("response_status")
	event.StatusCode = statusCode
	w.observer.emit(event)
}

func (w *countingResponseWriter) finish() {
	if w.statusCode == 0 {
		w.recordFinalStatus(http.StatusOK)
	}
}

func (w *countingResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *countingResponseWriter) Push(target string, options *http.PushOptions) error {
	if pusher, ok := w.ResponseWriter.(http.Pusher); ok {
		return pusher.Push(target, options)
	}
	return http.ErrNotSupported
}

func (w *countingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	connection, buffered, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, err
	}
	w.recordFinalStatus(http.StatusSwitchingProtocols)
	// ReverseProxy writes the HTTP 101 control response through buffered. The
	// wrapped connection sees only post-handshake WebSocket frame bytes.
	return &countingConn{Conn: connection, observer: w.observer, meta: w.meta}, buffered, nil
}

type countingConn struct {
	net.Conn
	observer *observer
	meta     requestEvidence
	closed   atomic.Bool
}

type countingUpstreamConn struct {
	net.Conn
	observer *observer
	id       string
	metaMu   sync.RWMutex
	meta     requestEvidence
	bound    bool
	closed   atomic.Bool
}

func (c *countingUpstreamConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.emitChunk("upstream_response_chunk", "upstream_to_observer", n)
	}
	return n, err
}

func (c *countingUpstreamConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.emitChunk("upstream_request_chunk", "observer_to_upstream", n)
	}
	return n, err
}

func (c *countingUpstreamConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		c.observer.forgetUpstreamConnection(c.id, c)
	}
	return c.Conn.Close()
}

func (c *countingUpstreamConn) bind(meta requestEvidence) {
	c.metaMu.Lock()
	c.meta = meta
	c.bound = true
	c.metaMu.Unlock()
}

func (c *countingUpstreamConn) unbind(requestID string) {
	c.metaMu.Lock()
	if c.bound && c.meta.requestID == requestID {
		c.meta = requestEvidence{}
		c.bound = false
	}
	c.metaMu.Unlock()
}

func (c *countingUpstreamConn) emitChunk(kind, direction string, bytes int) {
	c.metaMu.RLock()
	meta, bound := c.meta, c.bound
	c.metaMu.RUnlock()
	if !bound {
		return
	}
	event := meta.event(kind)
	event.ConnectionID = c.id
	event.Direction = direction
	event.Bytes = int64(bytes)
	c.observer.emit(event)
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		event := c.meta.event("request_chunk")
		event.Direction = "client_to_upstream"
		event.Bytes = int64(n)
		c.observer.emit(event)
	}
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		event := c.meta.event("response_chunk")
		event.Direction = "upstream_to_client"
		event.Bytes = int64(n)
		c.observer.emit(event)
	}
	return n, err
}

func (c *countingConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		c.observer.closeConnection(c.Conn.RemoteAddr().String())
	}
	return c.Conn.Close()
}

func newObserverHTTPTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The observer records bytes on one physical connection. HTTP/2 can
	// multiplex unrelated requests on that connection, so constrain this
	// transport to pooled HTTP/1.1 and bind its metadata at GotConn time.
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	} else {
		transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return transport
}

func newObserverHandler(upstream *url.URL, events io.Writer) http.Handler {
	return newObserver(events).handler(upstream)
}

func (observation *observer) handler(upstream *url.URL) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	transport := newObserverHTTPTransport()
	dialer := &net.Dialer{}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		connection, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		meta, ok := ctx.Value(requestEvidenceContextKey{}).(requestEvidence)
		if !ok {
			return connection, nil
		}
		if wrapped := observation.registerUpstreamConnection(connection, meta); wrapped != nil {
			return wrapped, nil
		}
		return connection, nil
	}
	proxy.Transport = &upstreamEvidenceTransport{
		base:        transport,
		observation: observation,
	}
	originalDirector := proxy.Director
	proxy.Director = func(request *http.Request) {
		originalDirector(request)
		request.Host = upstream.Host
		if !headerHasToken(request.Header, "Connection", "upgrade") {
			request.Close = true
		}
	}
	proxy.FlushInterval = -1
	proxy.ErrorLog = log.New(io.Discard, "", 0)
	proxy.ErrorHandler = func(w http.ResponseWriter, request *http.Request, _ error) {
		if value := request.Context().Value(requestEvidenceContextKey{}); value != nil {
			meta := value.(requestEvidence)
			observation.emit(meta.event("proxy_error"))
		}
		http.Error(w, "upstream transport failed", http.StatusBadGateway)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/_observer/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		meta := requestEvidence{
			transport:    observedTransport(request),
			method:       request.Method,
			path:         observedPath(request.URL.EscapedPath()),
			requestID:    observation.requestID(),
			connectionID: observation.connectionID(request),
		}
		observation.emit(meta.event("request_started"))
		if request.Body != nil {
			request.Body = &countingReadCloser{ReadCloser: request.Body, observer: observation, meta: meta}
		}
		request = request.WithContext(context.WithValue(request.Context(), requestEvidenceContextKey{}, meta))
		responseWriter := &countingResponseWriter{ResponseWriter: w, observer: observation, meta: meta}
		proxy.ServeHTTP(responseWriter, request)
		responseWriter.finish()
		observation.emit(meta.event("request_completed"))
	})
}

type upstreamEvidenceTransport struct {
	base        http.RoundTripper
	observation *observer
}

func (transport *upstreamEvidenceTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	meta, ok := request.Context().Value(requestEvidenceContextKey{}).(requestEvidence)
	if !ok || transport.observation == nil {
		return transport.base.RoundTrip(request)
	}
	var bound *countingUpstreamConn
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if bound != nil {
			bound.unbind(meta.requestID)
		}
		bound = transport.observation.bindUpstreamConnection(info.Conn, meta)
	}}
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), trace))
	response, err := transport.base.RoundTrip(request)
	if err != nil {
		if bound != nil {
			bound.unbind(meta.requestID)
		}
		return nil, err
	}
	if bound == nil || response == nil || response.Body == nil {
		if bound != nil {
			bound.unbind(meta.requestID)
		}
		return response, nil
	}
	binding := &upstreamEvidenceBinding{connection: bound, requestID: meta.requestID}
	if body, ok := response.Body.(io.ReadWriteCloser); ok {
		response.Body = &upstreamReadWriteCloser{ReadWriteCloser: body, binding: binding}
	} else {
		response.Body = &upstreamReadCloser{ReadCloser: response.Body, binding: binding}
	}
	return response, nil
}

type upstreamEvidenceBinding struct {
	connection *countingUpstreamConn
	requestID  string
	once       sync.Once
}

func (binding *upstreamEvidenceBinding) release() {
	if binding == nil || binding.connection == nil {
		return
	}
	binding.once.Do(func() {
		binding.connection.unbind(binding.requestID)
	})
}

type upstreamReadCloser struct {
	io.ReadCloser
	binding *upstreamEvidenceBinding
}

func (body *upstreamReadCloser) Read(p []byte) (int, error) {
	n, err := body.ReadCloser.Read(p)
	if err != nil {
		body.binding.release()
	}
	return n, err
}

func (body *upstreamReadCloser) Close() error {
	err := body.ReadCloser.Close()
	body.binding.release()
	return err
}

type upstreamReadWriteCloser struct {
	io.ReadWriteCloser
	binding *upstreamEvidenceBinding
}

func (body *upstreamReadWriteCloser) Read(p []byte) (int, error) {
	n, err := body.ReadWriteCloser.Read(p)
	if err != nil {
		body.binding.release()
	}
	return n, err
}

func (body *upstreamReadWriteCloser) Close() error {
	err := body.ReadWriteCloser.Close()
	body.binding.release()
	return err
}

func validateObserverUpstream(upstream *url.URL) error {
	if upstream == nil || upstream.Host == "" {
		return fmt.Errorf("--upstream must include a host")
	}
	if upstream.Scheme != "http" && upstream.Scheme != "https" {
		return fmt.Errorf("--upstream must be an http or https URL")
	}
	if upstream.User != nil {
		return fmt.Errorf("--upstream must not contain user information")
	}
	return nil
}

func readPrivateValue(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("private input is not a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("private input permissions must be 0600 or stricter")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func writePrivateFile(path string, contents []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".private-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return err
	}
	if _, err := temporary.Write(contents); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, path)
}

func runProxy(args []string) error {
	flags := flag.NewFlagSet("proxy", flag.ContinueOnError)
	listenAddress := flags.String("listen", "127.0.0.1:0", "loopback address to listen on")
	upstreamValue := flags.String("upstream", "", "upstream HTTP URL")
	upstreamFile := flags.String("upstream-file", "", "0600 file containing the upstream HTTP URL")
	eventPath := flags.String("events", "", "JSONL evidence path")
	readyPath := flags.String("ready-file", "", "optional 0600 file receiving the bound address")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*upstreamValue) != "" && strings.TrimSpace(*upstreamFile) != "" {
		return fmt.Errorf("use only one of --upstream and --upstream-file")
	}
	if strings.TrimSpace(*upstreamFile) != "" {
		value, err := readPrivateValue(*upstreamFile)
		if err != nil {
			return fmt.Errorf("read upstream file: %w", err)
		}
		*upstreamValue = value
	}
	if strings.TrimSpace(*upstreamValue) == "" {
		return fmt.Errorf("--upstream or --upstream-file is required")
	}
	if strings.TrimSpace(*eventPath) == "" {
		return fmt.Errorf("--events is required")
	}
	upstream, err := url.Parse(*upstreamValue)
	if err != nil {
		return fmt.Errorf("parse upstream URL")
	}
	if err := validateObserverUpstream(upstream); err != nil {
		return err
	}
	events, err := os.OpenFile(*eventPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open evidence file: %w", err)
	}
	defer events.Close()
	if err := events.Chmod(0o600); err != nil {
		return fmt.Errorf("protect evidence file")
	}
	listener, err := net.Listen("tcp", *listenAddress)
	if err != nil {
		return err
	}
	defer listener.Close()
	if !listener.Addr().(*net.TCPAddr).IP.IsLoopback() {
		return fmt.Errorf("observer must listen on loopback")
	}
	if *readyPath != "" {
		if err := writePrivateFile(*readyPath, []byte(listener.Addr().String()+"\n")); err != nil {
			return fmt.Errorf("write ready file: %w", err)
		}
	}
	observation := newObserver(events)
	server := &http.Server{
		Handler:           observation.handler(upstream),
		ReadHeaderTimeout: 10 * time.Second,
		ConnState: func(conn net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				observation.closeConnection(conn.RemoteAddr().String())
			}
		},
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func main() {
	args := os.Args[1:]
	command := "proxy"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command = args[0]
		args = args[1:]
	}
	var err error
	switch command {
	case "proxy":
		err = runProxy(args)
	default:
		err = fmt.Errorf("unknown command %q", command)
	}
	if err != nil {
		// Errors returned by this command are designed to contain only fixed
		// labels. Never add upstream URLs or child output here.
		fmt.Fprintf(os.Stderr, "subrouter transport observer: %v\n", err)
		os.Exit(1)
	}
}
