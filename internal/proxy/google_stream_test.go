package proxy

import (
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGoogleChunksStream(t *testing.T) {
	body := ": keepalive\r\nevent: message\r\nid: 1\r\ndata: {\"response\":{\"candidates\":[{\"index\":0}]},\"metadata\":{}}\r\n\r\ndata: {\"candidates\":[{\"index\":1}]}\r\n\r\n"
	next := googleChunks(strings.NewReader(body), true, true)
	for _, want := range []string{`{"candidates":[{"index":0}]}`, `{"candidates":[{"index":1}]}`} {
		got, err := next()
		if err != nil || string(got) != want {
			t.Fatalf("next() returned unexpected chunk (err=%v)", err)
		}
	}
	if _, err := next(); !errors.Is(err, io.EOF) {
		t.Fatalf("next() error = %v; want EOF", err)
	}
}

func TestGoogleChunksErrors(t *testing.T) {
	for name, body := range map[string]string{
		"malformed":   "data: nope\n\n",
		"truncated":   "data: {\"candidates\":[]}\n",
		"event error": "event: error\ndata: {\"message\":\"failed\"}\n\n",
		"error body":  "data: {\"error\":{\"message\":\"failed\"}}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := googleChunks(strings.NewReader(body), true, false)(); err == nil {
				t.Fatal("expected stream error")
			}
		})
	}
}

func TestGoogleChunksBufferedAndEnvelope(t *testing.T) {
	got, err := googleChunks(strings.NewReader(`{"response":{"candidates":[]},"metadata":{"requestId":"x"}}`), false, true)()
	if err != nil || string(got) != `{"candidates":[]}` {
		t.Fatalf("googleChunks() returned unexpected response (err=%v)", err)
	}
	if _, err := googleChunks(strings.NewReader(`{"response":null}`), false, true)(); err == nil {
		t.Fatal("expected invalid envelope error")
	}
}

func TestGoogleNativeReply(t *testing.T) {
	w := httptest.NewRecorder()
	chunks := [][]byte{[]byte(`{"candidates":[{"index":0}]}`), []byte(`{"candidates":[{"index":1,"finishReason":"STOP"}]}`)}
	i := 0
	next := func() ([]byte, error) {
		if i == len(chunks) {
			return nil, io.EOF
		}
		chunk := chunks[i]
		i++
		return chunk, nil
	}
	if err := googleNativeReply(w, "gemini", true, next); err != nil {
		t.Fatal(err)
	}
	if got, want := w.Header().Get("Content-Type"), "text/event-stream"; got != want {
		t.Fatalf("Content-Type = %q; want %q", got, want)
	}
	if got, want := w.Body.String(), "data: {\"candidates\":[{\"index\":0}]}\n\ndata: {\"candidates\":[{\"index\":1,\"finishReason\":\"STOP\"}]}\n\n"; got != want {
		t.Fatal("googleNativeReply() wrote unexpected SSE frames")
	}
}
