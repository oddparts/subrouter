package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCCStreamsRequireCompletion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		decode func(io.Reader, *ccEmitter)
		body   string
	}{
		{"chat empty", ccChatStream, ""},
		{"chat done without finish", ccChatStream, "data: [DONE]\n\n"},
		{"chat truncated", ccChatStream, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"},
		{"responses empty", ccResponsesStream, ""},
		{"responses truncated", ccResponsesStream, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"},
		{"chat unsupported finish", ccChatStream, "data: {\"choices\":[{\"finish_reason\":\"content_filter\"}]}\n\n"},
		{"responses terminal without response", ccResponsesStream, "data: {\"type\":\"response.completed\"}\n\n"},
		{"chat malformed", ccChatStream, "data: {broken}\n\ndata: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n"},
		{"responses malformed", ccResponsesStream, "data: {broken}\n\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n"},
		{"responses unsupported incomplete", ccResponsesStream, "data: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"content_filter\"}}}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprint(stream), func(t *testing.T) {
					w := httptest.NewRecorder()
					e := newCCEmitter(w, "model", stream)
					tc.decode(strings.NewReader(tc.body), e)
					if e.failed == nil || e.stop != "" {
						t.Fatalf("incomplete stream accepted: failed=%v stop=%q", e.failed, e.stop)
					}
					if strings.Contains(w.Body.String(), "event: message_stop") {
						t.Fatal("incomplete stream emitted message_stop")
					}
				})
			}
		})
	}
}

func TestCCStreamsRejectInvalidToolArguments(t *testing.T) {
	for _, args := range []string{`{"x":`, `null`, `[]`, `"text"`} {
		for _, kind := range []string{"chat", "responses"} {
			t.Run(kind+args, func(t *testing.T) {
				w := httptest.NewRecorder()
				e := newCCEmitter(w, "model", true)
				if kind == "chat" {
					body := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"a\",\"function\":{\"name\":\"Read\",\"arguments\":%q}}]},\"finish_reason\":\"tool_calls\"}]}\n\n", args)
					ccChatStream(strings.NewReader(body), e)
				} else {
					body := fmt.Sprintf("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"a\",\"name\":\"Read\",\"arguments\":%q}}\n\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n", args)
					ccResponsesStream(strings.NewReader(body), e)
				}
				if e.failed == nil || strings.Contains(w.Body.String(), `"type":"tool_use"`) || strings.Contains(w.Body.String(), "event: message_stop") {
					t.Fatalf("invalid tool was emitted: failed=%v body=%s", e.failed, w.Body.String())
				}
			})
		}
	}
}

func TestCCResponsesMaxTokensCompletion(t *testing.T) {
	body := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\ndata: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}}\n\n"
	w := httptest.NewRecorder()
	e := newCCEmitter(w, "model", true)
	ccResponsesStream(strings.NewReader(body), e)
	if e.failed != nil || e.stop != "max_tokens" || !strings.Contains(w.Body.String(), "event: message_stop") {
		t.Fatalf("max token terminal outcome missing: failed=%v stop=%q body=%s", e.failed, e.stop, w.Body.String())
	}
}

type ccFailedWriter struct {
	calls  int
	header http.Header
}

func (w *ccFailedWriter) Header() http.Header       { return w.header }
func (w *ccFailedWriter) WriteHeader(int)           {}
func (w *ccFailedWriter) Write([]byte) (int, error) { w.calls++; return 0, io.ErrClosedPipe }

func TestCCStreamStopsAfterClientWriteFailure(t *testing.T) {
	for _, decode := range []func(io.Reader, *ccEmitter){ccChatStream, ccResponsesStream} {
		w := &ccFailedWriter{header: http.Header{}}
		e := newCCEmitter(w, "model", true)
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"text\"}}],\"type\":\"response.output_text.delta\",\"delta\":\"text\"}\n\ndata: {\"choices\":[{\"finish_reason\":\"stop\"}],\"type\":\"response.completed\",\"response\":{}}\n\n"
		decode(strings.NewReader(body), e)
		if w.calls != 1 || e.failed == nil || e.stop != "" {
			t.Fatalf("continued after failed client write: calls=%d failed=%v stop=%q", w.calls, e.failed, e.stop)
		}
	}
}

func TestCCEventsRejectMalformedJSON(t *testing.T) {
	called := false
	err := ccEvents(strings.NewReader("data: invalid\n\n"), func(map[string]any) bool { called = true; return true })
	if err == nil || called {
		t.Fatalf("malformed event accepted: err=%v called=%v", err, called)
	}
}

type ccStreamFrameReader struct {
	frame string
	reads int
}

func (r *ccStreamFrameReader) Read(p []byte) (int, error) {
	r.reads++
	if r.frame == "" {
		return 0, io.ErrUnexpectedEOF
	}
	n := copy(p, r.frame)
	r.frame = r.frame[n:]
	return n, nil
}

func TestCCResponsesTerminalDoesNotWaitForEOF(t *testing.T) {
	r := &ccStreamFrameReader{frame: "data: {\"type\":\"response.completed\",\"response\":{}}\n\n"}
	e := newCCEmitter(httptest.NewRecorder(), "model", false)
	ccResponsesStream(r, e)
	if r.reads != 1 || e.outcome != ccStreamCompleted || e.failed != nil {
		t.Fatalf("terminal event waited for stream close: reads=%d outcome=%v failed=%v", r.reads, e.outcome, e.failed)
	}
}

func TestCCStreamsStopReadingAfterFailedWrite(t *testing.T) {
	for _, decode := range []func(io.Reader, *ccEmitter){ccChatStream, ccResponsesStream} {
		r := &ccStreamFrameReader{frame: "data: {\"choices\":[{\"delta\":{\"content\":\"text\"}}],\"type\":\"response.output_text.delta\",\"delta\":\"text\"}\n\n"}
		w := &ccFailedWriter{header: http.Header{}}
		e := newCCEmitter(w, "model", true)
		decode(r, e)
		if r.reads != 1 || e.outcome != ccStreamInterrupted {
			t.Fatalf("continued reading after failed write: reads=%d outcome=%v", r.reads, e.outcome)
		}
	}
}

func TestCCStreamReadFailureDoesNotCompleteOpenBlock(t *testing.T) {
	for _, decode := range []func(io.Reader, *ccEmitter){ccChatStream, ccResponsesStream} {
		r := &ccStreamFrameReader{frame: "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}],\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"}
		w := httptest.NewRecorder()
		e := newCCEmitter(w, "model", true)
		decode(r, e)
		body := w.Body.String()
		if e.outcome != ccStreamInterrupted || !strings.Contains(body, "event: error") || strings.Contains(body, "event: content_block_stop") || strings.Contains(body, "event: message_stop") {
			t.Fatalf("read failure completed a block: outcome=%v body=%s", e.outcome, body)
		}
	}
}

func TestCCChatRequiresToolFinishReason(t *testing.T) {
	for _, finish := range []string{"stop", "length", ""} {
		w := httptest.NewRecorder()
		e := newCCEmitter(w, "model", true)
		body := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"a\",\"function\":{\"name\":\"Read\",\"arguments\":\"{}\"}}]},\"finish_reason\":%q}]}\n\n", finish)
		ccChatStream(strings.NewReader(body), e)
		if e.failed == nil || strings.Contains(w.Body.String(), `"type":"tool_use"`) || strings.Contains(w.Body.String(), "event: message_stop") {
			t.Fatalf("tool emitted without tool finish reason %q: failed=%v body=%s", finish, e.failed, w.Body.String())
		}
	}
}

type ccFlushFailedWriter struct {
	*httptest.ResponseRecorder
	flushes int
}

func (w *ccFlushFailedWriter) FlushError() error {
	w.flushes++
	return io.ErrClosedPipe
}

func TestCCStreamStopsAfterFlushFailure(t *testing.T) {
	w := &ccFlushFailedWriter{ResponseRecorder: httptest.NewRecorder()}
	e := newCCEmitter(w, "model", true)
	ccChatStream(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"text\"},\"finish_reason\":\"stop\"}]}\n\n"), e)
	if w.flushes != 1 || e.outcome != ccStreamInterrupted || e.stop != "" {
		t.Fatalf("continued after failed flush: flushes=%d outcome=%v stop=%q", w.flushes, e.outcome, e.stop)
	}
}

func TestCCStreamsRejectMissingToolIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		decode     func(io.Reader, *ccEmitter)
	}{
		{name: "responses", body: `data: {"type":"response.output_item.done","item":{"type":"function_call","name":"Read","arguments":"{}"}}` + "\n\n" + `data: {"type":"response.completed","response":{}}` + "\n\n", decode: ccResponsesStream},
		{name: "chat", body: `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"Read","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n", decode: ccChatStream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			e := newCCEmitter(w, "model", true)
			tc.decode(strings.NewReader(tc.body), e)
			if e.failed == nil || strings.Contains(w.Body.String(), "event: message_stop") || strings.Contains(w.Body.String(), `"type":"tool_use"`) {
				t.Fatalf("missing tool identity completed: %s", w.Body.String())
			}
		})
	}
}

func TestCCChatKeepsDelayedToolIdentity(t *testing.T) {
	body := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"Read","arguments":"{"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"actual-call","function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	w := httptest.NewRecorder()
	e := newCCEmitter(w, "model", false)
	ccChatStream(strings.NewReader(body), e)
	if e.failed != nil || len(e.content) != 1 || e.content[0]["id"] != "actual-call" {
		t.Fatalf("tool identity=%v failure=%v", e.content, e.failed)
	}
}
