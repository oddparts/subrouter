package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

type piAccounting struct {
	RequestID string  `json:"request_id"`
	AccountID *string `json:"account_id"`
	Cost      piCost  `json:"cost"`
}

type piCost struct {
	Kind   string    `json:"kind"`
	Debits []piDebit `json:"debits"`
}

type piDebit struct {
	WindowID     string  `json:"window_id"`
	Unit         string  `json:"unit"`
	Amount       float64 `json:"amount"`
	Source       string  `json:"source"`
	Samples      int     `json:"samples,omitempty"`
	Confidence   string  `json:"confidence,omitempty"`
	RateRevision string  `json:"rate_revision,omitempty"`
}

func piResponseAccounting(w http.ResponseWriter, account, kind string) piAccounting {
	a := piAccounting{RequestID: w.Header().Get("X-Subrouter-Request-ID"), Cost: piCost{Kind: kind, Debits: []piDebit{}}}
	if account != "" {
		a.AccountID = &account
		w.Header().Set("X-Subrouter-Account-ID", account)
	}
	return a
}

func (a *piAccounting) estimateClaude(usage *tokenUsageAccumulator) {
	tokens, model, ok := usage.result()
	if !ok || claudeAPIListPrices(model).input == 0 {
		return
	}
	a.Cost = piCost{Kind: "estimated", Debits: []piDebit{{
		WindowID: "api_credit", Unit: "usd", Amount: claudeAPIListCostUSD(model, tokens), Source: "price_schedule",
	}}}
}

type piCostEstimator struct {
	meterClaude   bool
	priceSchedule bool
	estimate      func(string, tokenUsage) []v2CalibrationDebit
}

func (e piCostEstimator) needsUsage() bool {
	return e.meterClaude || e.estimate != nil
}

func (a *piAccounting) estimateCost(usage *v2ResponseUsage, estimator piCostEstimator) {
	if a.AccountID == nil || !usage.input || !usage.output {
		return
	}
	if estimator.meterClaude {
		a.estimateClaude(&usage.tokenUsageAccumulator)
	}
	if estimator.estimate != nil && (estimator.priceSchedule || usage.calibrationComplete()) {
		tokens, model, _ := usage.result()
		if estimator.priceSchedule && usage.reportedModel != "" {
			model = usage.reportedModel
		}
		if model == "" && !estimator.priceSchedule {
			return
		}
		for _, debit := range estimator.estimate(model, tokens) {
			a.Cost.Kind = "estimated"
			a.Cost.Debits = append(a.Cost.Debits, piDebit(debit))
		}
	}
}

type piAPIError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func piErrorType(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case 529:
		return "overloaded_error"
	}
	if status >= 500 {
		return "api_error"
	}
	return "invalid_request_error"
}

func piError(w http.ResponseWriter, api string, status int, code, message string) {
	piWriteError(w, api, status, code, message, piResponseAccounting(w, "", "no_charge"), nil)
}

func piWriteError(w http.ResponseWriter, api string, status int, code, message string, accounting piAccounting, usage *v2ResponseUsage) {
	observeV2Receipt(w, "failed", accounting, usage)
	body := make(map[string]any)
	if api == "" {
		body["error"] = map[string]string{"code": code, "message": message}
		body["request_id"] = accounting.RequestID
	} else {
		body["error"] = piAPIError{Type: piErrorType(status), Code: code, Message: message}
		body["subrouter"] = accounting
		w.Header().Set("X-Subrouter-Cost", accounting.Cost.Kind)
	}
	if api == claudeCodeAPIMessages {
		body["type"] = "error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func piUpstreamError(status int, header http.Header, raw []byte) (int, string, string) {
	event := providerFailureEvent(raw)
	code, message := codexFailureCodeAndMessage(event)
	text := strings.ToLower(message)
	errorType := codexFailureErrorType(event)
	var qwen qwenErrorEnvelope
	_ = json.Unmarshal(qwenErrorJSON(raw), &qwen)
	switch {
	case header.Get(subrouterReasonHeader) == "pool_exhausted" || usageLimitCode(code) || usageLimitCode(errorType) ||
		code == "quota_exceeded" || qwen.quotaFailure() || qwen.quotaWindow() != "" ||
		usageLimitMessage(message) || strings.Contains(text, "quota exhausted"):
		return http.StatusTooManyRequests, "insufficient_quota", "Quota exhausted"
	case code == "context_length_exceeded" || ccContextOverflow(text):
		return http.StatusBadRequest, "context_length_exceeded", "prompt is too long for the model context window"
	case code == "model_not_found" || strings.Contains(text, "unknown model"):
		return http.StatusNotFound, "model_not_found", "Unknown model"
	case status == http.StatusTooManyRequests || code == "rate_limit_exceeded" || errorType == "rate_limit_error":
		return http.StatusTooManyRequests, "rate_limit_exceeded", "Upstream rate limit reached"
	case status == http.StatusUnauthorized || status == http.StatusForbidden || header.Get(subrouterReasonHeader) == "account_unavailable" ||
		code == "upstream_account_unavailable" || errorType == "authentication_error" || errorType == "permission_error":
		return http.StatusServiceUnavailable, "upstream_account_unavailable", "Upstream account unavailable"
	case status == 529 || codexCapacityCode(code) || codexCapacityCode(errorType):
		return 529, "overloaded_error", "Upstream service overloaded"
	}
	return status, "api_error", "Upstream request failed"
}

func piQuotaRetryAfter(header http.Header, raw []byte) string {
	now := time.Now()
	hold, _ := qwenQuotaExpiry(accounts.ProviderQwenToken, header, raw, now)
	var reset time.Time
	switch {
	case hold.monthly:
		reset = hold.until
	case header.Get(subrouterReasonHeader) == "pool_exhausted":
		reset = parseRetryAfter(strings.TrimSpace(header.Get("Retry-After")), now)
	default:
		reset = retryAfterExpiry(header, now)
	}
	if reset.IsZero() {
		var codexQuota bool
		reset, codexQuota = codexUsageLimitExpiry(raw, now)
		if !codexQuota {
			reset = hold.until
		}
	}
	if reset.After(now) {
		return strconv.FormatInt(ceilSeconds(reset.Sub(now)), 10)
	}
	return "60"
}

func piReply(w http.ResponseWriter, api string, resp *ccInnerResponse) {
	defer resp.close()
	account := resp.header.Get("X-Subrouter-Account-ID")
	meter := account != "" && resp.header.Get("X-Subrouter-Meter-Claude") == "1"
	estimator := piCostEstimator{meterClaude: meter, priceSchedule: resp.v2PriceSchedule, estimate: resp.estimateV2Cost}
	accounting := piResponseAccounting(w, account, "unknown")
	var usage v2ResponseUsage
	usage.trackCompletion = estimator.estimate != nil && !estimator.priceSchedule
	_, tracked := w.(*v2ReceiptWriter)
	if account == "" && resp.header.Get("X-Subrouter-No-Dispatch") == "1" {
		accounting.Cost.Kind = "no_charge"
	}
	if retry := strings.TrimSpace(resp.header.Get("Retry-After")); retry != "" {
		_, secondsErr := strconv.ParseUint(retry, 10, 64)
		_, dateErr := http.ParseTime(retry)
		if secondsErr == nil || dateErr == nil {
			w.Header().Set("Retry-After", retry)
		}
	}
	if resp.status >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.body, claudeErrorBodyMax))
		if tracked {
			usage.observe(raw, "")
		}
		status, code, message := piUpstreamError(resp.status, resp.header, raw)
		if code == "insufficient_quota" {
			w.Header().Set("Retry-After", piQuotaRetryAfter(resp.header, raw))
		}
		piWriteError(w, api, status, code, message, accounting, &usage)
		return
	}
	contentType, _, _ := mime.ParseMediaType(resp.header.Get("Content-Type"))
	body := bufio.NewReader(resp.body)
	if contentType == "text/event-stream" || contentType == "" && piLooksLikeStream(body) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Subrouter-Cost", "pending")
		w.WriteHeader(resp.status)
		piStream(w, api, body, accounting, estimator)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(body, claudeCodeMaxBody+1))
	if err != nil {
		observeV2Receipt(w, "interrupted", accounting, nil)
	}
	var result map[string]json.RawMessage
	if err != nil || len(raw) > claudeCodeMaxBody || json.Unmarshal(raw, &result) != nil || result == nil {
		piWriteError(w, api, http.StatusBadGateway, "api_error", "Invalid upstream response", accounting, nil)
		return
	}
	if tracked || estimator.needsUsage() {
		usage.observe(raw, "")
	}
	if piHasJSONValue(result["error"]) {
		status, code, message := piUpstreamError(http.StatusBadGateway, resp.header, raw)
		if code == "insufficient_quota" {
			w.Header().Set("Retry-After", piQuotaRetryAfter(resp.header, raw))
		}
		piWriteError(w, api, status, code, message, accounting, &usage)
		return
	}
	state := "completed"
	if string(result["status"]) == `"failed"` {
		state = "failed"
	} else {
		accounting.estimateCost(&usage, estimator)
	}
	observeV2Receipt(w, state, accounting, &usage)
	result["subrouter"], _ = json.Marshal(accounting)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Subrouter-Cost", accounting.Cost.Kind)
	w.WriteHeader(resp.status)
	_ = json.NewEncoder(w).Encode(result)
}

func piLooksLikeStream(body *bufio.Reader) bool {
	for n := 1; n <= body.Size(); n++ {
		prefix, err := body.Peek(n)
		if err != nil {
			return false
		}
		switch prefix[n-1] {
		case ' ', '\t', '\r', '\n':
		case ':', 'd', 'e', 'i', 'r':
			return true
		default:
			return false
		}
	}
	return false
}

func piHasJSONValue(raw json.RawMessage) bool {
	return len(raw) != 0 && string(raw) != "null"
}

type piSSEEvent struct {
	Type    string            `json:"type"`
	Error   json.RawMessage   `json:"error"`
	ID      string            `json:"id"`
	Model   string            `json:"model"`
	Created int64             `json:"created"`
	Choices []json.RawMessage `json:"choices"`
	Usage   json.RawMessage   `json:"usage"`
}

func (e piSSEEvent) terminal(api string) bool {
	return e.Type == "error" || piHasJSONValue(e.Error) ||
		api == claudeCodeAPIMessages && e.Type == "message_stop" ||
		api == claudeCodeAPIResponses && (e.Type == "response.completed" || e.Type == "response.done" || e.Type == "response.incomplete" || e.Type == "response.failed")
}

func piSSELine(data []byte, atEOF bool) (int, []byte, error) {
	i := bytes.IndexAny(data, "\r\n")
	if i < 0 {
		return 0, nil, nil
	}
	end := i + 1
	if data[i] == '\r' {
		if end == len(data) && !atEOF {
			return 0, nil, nil
		}
		if end < len(data) && data[end] == '\n' {
			end++
		}
	}
	return end, data[:i], nil
}

func piStream(w http.ResponseWriter, api string, body io.Reader, accounting piAccounting, estimator piCostEstimator) {
	var usage v2ResponseUsage
	usage.trackCompletion = estimator.estimate != nil && !estimator.priceSchedule
	_, tracked := w.(*v2ReceiptWriter)
	if tracked {
		defer func() { observeV2Receipt(w, "interrupted", accounting, &usage) }()
	}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64<<10), claudeCodeMaxBody)
	scanner.Split(piSSELine)
	controller := http.NewResponseController(w)
	flush := func() bool {
		err := controller.Flush()
		return err == nil || errors.Is(err, http.ErrNotSupported)
	}
	if !flush() {
		return
	}
	send := func(raw []byte) bool {
		if _, err := w.Write(raw); err != nil {
			return false
		}
		return flush()
	}

	var frame, data, fields bytes.Buffer
	var chatMeta piSSEEvent
	// Hold the usage chunk until the next frame says whether the stream completed.
	var pendingUsage, pendingFields, pendingData []byte
	var pendingComments bytes.Buffer
	var eventName string
	firstLine := true
	for scanner.Scan() {
		line := scanner.Bytes()
		if firstLine {
			line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
			firstLine = false
		}
		if len(line) != 0 {
			if frame.Len()+len(line)+1 > claudeCodeMaxBody {
				break
			}
			frame.Write(line)
			frame.WriteByte('\n')
			field, value, _ := bytes.Cut(line, []byte(":"))
			value = bytes.TrimPrefix(value, []byte(" "))
			if string(field) == "data" {
				data.Write(value)
				data.WriteByte('\n')
			} else {
				fields.Write(line)
				fields.WriteByte('\n')
				if string(field) == "event" {
					eventName = string(value)
				}
			}
			continue
		}
		frame.WriteByte('\n')
		payload := bytes.TrimSpace(data.Bytes())
		if api == claudeCodeAPIChat && bytes.Equal(payload, []byte("[DONE]")) {
			accounting.estimateCost(&usage, estimator)
			observeV2Receipt(w, "completed", accounting, &usage)
			if pendingUsage == nil {
				pendingData, _ = json.Marshal(map[string]any{
					"id": chatMeta.ID, "model": chatMeta.Model, "created": chatMeta.Created,
					"object": "chat.completion.chunk", "choices": []any{}, "usage": nil,
				})
			}
			if send(piSSEAccounted(pendingFields, pendingData, accounting, "", api)) &&
				(pendingComments.Len() == 0 || send(pendingComments.Bytes())) {
				send(frame.Bytes())
			}
			return
		}
		if pendingUsage != nil && (len(payload) != 0 || pendingComments.Len()+frame.Len() > 64<<10) {
			if !send(pendingUsage) || pendingComments.Len() != 0 && !send(pendingComments.Bytes()) {
				return
			}
			pendingUsage, pendingFields, pendingData = nil, nil, nil
			pendingComments.Reset()
		}
		var event piSSEEvent
		if len(payload) != 0 {
			if json.Unmarshal(payload, &event) != nil || payload[0] != '{' {
				break
			}
			if event.Type == "" || eventName == "error" {
				event.Type = eventName
			}
			if tracked || estimator.needsUsage() {
				usage.observe(payload, event.Type)
			}
			if event.terminal(api) {
				state := "completed"
				if event.Type == "error" || event.Type == "response.failed" || piHasJSONValue(event.Error) {
					state = "failed"
				} else {
					accounting.estimateCost(&usage, estimator)
				}
				observeV2Receipt(w, state, accounting, &usage)
				if api == claudeCodeAPIMessages {
					name := event.Type
					if piHasJSONValue(event.Error) {
						name = "error"
					}
					if eventName != name {
						fields.WriteString("event: " + name + "\n")
					}
				}
				send(piSSEAccounted(fields.Bytes(), payload, accounting, event.Type, api))
				return
			}
			if api == claudeCodeAPIChat {
				if event.ID != "" {
					chatMeta.ID, chatMeta.Model, chatMeta.Created = event.ID, event.Model, event.Created
				}
				if event.Choices != nil && len(event.Choices) == 0 && piHasJSONValue(event.Usage) {
					pendingUsage, pendingFields, pendingData = bytes.Clone(frame.Bytes()), bytes.Clone(fields.Bytes()), bytes.Clone(payload)
				}
			}
		}
		if pendingUsage != nil && len(payload) == 0 {
			pendingComments.Write(frame.Bytes())
		} else if pendingUsage == nil && !send(frame.Bytes()) {
			return
		}
		frame.Reset()
		data.Reset()
		fields.Reset()
		eventName = ""
	}
	if pendingUsage != nil && !send(pendingUsage) {
		return
	}
	if pendingComments.Len() != 0 && !send(pendingComments.Bytes()) {
		return
	}
	send(piSSEInterrupted(api, accounting))
}

func piSSEAccounted(fields, payload []byte, accounting piAccounting, eventType, api string) []byte {
	var event map[string]json.RawMessage
	_ = json.Unmarshal(payload, &event)
	if eventType == "error" || eventType == "response.failed" || piHasJSONValue(event["error"]) {
		status, code, message := piUpstreamError(http.StatusBadGateway, nil, payload)
		failure := piAPIError{Type: piErrorType(status), Code: code, Message: message}
		responseData, sequenceNumber := event["response"], event["sequence_number"]
		event = make(map[string]json.RawMessage)
		if sequenceNumber != nil && api == claudeCodeAPIResponses {
			event["sequence_number"] = sequenceNumber
		}
		switch {
		case eventType == "response.failed":
			var response map[string]json.RawMessage
			_ = json.Unmarshal(responseData, &response)
			if response == nil {
				response = make(map[string]json.RawMessage)
			}
			response["error"], _ = json.Marshal(map[string]string{"code": code, "message": message})
			event["type"] = json.RawMessage(`"response.failed"`)
			event["response"], _ = json.Marshal(response)
		case api == claudeCodeAPIResponses:
			event["type"] = json.RawMessage(`"error"`)
			event["code"], _ = json.Marshal(code)
			event["message"], _ = json.Marshal(message)
		default:
			event["error"], _ = json.Marshal(failure)
			if api == claudeCodeAPIMessages {
				event["type"] = json.RawMessage(`"error"`)
			}
		}
	}
	event["subrouter"], _ = json.Marshal(accounting)
	raw, _ := json.Marshal(event)
	return piSSEData(fields, raw)
}

func piSSEInterrupted(api string, accounting piAccounting) []byte {
	const message = "Upstream stream interrupted"
	var fields []byte
	body := map[string]any{"subrouter": accounting}
	switch api {
	case claudeCodeAPIMessages:
		fields = []byte("event: error\n")
		body["type"] = "error"
		body["error"] = piAPIError{Type: "api_error", Code: "stream_interrupted", Message: message}
	case claudeCodeAPIResponses:
		fields = []byte("event: error\n")
		body["type"], body["code"], body["message"] = "error", "stream_interrupted", message
	default:
		body["error"] = piAPIError{Type: "server_error", Code: "stream_interrupted", Message: message}
	}
	raw, _ := json.Marshal(body)
	return piSSEData(fields, raw)
}

func piSSEData(fields, data []byte) []byte {
	var frame bytes.Buffer
	frame.Grow(len(fields) + len(data) + len("data: \n\n"))
	frame.Write(fields)
	frame.WriteString("data: ")
	frame.Write(data)
	frame.WriteString("\n\n")
	return frame.Bytes()
}
