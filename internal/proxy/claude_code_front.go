package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"

	"oddparts.dev/subrouter/session"
)

const (
	claudeCodeMaxBody             = 64 << 20
	claudeCodeRetries             = 3
	claudeCodeTestedClientVersion = "2.1.332"
	classifierPreamble            = "You are a security monitor for autonomous AI coding agents"
)

var (
	ccOverflowPattern  = regexp.MustCompile(`(?i)context[ _-]?(length|window)|maximum context|too many tokens|prompt is too long|input is too long|exceeds? .*(context|token)`)
	ccEffortPattern    = regexp.MustCompile(`(?i)reasoning_effort'? must be one of:?\s*([^"}]+)`)
	ccThinkingRequired = regexp.MustCompile(`(?i)enable_thinking.*restricted to true`)
	// An OpenAI-compatible endpoint that does not know Qwen's enable_thinking switch.
	ccUnknownThinkingParam = regexp.MustCompile(`(?i)(unrecognized|unknown|unexpected|extra|not (permitted|allowed|supported)).{0,60}enable_thinking|enable_thinking.{0,60}(unrecognized|unknown|unexpected|not (permitted|allowed|supported))`)
	ccSafeguardBeta        = regexp.MustCompile(`^(afk-mode|dangerous-tool-use)-`)
)

// claudeCodeMount is the base path Claude Code is pointed at. Only requests under it reach the front door, so the
// root and every other client keep plain forwarding.
const claudeCodeMount = "/claude-code"

// claudeCodeMounted strips the mount from a request under it. The second result reports whether it was there.
func claudeCodeMounted(r *http.Request) (*http.Request, bool) {
	rest, ok := strings.CutPrefix(r.URL.Path, claudeCodeMount)
	if !ok || rest != "" && !strings.HasPrefix(rest, "/") {
		return r, false
	}
	if rest == "" {
		rest = "/"
	}
	u := *r.URL
	u.Path, u.RawPath = rest, ""
	stripped := r.Clone(r.Context())
	stripped.URL = &u
	stripped.RequestURI = u.RequestURI()
	return stripped, true
}

func ccContextOverflow(text string) bool { return ccOverflowPattern.MatchString(text) }

// serveClaudeCode handles a mounted Claude Code request that needs more than plain forwarding and reports whether
// it did. A Claude request it changes is handed back to the normal pipeline with its new body.
func (s Server) serveClaudeCode(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("X-Subrouter-Claude-Code-Compatibility", claudeCodeTestedClientVersion)
	path := r.URL.Path
	if r.Method == http.MethodGet && path == "/v1/models" && r.URL.Query().Get("after_id") == "" && r.URL.Query().Get("before_id") == "" {
		s.claudeCode = s.claudeCodeScope(r)
		routes := s.claudeCodeRoutes(r.Context())
		if logical := s.claudeCodeLogical(r); logical != nil && logical.lease != nil {
			routes = slices.DeleteFunc(routes, func(route claudeCodeRoute) bool { return route.Name != "codex" })
		}
		s.serveClaudeCodeModels(w, r, routes)
		return true
	}
	if r.Method != http.MethodPost || (path != "/v1/messages" && path != "/v1/messages/count_tokens") || r.Body == nil {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, claudeCodeMaxBody+1))
	_ = r.Body.Close()
	restore := func(body []byte) {
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		r.ContentLength = int64(len(body))
		r.Header.Set("Content-Length", fmt.Sprint(len(body)))
	}
	if len(raw) > claudeCodeMaxBody {
		writeCCError(w, http.StatusRequestEntityTooLarge, "request_too_large", fmt.Sprintf("request body exceeds %d bytes", claudeCodeMaxBody))
		return true
	}
	var req ccRequest
	if err != nil || json.Unmarshal(raw, &req) != nil {
		restore(raw)
		return false
	}
	s.claudeCode = s.claudeCodeScope(r)
	model := stringField(req, "model")
	sessionID, agentID := r.Header.Get("X-Claude-Code-Session-Id"), r.Header.Get("X-Claude-Code-Agent-Id")
	classifier := ccIsClassifier(req)
	if classifier && !s.ClaudeCodeClassifyWithSessionModel && strings.HasPrefix(model, claudeCodeModelPrefix) {
		writeCCError(w, http.StatusBadRequest, "invalid_request_error", "the default classifier requires a Claude model")
		return true
	}
	// Auto mode's own classifier calls carry no agent id, so the session's main-loop model judges subagents' actions too.
	if classifier && s.ClaudeCodeClassifyWithSessionModel && sessionID != "" {
		if main := s.claudeCode.mainModel(sessionID); main != "" {
			req["model"], model = main, main
		}
	}
	// A known classifier's model is a client placeholder. Validate the actual
	// selected backend after resolving session intent, before changing state.
	if err := s.validateClaudeCodeLease(r, raw, model, classifier); err != nil {
		writeCCError(w, http.StatusForbidden, "permission_error", err.Error())
		return true
	}
	route, id, alias := parseClaudeCodeModel(model)
	var requestedRoute claudeCodeRoute
	if route != "claude" {
		current, ok := s.claudeCodeRoute(r.Context(), route)
		if !ok {
			writeCCError(w, http.StatusBadRequest, "invalid_request_error", "the selected model route is unavailable")
			return true
		}
		requestedRoute = current
		if _, err := s.claudeCodeLeaseRoute(r, current); err != nil {
			writeCCError(w, http.StatusForbidden, "permission_error", err.Error())
			return true
		}
	}
	if s.ClaudeCodeClassifyWithSessionModel && !classifier && path == "/v1/messages" && sessionID != "" && agentID == "" {
		s.claudeCode.setMain(sessionID, alias)
	}
	if route == "claude" {
		if !ccForeignThinking(req) {
			if classifier {
				body, _ := json.Marshal(req)
				restore(body)
			} else {
				restore(raw)
			}
			return false
		}
		ccKeepThinking(req, func(b map[string]any) bool {
			sig := stringField(b, "signature")
			return b["type"] == "redacted_thinking" || sig != "" && !ccTaggedSignature(sig)
		})
		body, _ := json.Marshal(req)
		restore(body)
		return false
	}
	// WebSearch's own request carries only Anthropic's server tool, which only Claude can run.
	if ccHasServerWebSearch(req) {
		if search := s.claudeCodeSearchModel(r); search != "" {
			req["model"] = search
			ccKeepThinking(req, func(map[string]any) bool { return false })
			body, _ := json.Marshal(req)
			restore(body)
			return false
		}
	}
	// Each physical inference send spends from one inbound operation's budget.
	// Catalog GETs keep their separate observation deadline and do not spend it.
	if path == "/v1/messages" {
		maxAttempts := replayablePostMaxAttempts
		if subrouterNoRetryRequest(r) {
			maxAttempts = 1
		}
		r = r.WithContext(withRecoveryBudget(r.Context(), maxAttempts))
	}
	original, _ := json.Marshal(req)
	type ccCandidate struct {
		route     claudeCodeRoute
		id, alias string
	}
	var candidates []ccCandidate
	aliases := []string{alias}
	if recoveryMaySwitchRoute(r) && s.CredentialBroker == nil {
		aliases = s.claudeCode.failover(alias)
	}
	for _, candidate := range aliases {
		routeName, candidateID, candidateAlias := parseClaudeCodeModel(candidate)
		if target, ok := s.claudeCodeRoute(r.Context(), routeName); ok &&
			target.AccountProvider == requestedRoute.AccountProvider && target.AuthMode == requestedRoute.AuthMode {
			if bound, err := s.claudeCodeLeaseRoute(r, target); err == nil {
				candidates = append(candidates, ccCandidate{bound, candidateID, candidateAlias})
			}
		}
	}
	served := false
	for i, c := range candidates {
		var attempt ccRequest
		_ = json.Unmarshal(original, &attempt)
		if i > 0 {
			s.ccLog("claude code model moving to another route", "from", alias, "to", c.alias)
		}
		if s.serveClaudeCodeModel(w, r, attempt, path, c.route, c.id, c.alias, classifier, i == len(candidates)-1) {
			served = true
			break
		}
	}
	if !served {
		writeCCError(w, http.StatusBadRequest, "invalid_request_error", "subrouter has no route "+route+" for model "+model+" ("+id+")")
	}
	return true
}

func ccIsClassifier(req ccRequest) bool {
	if len(ccTools(req)) > 0 {
		return false
	}
	for _, b := range ccBlocks(req["system"]) {
		if strings.HasPrefix(stringField(b, "text"), classifierPreamble) {
			return true
		}
	}
	return false
}

// serveClaudeCodeModel answers one route's attempt. Unless last, a refusal another route might not share is left
// unwritten and reported as false.
func (s Server) serveClaudeCodeModel(w http.ResponseWriter, r *http.Request, req ccRequest, path string, route claudeCodeRoute, id, alias string, classifier, last bool) bool {
	ccResolveDeferredTools(req)
	var finish func(map[string]any) map[string]any
	if classifier {
		finish = ccPrepareClassifier(req)
	}
	// Only Anthropic runs auto mode's server-side checks; with no results back, Claude Code runs its own classifier.
	delete(req, "safeguards")
	tag := claudeCodeModelPrefix + route.Name + ":"
	ccKeepThinking(req, func(b map[string]any) bool {
		sig := stringField(b, "signature")
		switch route.API {
		case claudeCodeAPIResponses:
			if strings.HasPrefix(sig, tag+claudeCodeReasoningSignature) {
				b["signature"] = strings.TrimPrefix(sig, tag)
				return true
			}
		case claudeCodeAPIMessages:
			if strings.HasPrefix(sig, tag) {
				b["signature"] = strings.TrimPrefix(sig, tag)
				return true
			}
		}
		return false
	})
	if !s.claudeCode.known(alias) {
		s.claudeCodeRouteModels(r, route)
		// One look is enough: a route whose catalog cannot be read must not be re-read on every message.
		s.claudeCode.learn(alias, func(*claudeCodeFacts) {})
	}
	facts := s.claudeCode.factsFor(alias)
	if facts.Images != nil && !*facts.Images && claudeCodeUnsupportedImages(req) {
		if !last {
			return false
		}
		writeCCError(w, http.StatusBadRequest, "invalid_request_error", "this model does not support images; select an image-capable model")
		return true
	}
	unsupportedThinking := facts.Thinking && ccThinkingOff(req) ||
		facts.NoThinkingParam && claudeCodeExplicitThinking(req) ||
		route.API == claudeCodeAPIResponses && ccThinkingOff(req) && !slices.Contains(facts.Efforts, "none")
	if !claudeCodeCompatibleEffort(req, facts) || unsupportedThinking {
		writeCCError(w, http.StatusBadRequest, "invalid_request_error", "this model does not support the requested thinking or effort setting")
		return true
	}
	// The raw estimate overcounts JSON-heavy requests; each reply's real input count calibrates it per model.
	estimate := ccEstimateTokens(req)
	tokens := estimate
	if facts.Ratio > 0 {
		tokens = int(float64(estimate) * facts.Ratio)
	}
	if path == "/v1/messages/count_tokens" {
		writeCCJSON(w, http.StatusOK, map[string]any{"input_tokens": tokens})
		return true
	}
	// Claude Code assumes a 1M window for ids it does not know; this error text is the one it compacts on.
	if facts.Window > 0 && tokens > facts.Window {
		s.ccLog("claude code request over the model's window", "model", alias, "tokens", tokens, "window", facts.Window)
		writeCCError(w, http.StatusBadRequest, "invalid_request_error", fmt.Sprintf("prompt is too long: %d tokens > %d maximum", tokens, facts.Window))
		return true
	}
	stream, _ := req["stream"].(bool)
	tried := map[string]bool{}
	for attempt := 0; ; attempt++ {
		if facts.Efforts != nil && route.API == claudeCodeAPIMessages && ccEffort(req) != "" {
			cfg, _ := req["output_config"].(map[string]any)
			cfg["effort"] = ccEffortFor(ccEffort(req), facts.Efforts)
		}
		resp := s.claudeCodeForward(r, req, route, id, facts)
		if resp.status == http.StatusOK {
			switch {
			case route.API == claudeCodeAPIMessages && finish == nil:
				s.claudeCode.calibrate(alias, estimate, ccPipeMessages(w, resp, tag))
			case route.API == claudeCodeAPIMessages:
				msg, err := ccReadCompleteMessage(resp, tag)
				if err != nil {
					writeCCError(w, http.StatusBadGateway, "api_error", "upstream classifier message did not complete")
					return true
				}
				s.claudeCode.calibrate(alias, estimate, ccUsageInput(msg["usage"]))
				writeCCJSON(w, http.StatusOK, finish(msg))
			default:
				e := newCCEmitter(w, stringField(req, "model"), stream && finish == nil)
				e.overflow = ccOverflowText(tokens, facts.Window)
				e.reasoningTag = tag
				if route.API == claudeCodeAPIChat {
					ccChatStream(resp.body, e)
				} else {
					ccResponsesStream(resp.body, e)
				}
				resp.close()
				if e.failed == nil {
					s.claudeCode.calibrate(alias, estimate, ccUsageInput(e.usage))
				}
				if !e.stream {
					if e.failed != nil {
						writeCCJSON(w, http.StatusBadRequest, map[string]any{"type": "error", "error": e.failed})
					} else if finish != nil {
						writeCCJSON(w, http.StatusOK, finish(e.message()))
					} else {
						writeCCJSON(w, http.StatusOK, e.message())
					}
				}
			}
			return true
		}
		text := string(resp.readAll())
		if attempt < claudeCodeRetries && !subrouterNoRetryRequest(r) && recoveryBudgetAvailable(r.Context()) && resp.status == http.StatusBadRequest {
			if m := ccEffortPattern.FindStringSubmatch(text); m != nil && !tried["effort"] {
				tried["effort"] = true
				allowed := regexp.MustCompile(`[a-z]+`).FindAllString(m[1], -1)
				s.ccLog("claude code model limits effort; retrying", "model", alias, "efforts", strings.Join(allowed, ","))
				facts.Efforts = allowed
				if claudeCodeCompatibleEffort(req, facts) {
					continue
				}
			}
			if route.API == claudeCodeAPIChat && ccUnknownThinkingParam.MatchString(text) && !tried["thinking-param"] && !claudeCodeExplicitThinking(req) {
				tried["thinking-param"] = true
				s.ccLog("claude code provider rejects enable_thinking; retrying without it", "model", alias)
				s.claudeCode.learn(alias, func(f *claudeCodeFacts) { f.NoThinkingParam = true })
				facts.NoThinkingParam = true
				continue
			}
			if ccThinkingRequired.MatchString(text) {
				if route.API == claudeCodeAPIChat && !claudeCodeExplicitThinking(req) && !tried["thinking"] {
					tried["thinking"] = true
					facts.Thinking = true
					continue
				}
			}
		}
		if s.Logger != nil {
			s.Logger.Warn("claude code upstream refused the request", "route", route.Name, "model", alias, "status", resp.status)
		}
		if !last && recoveryMaySwitchRoute(r) && s.CredentialBroker == nil && recoveryBudgetAvailable(r.Context()) {
			if decision, observed := recoveryOutcome(r.Context()); observed && decision.allowsAlternate() {
				return false
			}
		}
		writeCCUpstreamError(w, route.Name, resp, text, tokens, facts.Window)
		return true
	}
}

func (s Server) ccLog(msg string, args ...any) {
	if s.Logger != nil {
		s.Logger.Info(msg, args...)
	}
}

// ccUsageInput is the whole prompt a Messages usage block counts, cached parts included.
func ccUsageInput(usage any) int {
	u, _ := usage.(map[string]any)
	return ccInt(u["input_tokens"]) + ccInt(u["cache_read_input_tokens"]) + ccInt(u["cache_creation_input_tokens"])
}

// ccPrepareClassifier fits auto mode's classifier call to models that reason before answering and may ignore stop sequences.
func ccPrepareClassifier(req ccRequest) func(map[string]any) map[string]any {
	stops, _ := req["stop_sequences"].([]any)
	req["max_tokens"] = max(ccInt(req["max_tokens"]), 4096)
	// This recognized client control operation has its own bounded reasoning
	// policy. Ordinary inference preserves explicit thinking/effort settings.
	delete(req, "thinking")
	effort := "medium"
	if len(stops) > 0 {
		effort = "low"
	}
	cfg, _ := req["output_config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}
	cfg["effort"] = effort
	req["output_config"] = cfg
	req["stream"] = false
	return func(msg map[string]any) map[string]any {
		kept := []any{}
		for _, item := range ccBlocks(msg["content"]) {
			if item["type"] != "text" {
				continue
			}
			text := stringField(item, "text")
			for _, s := range stops {
				stop, _ := s.(string)
				if i := strings.Index(text, stop); stop != "" && i >= 0 {
					text = text[:i]
					msg["stop_reason"], msg["stop_sequence"] = "stop_sequence", stop
				}
			}
			item["text"] = text
			kept = append(kept, item)
		}
		msg["content"] = kept
		return msg
	}
}

// claudeCodeForward sends the request to its route through this server's own pipeline.
func (s Server) claudeCodeForward(r *http.Request, req ccRequest, route claudeCodeRoute, id string, facts claudeCodeFacts) *ccInnerResponse {
	header := claudeCodeInnerHeader(r, route)
	sessionKey := claudeCodeCanonicalSession(r)
	var payload any
	switch route.API {
	case claudeCodeAPIMessages:
		copied := ccRequest{}
		for k, v := range req {
			copied[k] = v
		}
		copied["model"] = id
		payload = copied
	case claudeCodeAPIChat:
		payload = ccToChat(req, id, facts)
		header.Set("Accept", "text/event-stream")
	default:
		payload = ccToResponses(req, id, facts, sessionKey)
		header.Set("Accept", "text/event-stream")
	}
	if sessionKey != "" {
		header.Set("X-Subrouter-Session", sessionKey)
	}
	body, _ := json.Marshal(payload)
	header.Set("Content-Type", "application/json")
	clearRecoveryOutcome(r.Context())
	return s.claudeCodeInner(claudeCodeBackendRequest(r, route), http.MethodPost, route.MessagesPath, header, body)
}

// claudeCodeInnerHeader keeps the caller's credentials and, for Codex, presents the request as Codex traffic.
func claudeCodeInnerHeader(r *http.Request, route claudeCodeRoute) http.Header {
	header := http.Header{}
	// The client's X-Api-Key is never forwarded: upstreams that authenticate another way would receive it.
	if auth := r.Header.Get("Authorization"); auth != "" {
		header.Set("Authorization", auth)
	} else if key := r.Header.Get("X-Api-Key"); key != "" {
		header.Set("Authorization", "Bearer "+key)
	}
	for _, key := range []string{AgentRetryPolicyHeader, "X-Subrouter-No-Retry", "X-Subrouter-Lease", "X-Subrouter-Preferred-Account-ID"} {
		if v := r.Header.Get(key); v != "" {
			header.Set(key, v)
		}
	}
	if id := session.ExtractAccountID(r); id != "" {
		header.Set("X-Subrouter-Account-ID", id)
	}
	if email := session.ExtractUserEmail(r); email != "" {
		header.Set("X-Subrouter-User-Email", email)
	}
	header.Set("User-Agent", r.Header.Get("User-Agent"))
	switch {
	case route.Codex:
		header.Set("X-Subrouter-Agent", "codex")
		header.Set("User-Agent", "codex_cli_rs/"+codexDefaultCatalogClientVersion)
		if sid := r.Header.Get("X-Claude-Code-Session-Id"); sid != "" {
			header.Set("X-Codex-Session-ID", sid)
		}
	case route.API == claudeCodeAPIMessages:
		header.Set("Anthropic-Version", r.Header.Get("Anthropic-Version"))
		var betas []string
		for _, beta := range strings.Split(r.Header.Get("Anthropic-Beta"), ",") {
			if beta = strings.TrimSpace(beta); beta != "" && !ccSafeguardBeta.MatchString(beta) {
				betas = append(betas, beta)
			}
		}
		if len(betas) > 0 {
			header.Set("Anthropic-Beta", strings.Join(betas, ","))
		}
	}
	return header
}

// ccInnerResponse streams the inner handler's response back as it is written.
type ccInnerResponse struct {
	status          int
	header          http.Header
	body            io.ReadCloser
	cancel          context.CancelFunc
	done            <-chan struct{}
	estimateV2Cost  func(string, tokenUsage) []v2CalibrationDebit
	v2PriceSchedule bool
}

func (c *ccInnerResponse) readAll() []byte {
	if c.body == nil {
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(c.body, claudeErrorBodyMax))
	c.close()
	return raw
}

func (c *ccInnerResponse) close() {
	if c.cancel != nil {
		c.cancel()
	}
	if c.body != nil {
		_ = c.body.Close()
	}
	if c.done != nil {
		<-c.done
	}
}

type ccPipeWriter struct {
	header http.Header
	sent   http.Header
	status int
	pipe   *io.PipeWriter
	ready  chan struct{}
	once   sync.Once
}

func (p *ccPipeWriter) Header() http.Header { return p.header }

func (p *ccPipeWriter) WriteHeader(status int) {
	p.once.Do(func() {
		p.status = status
		p.sent = p.header.Clone()
		close(p.ready)
	})
}

func (p *ccPipeWriter) Write(b []byte) (int, error) {
	p.WriteHeader(http.StatusOK)
	return p.pipe.Write(b)
}

func (p *ccPipeWriter) Flush() {}

func (s Server) claudeCodeInner(r *http.Request, method, target string, header http.Header, body []byte) *ccInnerResponse {
	return s.providerRequest(r, claudeCodeRoute{}, method, target, header, body)
}

func (s Server) providerRequest(r *http.Request, route claudeCodeRoute, method, target string, header http.Header, body []byte) *ccInnerResponse {
	ctx, cancel := context.WithCancel(r.Context())
	var estimate func(string, tokenUsage) []v2CalibrationDebit
	if _, native := ctx.Value(piEligibilityKey{}).(piEligibility); native && s.v2Calibration != nil && len(s.v2Calibration.exclusive) != 0 {
		ctx = context.WithValue(ctx, v2CalibrationEstimateKey{}, &estimate)
	}
	inner, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		cancel()
		return &ccInnerResponse{status: http.StatusInternalServerError, body: io.NopCloser(strings.NewReader("invalid internal route"))}
	}
	if method == http.MethodGet {
		inner = withModelMetadataIntent(inner)
	}
	inner.Header = header
	inner.Host = r.Host
	inner.RemoteAddr = r.RemoteAddr
	inner.TLS = r.TLS
	if body == nil {
		inner.Body = http.NoBody
	}
	reader, writer := io.Pipe()
	pw := &ccPipeWriter{header: http.Header{}, pipe: writer, ready: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = reader.CloseWithError(ctx.Err())
			_ = writer.CloseWithError(ctx.Err())
		case <-done:
		}
	}()
	go func() {
		defer close(done)
		defer func() {
			if recovered := recover(); recovered != nil {
				pw.WriteHeader(http.StatusInternalServerError)
				_ = writer.CloseWithError(fmt.Errorf("inner handler panicked"))
				return
			}
			pw.WriteHeader(http.StatusOK)
			_ = writer.Close()
		}()
		s.serveProvider(pw, inner, route.transportProvider(), false)
	}()
	select {
	case <-pw.ready:
		return &ccInnerResponse{status: pw.status, header: pw.sent, body: reader, cancel: cancel, done: done, estimateV2Cost: estimate}
	case <-ctx.Done():
		cancel()
		return &ccInnerResponse{status: http.StatusRequestTimeout, header: http.Header{}, body: reader, done: done}
	}
}

// ccPipeMessages forwards a Messages response, tagging thinking signatures with the route that signed them.
func ccPipeMessages(w http.ResponseWriter, resp *ccInnerResponse, tag string) (inputTokens int) {
	defer resp.close()
	if !strings.Contains(resp.header.Get("Content-Type"), "event-stream") {
		msg, err := ccReadCompleteMessage(resp, tag)
		if err != nil {
			writeCCError(w, http.StatusBadGateway, "api_error", "upstream message did not complete")
			return 0
		}
		writeCCJSON(w, http.StatusOK, msg)
		return ccUsageInput(msg["usage"])
	}
	for _, key := range []string{"Content-Type", "Cache-Control", "Request-Id"} {
		if v := resp.header.Get(key); v != "" {
			w.Header().Set(key, v)
		}
	}
	w.WriteHeader(http.StatusOK)
	// Reuse the checked event writer so a downstream failure stops decoding and
	// closes the pipe instead of leaving an upstream send blocked on backpressure.
	forward := &ccEmitter{w: w, stream: true, started: true}
	started, complete, failed := false, false, false
	type messageTool struct {
		name  string
		input any
		args  strings.Builder
	}
	tools := map[int]*messageTool{}
	toolIDs := map[string]bool{}
	err := ccEvents(resp.body, func(ev map[string]any) bool {
		kind := stringField(ev, "type")
		switch kind {
		case "message_start":
			started = true
			if msg, ok := ev["message"].(map[string]any); ok {
				inputTokens = ccUsageInput(msg["usage"])
			}
		case "content_block_start":
			block, _ := ev["content_block"].(map[string]any)
			if block["type"] == "tool_use" {
				id := stringField(block, "id")
				if strings.TrimSpace(id) == "" || toolIDs[id] || stringField(block, "name") == "" {
					return false
				}
				toolIDs[id] = true
				tools[ccInt(ev["index"])] = &messageTool{name: stringField(block, "name"), input: block["input"]}
			}
		case "content_block_delta":
			delta, _ := ev["delta"].(map[string]any)
			if delta["type"] == "input_json_delta" {
				tool := tools[ccInt(ev["index"])]
				if tool == nil || tool.args.Len()+len(stringField(delta, "partial_json")) > claudeCodeMaxBody {
					return false
				}
				tool.args.WriteString(stringField(delta, "partial_json"))
			}
		case "content_block_stop":
			index := ccInt(ev["index"])
			if tool := tools[index]; tool != nil {
				args := tool.args.String()
				if args == "" {
					raw, _ := json.Marshal(tool.input)
					args = string(raw)
				}
				if _, err := ccToolArguments(tool.name, args); err != nil {
					return false
				}
				delete(tools, index)
			}
		case "message_stop":
			if !started || len(tools) != 0 {
				return false
			}
			complete = true
		case "error":
			failed = true
		}
		if block, ok := ev["content_block"].(map[string]any); ok && block["type"] == "thinking" {
			block["signature"] = tag + stringField(block, "signature")
		}
		if delta, ok := ev["delta"].(map[string]any); ok && delta["type"] == "signature_delta" {
			delta["signature"] = tag + stringField(delta, "signature")
		}
		if kind == "" {
			return true
		}
		forward.send(kind, ev)
		return !complete && !failed && forward.writeErr == nil
	})
	if forward.writeErr != nil {
		return 0
	}
	if failed {
		return 0
	}
	if !complete || err != nil {
		forward.send("error", map[string]any{"error": map[string]any{"type": "api_error", "message": "upstream stream ended before completion"}})
		return 0
	}
	return inputTokens
}

func ccReadCompleteMessage(resp *ccInnerResponse, tag string) (map[string]any, error) {
	defer resp.close()
	raw, err := io.ReadAll(io.LimitReader(resp.body, claudeCodeMaxBody+1))
	if err != nil || len(raw) > claudeCodeMaxBody {
		return nil, fmt.Errorf("upstream message read failed")
	}
	msg := ccDecodeMessage(raw, tag)
	if stringField(msg, "type") != "message" || stringField(msg, "stop_reason") == "" || !ccMessageToolsValid(msg) {
		return nil, fmt.Errorf("upstream message did not complete")
	}
	return msg, nil
}

func ccMessageToolsValid(msg map[string]any) bool {
	ids := map[string]bool{}
	for _, block := range ccBlocks(msg["content"]) {
		if block["type"] != "tool_use" {
			continue
		}
		raw, err := json.Marshal(block["input"])
		id := stringField(block, "id")
		if err != nil || strings.TrimSpace(id) == "" || ids[id] {
			return false
		}
		ids[id] = true
		if _, err := ccToolArguments(stringField(block, "name"), string(raw)); err != nil {
			return false
		}
	}
	return true
}

func ccDecodeMessage(raw []byte, tag string) map[string]any {
	var msg map[string]any
	_ = json.Unmarshal(raw, &msg)
	for _, b := range ccBlocks(msg["content"]) {
		if b["type"] == "thinking" {
			b["signature"] = tag + stringField(b, "signature")
		}
	}
	return msg
}

// ccOverflowText is the error Claude Code compacts on, for a request of tokens against window.
func ccOverflowText(tokens, window int) string {
	if window <= 0 {
		window = max(1, tokens-1)
	}
	return fmt.Sprintf("prompt is too long: %d tokens > %d maximum", tokens, window)
}

func writeCCJSON(w http.ResponseWriter, status int, body any) {
	raw, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeCCError(w http.ResponseWriter, status int, kind, message string) {
	writeCCJSON(w, status, map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": message}})
}

// writeCCUpstreamError answers in the Messages error shape, with the status Claude Code reacts to correctly.
func writeCCUpstreamError(w http.ResponseWriter, route string, resp *ccInnerResponse, text string, estimate, window int) {
	short := text
	if len(short) > 500 {
		short = short[:500]
	}
	switch {
	case ccContextOverflow(text):
		writeCCError(w, http.StatusBadRequest, "invalid_request_error", ccOverflowText(estimate, window))
	case resp.status == http.StatusTooManyRequests:
		if retry := resp.header.Get("Retry-After"); retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		writeCCError(w, http.StatusTooManyRequests, "rate_limit_error", route+": "+short)
	case resp.status == http.StatusUnauthorized || resp.status == http.StatusForbidden:
		writeCCError(w, http.StatusForbidden, "permission_error", route+": "+short)
	case resp.status >= 500:
		if retry := resp.header.Get("Retry-After"); retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		writeCCError(w, 529, "overloaded_error", route+": "+short)
	default:
		writeCCError(w, http.StatusBadRequest, "invalid_request_error", route+": "+short)
	}
}
