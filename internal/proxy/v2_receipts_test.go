package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"oddparts.dev/subrouter/internal/tenant"
)

func v2ReceiptTestRequest(caller string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/v2/c/anthropic/v1/messages", nil)
	return r.WithContext(context.WithValue(r.Context(), v2TenantContext{}, v2Access{id: "fixture-tenant", key: tenant.Key{Hash: caller}}))
}

func v2ReceiptTestLookup(s Server, id, caller, proof string) *httptest.ResponseRecorder {
	r := v2ReceiptTestRequest(caller)
	r.Method = http.MethodGet
	r.SetPathValue("request_id", id)
	r.Header.Set(v2ReceiptProofHeader, proof)
	w := httptest.NewRecorder()
	s.v2Receipt(w, r)
	return w
}

func TestV2ReceiptLifecycleAndIsolation(t *testing.T) {
	dir := t.TempDir()
	s := Server{v2Receipts: newV2ReceiptStore(dir)}
	r := v2ReceiptTestRequest("caller-a")
	reply := httptest.NewRecorder()
	reply.Header().Set("X-Subrouter-Request-ID", "req_fixture")
	w := s.beginV2Receipt(reply, r, "claude-sonnet-4-6")
	defer finishV2Receipt(w)
	proof := reply.Header().Get(v2ReceiptProofHeader)
	if len(proof) < 20 {
		t.Fatal("missing receipt proof")
	}
	if got := v2ReceiptTestLookup(s, "req_fixture", "caller-a", proof); got.Code != http.StatusAccepted || got.Header().Get("Retry-After") != "1" {
		t.Fatalf("pending lookup: %d %s", got.Code, got.Body.String())
	}
	for _, tc := range []struct{ caller, proof string }{
		{"caller-b", proof}, {"caller-a", ""}, {"caller-a", "not-the-original-proof"},
	} {
		if got := v2ReceiptTestLookup(s, "req_fixture", tc.caller, tc.proof); got.Code != http.StatusNotFound {
			t.Fatalf("inaccessible receipt returned status %d", got.Code)
		}
	}
	body := `{"type":"message","model":"claude-sonnet-4-6","content":[{"type":"text","text":"fixture-content"}],"usage":{"input_tokens":7,"output_tokens":3}}`
	piReply(w, claudeCodeAPIMessages, &ccInnerResponse{status: 200,
		header: http.Header{"Content-Type": {"application/json"}, "X-Subrouter-Account-Id": {"k7m4xp2n"}, "X-Subrouter-Meter-Claude": {"1"}},
		body:   io.NopCloser(strings.NewReader(body)),
	})
	var returned struct {
		Subrouter piAccounting `json:"subrouter"`
	}
	if err := json.Unmarshal(reply.Body.Bytes(), &returned); err != nil {
		t.Fatal(err)
	}
	restarted := Server{v2Receipts: newV2ReceiptStore(dir)}
	got := v2ReceiptTestLookup(restarted, "req_fixture", "caller-a", proof)
	if strings.Contains(got.Body.String(), proof) {
		t.Fatal("receipt exposed its private proof")
	}
	var receipt struct {
		piAccounting
		Model      string    `json:"model"`
		State      string    `json:"state"`
		StartedAt  time.Time `json:"started_at"`
		FinishedAt time.Time `json:"finished_at"`
		Tokens     struct {
			Input  int64 `json:"input"`
			Output int64 `json:"output"`
		} `json:"tokens"`
	}
	if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &receipt) != nil ||
		receipt.State != "completed" || receipt.Model != "claude-sonnet-4-6" || receipt.Tokens.Input != 7 || receipt.Tokens.Output != 3 ||
		receipt.StartedAt.IsZero() || receipt.FinishedAt.Before(receipt.StartedAt) {
		t.Fatalf("final lookup: %d %s", got.Code, got.Body.String())
	}
	want, _ := json.Marshal(returned.Subrouter)
	final, _ := json.Marshal(receipt.piAccounting)
	if string(want) != string(final) || strings.Contains(got.Body.String(), "fixture-content") {
		t.Fatal("receipt accounting differs from the response or exposed private data")
	}
	otherTenant := Server{v2Receipts: newV2ReceiptStore(t.TempDir())}
	if got := v2ReceiptTestLookup(otherTenant, "req_fixture", "caller-a", proof); got.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant lookup returned %d", got.Code)
	}
	otherRequest := v2ReceiptTestRequest("caller-a")
	otherRequest = otherRequest.WithContext(context.WithValue(otherRequest.Context(), v2TenantContext{}, v2Access{id: "different-tenant", key: tenant.Key{Hash: "caller-a"}}))
	otherRequest.SetPathValue("request_id", "req_fixture")
	otherRequest.Header.Set(v2ReceiptProofHeader, proof)
	otherResponse := httptest.NewRecorder()
	s.v2Receipt(otherResponse, otherRequest)
	if otherResponse.Code != http.StatusNotFound {
		t.Fatal("cross-tenant lookup worked against the same underlying store")
	}
}

func TestV2ReceiptWorkerRecoveryAndExpiry(t *testing.T) {
	dir := t.TempDir()
	s := Server{v2Receipts: newV2ReceiptStore(dir)}
	response := httptest.NewRecorder()
	response.Header().Set("X-Subrouter-Request-ID", "req_pending")
	w, ok := s.beginV2Receipt(response, v2ReceiptTestRequest("caller"), "sample-model").(*v2ReceiptWriter)
	if !ok {
		t.Fatal("receipt admission failed")
	}
	defer w.lease.Close()
	proof := response.Header().Get(v2ReceiptProofHeader)
	otherWorker := Server{v2Receipts: newV2ReceiptStore(dir)}
	if got := v2ReceiptTestLookup(otherWorker, "req_pending", "caller", proof); got.Code != http.StatusAccepted {
		t.Fatalf("live request across workers: %d", got.Code)
	}
	if err := w.lease.Close(); err != nil {
		t.Fatal(err)
	}
	if got := v2ReceiptTestLookup(otherWorker, "req_pending", "caller", proof); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"state": "interrupted"`) {
		t.Fatalf("abandoned request: %d", got.Code)
	}
	otherWorker.v2Receipts.now = func() time.Time { return w.receipt.StartedAt.Add(v2ReceiptTTL) }
	if got := v2ReceiptTestLookup(otherWorker, "req_pending", "caller", proof); got.Code != http.StatusNotFound {
		t.Fatalf("expired receipt: %d", got.Code)
	}
}

func TestV2ReceiptCapacityProtectsPending(t *testing.T) {
	s := Server{v2Receipts: newV2ReceiptStore("")}
	var ids []string
	for i := 0; len(ids) <= v2ReceiptCallerLimit; i++ {
		id := fmt.Sprintf("req_%d", i)
		if v2ReceiptShard(id) == 0 {
			ids = append(ids, id)
		}
	}
	begin := func(id string) (http.ResponseWriter, string) {
		response := httptest.NewRecorder()
		response.Header().Set("X-Subrouter-Request-ID", id)
		w := s.beginV2Receipt(response, v2ReceiptTestRequest("caller"), "sample-model")
		return w, response.Header().Get(v2ReceiptProofHeader)
	}
	first, firstProof := begin(ids[0])
	for _, id := range ids[1:v2ReceiptCallerLimit] {
		w, proof := begin(id)
		if proof == "" {
			t.Fatal("receipt stopped admitting below capacity")
		}
		defer finishV2Receipt(w)
	}
	lastID := ids[v2ReceiptCallerLimit]
	if _, proof := begin(lastID); proof != "" {
		t.Fatal("admitted receipt above caller capacity")
	}
	finishV2Receipt(first)
	last, lastProof := begin(lastID)
	defer finishV2Receipt(last)
	if lastProof == "" || v2ReceiptTestLookup(s, lastID, "caller", lastProof).Code != http.StatusAccepted {
		t.Fatal("finished receipt did not free capacity for pending work")
	}
	if v2ReceiptTestLookup(s, ids[0], "caller", firstProof).Code != http.StatusNotFound {
		t.Fatal("old receipt remained visible after eviction")
	}
}

func TestV2ReceiptInterruptionsAndRejections(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"stream ended early", "interrupted"}, {"JSON connection lost", "interrupted"}, {"caller cancelled", "cancelled"}, {"rejected before dispatch", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Server{v2Receipts: newV2ReceiptStore("")}
			r := v2ReceiptTestRequest("caller")
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			response := httptest.NewRecorder()
			response.Header().Set("X-Subrouter-Request-ID", "req_fixture")
			w := s.beginV2Receipt(response, r.WithContext(ctx), "claude-test")
			switch tc.name {
			case "rejected before dispatch":
				piError(w, claudeCodeAPIMessages, 400, "unsupported_protocol", "Use Messages")
			case "caller cancelled":
				cancel()
			case "JSON connection lost":
				piReply(w, claudeCodeAPIMessages, &ccInnerResponse{status: 200, header: http.Header{"Content-Type": {"application/json"}},
					body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)),
				})
			default:
				piReply(w, claudeCodeAPIMessages, &ccInnerResponse{status: 200, header: http.Header{"Content-Type": {"text/event-stream"}},
					body: io.NopCloser(strings.NewReader("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}\n\n")),
				})
			}
			finishV2Receipt(w)
			got := v2ReceiptTestLookup(s, "req_fixture", "caller", response.Header().Get(v2ReceiptProofHeader))
			if got.Code != 200 || !strings.Contains(got.Body.String(), `"state": "`+tc.want+`"`) {
				t.Fatalf("status %d, receipt %s", got.Code, got.Body.String())
			}
			if tc.name == "stream ended early" && (!strings.Contains(got.Body.String(), `"input": 7`) || !strings.Contains(got.Body.String(), `"output": null`)) {
				t.Fatalf("partial usage should preserve measured input and unknown output: %s", got.Body.String())
			}
		})
	}
}
