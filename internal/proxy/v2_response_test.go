package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPiV2PreservesMonthlyQuotaRetryAfter(t *testing.T) {
	const retryAfter = "1728000"
	for _, test := range []struct {
		name, body string
		status     int
		reason     string
	}{
		{"provider refusal", `{"error":{"code":"insufficient_quota","message":"Your token-plan 1-month quota has been exhausted.","quota":{"reset_at":1}}}`, http.StatusTooManyRequests, ""},
		{"held pool", "no non-exhausted qwen-token accounts available", http.StatusServiceUnavailable, "pool_exhausted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			piReply(w, claudeCodeAPIMessages, &ccInnerResponse{
				status: test.status,
				header: http.Header{"Retry-After": {retryAfter}, subrouterReasonHeader: {test.reason}},
				body:   io.NopCloser(strings.NewReader(test.body)),
			})
			if got := w.Header().Get("Retry-After"); w.Code != http.StatusTooManyRequests || got != retryAfter {
				t.Fatalf("status = %d, Retry-After = %q, want 429 and %q", w.Code, got, retryAfter)
			}
		})
	}
}

func TestPiV2JSONAccounting(t *testing.T) {
	const message = `{"type":"message","model":"claude-sonnet-4-6","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1000000,"output_tokens":100000}}`
	for _, tt := range []struct {
		name, meter, kind, account string
		amount                     float64
	}{
		{"API list estimate", "1", "estimated", "k7m4xp2n", 4.5},
		{"usage without schedule", "", "unknown", "k7m4xp2n", 0},
		{"local rejection", "", "no_charge", "", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			w.Header().Set("X-Subrouter-Request-ID", "req_test")
			if tt.account == "" {
				piError(w, claudeCodeAPIMessages, 400, "unsupported_protocol", "Use Messages")
			} else {
				piReply(w, claudeCodeAPIMessages, &ccInnerResponse{
					status: 200,
					header: http.Header{
						"Content-Type":              {"application/json"},
						"X-Subrouter-Account-Id":    {tt.account},
						"X-Subrouter-Account-Label": {"private label"},
						"X-Subrouter-Meter-Claude":  {tt.meter},
						"Request-Id":                {"private upstream request"},
					},
					body: io.NopCloser(strings.NewReader(message)),
				})
			}
			h := w.Result().Header
			if h.Get("X-Subrouter-Cost") != tt.kind || h.Get("X-Subrouter-Account-ID") != tt.account {
				t.Fatalf("headers = %v", h)
			}
			for _, name := range []string{"X-Subrouter-Account-Label", "X-Subrouter-Meter-Claude", "Request-Id"} {
				if h.Get(name) != "" {
					t.Errorf("exposed %s", name)
				}
			}
			var reply struct {
				Type      string          `json:"type"`
				Usage     json.RawMessage `json:"usage"`
				Subrouter struct {
					RequestID string  `json:"request_id"`
					AccountID *string `json:"account_id"`
					Cost      struct {
						Kind   string `json:"kind"`
						Debits []struct {
							Amount float64 `json:"amount"`
							Source string  `json:"source"`
						} `json:"debits"`
					} `json:"cost"`
				} `json:"subrouter"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			a := reply.Subrouter
			if a.RequestID != "req_test" || a.Cost.Kind != tt.kind || a.Cost.Debits == nil ||
				(tt.account == "") != (a.AccountID == nil) || a.AccountID != nil && *a.AccountID != tt.account {
				t.Fatalf("response = %s", w.Body.String())
			}
			if tt.amount != 0 {
				if len(a.Cost.Debits) != 1 || a.Cost.Debits[0].Source != "price_schedule" || a.Cost.Debits[0].Amount != tt.amount {
					t.Errorf("debits = %+v, want %f from price schedule", a.Cost.Debits, tt.amount)
				}
			} else if len(a.Cost.Debits) != 0 {
				t.Errorf("unexpected debits %+v", a.Cost.Debits)
			}
			if tt.account != "" && (reply.Type != "message" || !strings.Contains(string(reply.Usage), `"input_tokens":1000000`)) {
				t.Errorf("native fields changed: %s", w.Body.String())
			}
		})
	}
}

func TestPiV2StreamAccounting(t *testing.T) {
	const tail = "data: {\"unreachable\":true}\n\n"
	const chatUsage = "data: {\"id\":\"chat-id\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3}}\n\n"
	const chatDelta = "data: {\"id\":\"chat-id\",\"object\":\"chat.completion.chunk\",\"model\":\"test\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	const done = "data: [DONE]\n\n"
	for _, tt := range []struct {
		name, api, upstream, want, absent, end string
	}{
		{"messages multiline", claudeCodeAPIMessages,
			": keepalive\r\n\r\nid: 7\r\nevent: message_stop\r\ndata: {\r\ndata: \"type\":\"message_stop\"}\r\n\r\n" + tail,
			`"type":"message_stop"`, "interrupted", "\n\n"},
		{"responses terminal", claudeCodeAPIResponses,
			"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n" + tail,
			`"reason":"max_output_tokens"`, "interrupted", "\n\n"},
		{"responses error", claudeCodeAPIResponses,
			"event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":8,\"response\":{\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"PRIVATE\"}}}\n\n" + tail,
			`"code":"rate_limit_exceeded"`, "PRIVATE", "\n\n"},
		{"chat existing usage", claudeCodeAPIChat, chatDelta + chatUsage + done + tail, `"prompt_tokens":7`, "interrupted", done},
		{"chat comment after usage", claudeCodeAPIChat, chatDelta + chatUsage + ": ping\n\n" + done + tail, ": ping", "interrupted", done},
		{"chat no usage", claudeCodeAPIChat, chatDelta + done + tail, `"choices":[]`, "interrupted", done},
		{"messages partial EOF", claudeCodeAPIMessages, "event: message_stop\ndata: {\"type\":\"message_stop\"}", "event: error", "message_stop", "\n\n"},
		{"responses partial EOF", claudeCodeAPIResponses, "data: {\"type\":\"response.completed\"}\n", "interrupted", "response.completed", "\n\n"},
		{"chat partial EOF", claudeCodeAPIChat, chatDelta + "data: [DONE]", "interrupted", "[DONE]", "\n\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			w.Header().Set("X-Subrouter-Request-ID", "req_test")
			piReply(w, tt.api, &ccInnerResponse{
				status: 200,
				header: http.Header{"Content-Type": {"text/event-stream"}, "X-Subrouter-Account-Id": {"k7m4xp2n"}},
				body:   io.NopCloser(strings.NewReader(tt.upstream)),
			})
			body := w.Body.String()
			if w.Result().Header.Get("X-Subrouter-Cost") != "pending" ||
				strings.Count(body, `"subrouter":`) != 1 || !strings.Contains(body, `"request_id":"req_test"`) ||
				!strings.Contains(body, tt.want) || strings.Contains(body, tt.absent) ||
				strings.Contains(body, "unreachable") || !strings.HasSuffix(body, tt.end) {
				t.Fatalf("headers = %v\nstream = %s", w.Result().Header, body)
			}
			if tt.api == claudeCodeAPIChat && strings.HasSuffix(body, done) && strings.Count(body, `"choices":[]`) != 1 {
				t.Errorf("expected one final Chat usage chunk, got %s", body)
			}
		})
	}
}

func TestPiV2StreamClaudeEstimate(t *testing.T) {
	const start = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":1000000}}}\n\n"
	const delta = "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":100000}}\n\n"
	const stop = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, tt := range []struct{ name, upstream, kind string }{
		{"complete", start + delta + stop, "estimated"},
		{"interrupted", start + delta, "unknown"},
		{"missing output usage", start + stop, "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			piReply(w, claudeCodeAPIMessages, &ccInnerResponse{
				status: 200,
				header: http.Header{
					"Content-Type":             {"text/event-stream"},
					"X-Subrouter-Account-Id":   {"k7m4xp2n"},
					"X-Subrouter-Meter-Claude": {"1"},
				},
				body: io.NopCloser(strings.NewReader(tt.upstream)),
			})
			body := w.Body.String()
			if !strings.Contains(body, `"kind":"`+tt.kind+`"`) || strings.Contains(body, `"amount":4.5`) != (tt.kind == "estimated") {
				t.Fatalf("want %s, got %s", tt.kind, body)
			}
		})
	}
}

func TestPiV2CalibrationUsesObservedUsageOnCompletion(t *testing.T) {
	const delta = "data: {\"id\":\"fixture\",\"model\":\"sample-model\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	const usage = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"prompt_tokens_details\":{\"cached_tokens\":2,\"cache_write_tokens\":0}}}\n\n"
	const done = "data: [DONE]\n\n"
	for _, tc := range []struct {
		body string
		want bool
	}{
		{delta + usage + done, true},
		{delta + usage, false},
		{delta + strings.Replace(usage, `,"cache_write_tokens":0`, "", 1) + done, false},
	} {
		var estimates int
		w := httptest.NewRecorder()
		piReply(w, claudeCodeAPIChat, &ccInnerResponse{
			status: 200,
			header: http.Header{"Content-Type": {"text/event-stream"}, "X-Subrouter-Account-Id": {"k7m4xp2n"}},
			body:   io.NopCloser(strings.NewReader(tc.body)),
			estimateV2Cost: func(model string, tokens tokenUsage) []v2CalibrationDebit {
				estimates++
				if model != "sample-model" || tokens.InputTokens != 7 || tokens.CachedInputTokens != 2 || tokens.OutputTokens != 3 {
					t.Fatalf("model %q, usage %+v", model, tokens)
				}
				return []v2CalibrationDebit{{WindowID: "weekly", Unit: "percentage_point", Amount: 0.01, Source: "calibration", Samples: 84, Confidence: "medium", RateRevision: "fixture-revision"}}
			},
		})
		if (estimates == 1) != tc.want || estimates > 1 || strings.Contains(w.Body.String(), `"rate_revision":"fixture-revision"`) != tc.want {
			t.Fatalf("want estimate %v, got %d, body %s", tc.want, estimates, w.Body.String())
		}
	}
}
