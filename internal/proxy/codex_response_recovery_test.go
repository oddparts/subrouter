package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"oddparts.dev/subrouter/selectacct"
)

func TestAttemptBudgetIsSharedAndBounded(t *testing.T) {
	budget := newAttemptBudget(2)
	if !budget.consume() || !budget.consume() {
		t.Fatal("budget refused a retry it should allow")
	}
	if budget.consume() {
		t.Fatal("budget allowed a retry past its limit")
	}
	var nilBudget *attemptBudget
	if !nilBudget.consume() {
		t.Fatal("an absent budget must not bound retries")
	}
}

func TestCodexEncryptedContentDetection(t *testing.T) {
	if !codexEncryptedContentRejected([]byte(`{"error":{"code":"invalid_encrypted_content","param":null}}`)) {
		t.Fatal("the documented code was not recognized")
	}
	if !codexEncryptedContentRejected([]byte(`{"error":{"message":"Encrypted content could not be decrypted or parsed."}}`)) {
		t.Fatal("the message form was not recognized")
	}
	if codexEncryptedContentRejected([]byte(`{"error":{"code":"unknown_parameter","param":"session_id"}}`)) {
		t.Fatal("an unrelated rejection was treated as an encryption failure")
	}
}

func TestCodexStripEncryptedReasoningLeavesOtherBodiesAlone(t *testing.T) {
	payload := map[string]json.RawMessage{
		"input": json.RawMessage(`[{"type":"message","role":"user","content":[]}]`),
	}
	if stripCodexEncryptedReasoning(payload) {
		t.Fatal("a body with no sealed reasoning reported a change, which would retry an identical request")
	}
	noInput := map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.6-codex"`)}
	if stripCodexEncryptedReasoning(noInput) {
		t.Fatal("a body with no input reported a change")
	}
}

func TestCodexStreamPassthroughKeepsBytes(t *testing.T) {
	stream := "event: response.created\ndata: {\"type\":\"response.created\"}\n\n" +
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	defer pool.Close()
	poolURL, err := url.Parse(pool.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(codexPoolTestServer(t, poolURL, 1).Handler())
	defer proxy.Close()

	response, err := http.Post(proxy.URL+"/responses", "application/json",
		strings.NewReader(`{"model":"gpt-5.6-codex","session_id":"session-healthy","stream":true,"input":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if string(body) != stream {
		t.Fatalf("stream mutated by the sniff:\ngot:  %q\nwant: %q", body, stream)
	}
}

func TestCodexStreamFailureDetection(t *testing.T) {
	cases := map[string]struct {
		contentType string
		body        string
		want        codexFailureClass
	}{
		"failed first event": {
			contentType: "text/event-stream",
			body:        "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_is_overloaded\"}}}\n\n",
			want:        codexFailureServer,
		},
		"slow_down after created": {
			contentType: "text/event-stream",
			body: "data: {\"type\":\"response.created\"}\n\n" +
				"data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"slow_down\"}}}\n\n",
			want: codexFailureServer,
		},
		"unknown future code after in_progress": {
			contentType: "text/event-stream",
			body: "data: {\"type\":\"response.created\"}\n\n" +
				"data: {\"type\":\"response.in_progress\"}\n\n" +
				"data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"quantum_flux_disruption\",\"message\":\"try later\"}}}\n\n",
			want: codexFailureServer,
		},
		"quota event": {
			contentType: "text/event-stream",
			body:        "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"usage_limit_reached\"}}}\n\n",
			want:        codexFailureQuota,
		},
		"context window failure passes through": {
			contentType: "text/event-stream",
			body:        "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"context_length_exceeded\"}}}\n\n",
			want:        codexFailureNone,
		},
		"healthy stream": {
			contentType: "text/event-stream",
			body:        "data: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"response.output_item.added\"}\n\n",
			want:        codexFailureNone,
		},
		"not sse": {
			contentType: "application/json",
			body:        `{"error":{"code":"server_is_overloaded"}}`,
			want:        codexFailureNone,
		},
		"truncated failed event without trailing blank line": {
			contentType: "text/event-stream",
			body:        "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_is_overloaded\"}}}\n",
			want:        codexFailureServer,
		},
	}
	for name, test := range cases {
		response := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{test.contentType}},
			Body:       io.NopCloser(strings.NewReader(test.body)),
		}
		class, replaced := codexStreamFailure(response)
		if class != test.want {
			t.Fatalf("%s: class = %v, want %v", name, class, test.want)
		}
		rest, err := io.ReadAll(replaced.Body)
		if err != nil {
			t.Fatalf("%s: read restitched body: %v", name, err)
		}
		if string(rest) != test.body {
			t.Fatalf("%s: restitched body = %q, want the original %q", name, rest, test.body)
		}
	}
}

func TestCodexTurnFailureClass(t *testing.T) {
	cases := map[string]codexFailureClass{
		`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded"}}}`:                          codexFailureServer,
		`{"type":"response.failed","response":{"error":{"code":"slow_down"}}}`:                                     codexFailureServer,
		`{"type":"response.failed","response":{"error":{"code":"a_code_from_the_future"}}}`:                        codexFailureServer,
		`{"type":"response.failed","response":{"error":{"message":"something odd happened"}}}`:                     codexFailureServer,
		`{"type":"error","code":"usage_limit_reached"}`:                                                            codexFailureQuota,
		`{"type":"response.failed","response":{"error":{"code":"insufficient_quota"}}}`:                            codexFailureQuota,
		`{"type":"response.failed","response":{"error":{"code":"usage_not_included"}}}`:                            codexFailureQuota,
		`{"error":{"code":"rate_limit_exceeded"}}`:                                                                 codexFailureThrottle,
		`{"type":"response.failed","response":{"error":{"message":"You have hit your usage limit."}}}`:             codexFailureQuota,
		`{"type":"response.failed","response":{"error":{"code":"context_length_exceeded"}}}`:                       codexFailureClient,
		`{"type":"response.failed","response":{"error":{"message":"input exceeds the maximum context length"}}}`:   codexFailureClient,
		`{"type":"response.failed","response":{"error":{"code":"invalid_prompt"}}}`:                                codexFailureClient,
		`{"type":"response.failed","response":{"error":{"code":"cyber_policy"}}}`:                                  codexFailureClient,
		`{"type":"response.failed","response":{"error":{"code":"unsupported_value","param":"reasoning.context"}}}`: codexFailureClient,
		`{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`:                                codexFailureClient,
		`{"type":"response.failed","response":{"error":{"code":"invalid_value"}}}`:                                 codexFailureClient,
		`{"error":{"type":"usage_limit_reached","message":"quota"}}`:                                               codexFailureQuota,
		`{"error":{"message":"Selected model is at capacity."}}`:                                                   codexFailureServer,
		`{"type":"response.output_text.delta","delta":"usage limit reached"}`:                                      codexFailureNone,
		`{"type":"response.completed","response":{"id":"resp_1"}}`:                                                 codexFailureNone,
		`not json`: codexFailureNone,
	}
	for body, want := range cases {
		if got := codexTurnFailureClass([]byte(body)); got != want {
			t.Fatalf("codexTurnFailureClass(%s) = %v, want %v", body, got, want)
		}
	}
}

func TestCodexStripsSealedContentFromAnyItemType(t *testing.T) {
	payload := map[string]json.RawMessage{
		"input": json.RawMessage(`[` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"go on"}]},` +
			`{"type":"compaction","id":"cmp_1","encrypted_content":"sealed"},` +
			`{"type":"reasoning","id":"rs_1","encrypted_content":"sealed","summary":[{"type":"summary_text","text":"kept"}]}` +
			`]`),
	}
	if !stripCodexEncryptedReasoning(payload) {
		t.Fatal("nothing was stripped")
	}
	var items []map[string]any
	if err := json.Unmarshal(payload["input"], &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d, want the empty compaction item dropped and the rest kept: %v", len(items), items)
	}
	for _, item := range items {
		if _, sealed := item["encrypted_content"]; sealed {
			t.Fatalf("a sealed blob survived: %v", item)
		}
	}
	if items[0]["role"] != "user" {
		t.Fatalf("the user turn was disturbed: %v", items[0])
	}
	if items[1]["type"] != "reasoning" {
		t.Fatalf("the readable reasoning summary was dropped: %v", items[1])
	}
}

func TestModelCatalogTrafficIsNotRecorded(t *testing.T) {
	if transcriptWorthRecording(codexModelCatalogSessionID) {
		t.Fatal("the synthetic catalog session is still recorded")
	}
	for _, session := range []string{"01a01631-d346-72f2-bad8-c41e46d4e136", "", "internal-looking-but-real"} {
		if !transcriptWorthRecording(session) {
			t.Fatalf("a real session %q was excluded from transcripts", session)
		}
	}
}

func TestPoolRetriesWithoutSealedReasoningFromAnotherProvider(t *testing.T) {
	var bodies []string
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		if strings.Contains(string(body), `"encrypted_content":"`) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"The encrypted content for item rs_1 could not be verified.","type":"invalid_request_error","param":null,"code":"invalid_encrypted_content"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_pool"}`)
	}))
	defer pool.Close()
	poolURL, err := url.Parse(pool.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(codexPoolTestServer(t, poolURL, 1).Handler())
	defer proxy.Close()

	conversation := `{"model":"gpt-5.6-codex","session_id":"returned","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"carry on"}]},` +
		`{"type":"reasoning","id":"rs_1","encrypted_content":"fixture-sealed-content","summary":[]}` +
		`]}`
	response, err := http.Post(proxy.URL+"/responses", "application/json", strings.NewReader(conversation))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "resp_pool") {
		t.Fatalf("status = %d, body = %s, want the pool to serve the repaired request", response.StatusCode, body)
	}
	if len(bodies) != 2 {
		t.Fatalf("pool attempts = %d, want the rejection then the repaired retry", len(bodies))
	}
	if strings.Contains(bodies[1], `"encrypted_content":"`) {
		t.Fatalf("the sealed item survived the retry: %s", bodies[1])
	}
	if !strings.Contains(bodies[1], "carry on") {
		t.Fatalf("the user turn was lost: %s", bodies[1])
	}
}

func TestPoolLeavesOtherBadRequestsAlone(t *testing.T) {
	var calls atomic.Int32
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad input","type":"invalid_request_error"}}`)
	}))
	defer pool.Close()
	poolURL, err := url.Parse(pool.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(codexPoolTestServer(t, poolURL, 1).Handler())
	defer proxy.Close()

	response, err := http.Post(proxy.URL+"/responses", "application/json",
		strings.NewReader(`{"model":"gpt-5.6-codex","session_id":"plain-400","input":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "bad input") {
		t.Fatalf("status = %d, body = %s, want the original rejection", response.StatusCode, body)
	}
	if calls.Load() != 1 {
		t.Fatalf("pool calls = %d, want no repair attempt", calls.Load())
	}
}

func TestCodexStreamFailureIgnoresNon2xxStreams(t *testing.T) {
	body := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"some_future_code\",\"message\":\"nope\"}}}\n\n"
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound} {
		response := &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}
		class, replaced := codexStreamFailure(response)
		if class != codexFailureNone {
			t.Fatalf("status %d: class = %v, want none", status, class)
		}
		got, _ := io.ReadAll(replaced.Body)
		if string(got) != body {
			t.Fatalf("status %d: body not preserved: %q", status, got)
		}
	}
}

func TestFailoverAfterSealedRepairKeepsRepairedBody(t *testing.T) {
	var mu sync.Mutex
	type attempt struct{ auth, body string }
	var attempts []attempt
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		attempts = append(attempts, attempt{auth: r.Header.Get("Authorization"), body: string(body)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(string(body), `"encrypted_content":"`):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"The encrypted content for item rs_1 could not be verified.","type":"invalid_request_error","param":null,"code":"invalid_encrypted_content"}}`)
		case strings.Contains(r.Header.Get("Authorization"), "oauth-token-0"):
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`)
		default:
			_, _ = io.WriteString(w, `{"id":"resp_second_account"}`)
		}
	}))
	defer pool.Close()
	poolURL, err := url.Parse(pool.URL)
	if err != nil {
		t.Fatal(err)
	}
	server := codexPoolTestServer(t, poolURL, 2)
	// Start on account 0 so the repair happens before the failover. Account 1
	// sits below MinNewSessionHeadroom: at 0.5 both accounts shared the
	// placement spread band and the first pick was random, so the request
	// sometimes started on account 1 and never failed over. It is still a
	// failover candidate.
	server.Scheduler = selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "codex-account-0", Headroom: 1, ShortHeadroom: 1},
		{AccountID: "codex-account-1", Headroom: 0.2, ShortHeadroom: 0.2},
	})
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()

	conversation := `{"model":"gpt-5.6-codex","session_id":"returned-then-limited","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"carry on"}]},` +
		`{"type":"reasoning","id":"rs_1","encrypted_content":"fixture-sealed-content","summary":[]}` +
		`]}`
	response, err := http.Post(proxy.URL+"/responses", "application/json", strings.NewReader(conversation))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	mu.Lock()
	seen := append([]attempt(nil), attempts...)
	mu.Unlock()
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "resp_second_account") {
		t.Fatalf("status = %d, body = %s, want the second account to serve the repaired request; attempts = %+v", response.StatusCode, body, seen)
	}
	// Sealed on account 0, repaired on account 0, then failed over to account 1.
	wantAuth := []string{"oauth-token-0", "oauth-token-0", "oauth-token-1"}
	if len(seen) != len(wantAuth) {
		t.Fatalf("attempts = %+v, want %d", seen, len(wantAuth))
	}
	for i, a := range seen {
		if !strings.Contains(a.auth, wantAuth[i]) {
			t.Fatalf("attempt %d auth = %q, want %s", i, a.auth, wantAuth[i])
		}
		if i > 0 && strings.Contains(a.body, `"encrypted_content":"`) {
			t.Fatalf("a retry after the repair resent the sealed item (auth %q)", a.auth)
		}
	}
}
