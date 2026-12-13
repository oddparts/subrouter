package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

const codexSealedReasoningMaxErrorBytes = 512

func codexProviderForced(r *http.Request, header string) bool {
	switch strings.ToLower(strings.TrimSpace(r.Header.Get(header))) {
	case "force", "1", "true", "yes", "only":
		return true
	}
	return false
}

func codexSessionKey(agentType, sessionID string) string {
	if sessionID == "" {
		return ""
	}
	return agentType + "\x00" + sessionID
}

func isCodexResponsesPost(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	switch path {
	case "/responses", "/v1/responses", "/backend-api/codex/responses":
		return true
	default:
		return false
	}
}

// ChatGPT session identifiers are local to routing and invalid in Platform payloads.
func prepareExplicitOpenAIResponses(r *http.Request, maxBodyBytes int64) error {
	if r.GetBody == nil {
		return errors.New("request exceeds the replay buffer")
	}
	reader, err := r.GetBody()
	if err != nil {
		return err
	}
	defer reader.Close()
	wire, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	body, err := decodedJSONRequestBody(wire, r.Header.Get("Content-Encoding"), maxBodyBytes)
	if err != nil {
		return err
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil || payload == nil {
		return errors.New("invalid Responses JSON object")
	}
	changed := false
	for _, field := range []string{"session_id", "conversation_id", "thread_id"} {
		if _, exists := payload[field]; exists {
			delete(payload, field)
			changed = true
		}
	}
	if !changed && r.Header.Get("Content-Encoding") == "" {
		return nil
	}
	if changed {
		body, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	r.ContentLength = int64(len(body))
	r.Header.Del("Content-Encoding")
	return nil
}

const codexOverloadSniffBytes = 128 * 1024

// A successful HTTP status can hide a failed Codex turn before visible output.
func codexStreamFailure(response *http.Response) (codexFailureClass, *http.Response) {
	if response == nil || response.Body == nil {
		return codexFailureNone, response
	}
	// Only a 2xx stream hides its failure behind the status. A non-2xx SSE
	// body must name capacity to count, which codexCapacityBody decides; an
	// unrecognized code there is the client's error, not a pool failure.
	if !codexSuccessStatus(response.StatusCode) || !codexEventStream(response) {
		return codexFailureNone, response
	}
	class, _, replaced := codexStreamPeek(response)
	return class, replaced
}

func codexEventStream(response *http.Response) bool {
	return strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream")
}

// Release silent streams promptly so normal reasoning can continue.
const codexStreamPeekTimeout = 3 * time.Second

// Keep the peek verdict with the replayed bytes so retry layers reuse it.
func codexStreamPeek(response *http.Response) (codexFailureClass, bool, *http.Response) {
	if peeked, ok := response.Body.(*codexPeekedBody); ok && !peeked.consumed {
		return peeked.class, peeked.capacity, response
	}
	rest := response.Body
	reader := bufioReaderForSniff(rest)
	lines := make(chan codexSniffLine, 1)
	proceed := make(chan struct{})
	stop := make(chan struct{})
	go func() {
		for {
			line, err := reader.ReadBytes('\n')
			lines <- codexSniffLine{line: line, err: err}
			if err != nil {
				return
			}
			select {
			case <-proceed:
			case <-stop:
				return
			}
		}
	}()
	timer := time.NewTimer(codexStreamPeekTimeout)
	defer timer.Stop()
	var peeked bytes.Buffer
	var event bytes.Buffer
	var failurePayload []byte
	restitch := func(class codexFailureClass, capacity bool, pending io.Reader) (codexFailureClass, bool, *http.Response) {
		readers := []io.Reader{bytes.NewReader(peeked.Bytes())}
		if pending != nil {
			readers = append(readers, pending)
		}
		readers = append(readers, reader, rest)
		response.Body = &codexPeekedBody{
			Reader:   io.MultiReader(readers...),
			Closer:   rest,
			class:    class,
			capacity: capacity,
			payload:  failurePayload,
		}
		return class, capacity, response
	}
	for {
		select {
		case <-timer.C:
			// The reader goroutine may be blocked on the upstream; whatever
			// line it is reading is delivered in order ahead of the rest.
			close(stop)
			return restitch(codexFailureNone, false, &codexPendingLine{lines: lines})
		case sniffed := <-lines:
			peeked.Write(sniffed.line)
			if sniffed.err != nil {
				// The stream ended (or stalled into an error) inside the
				// sniff window: decide on whatever is buffered.
				failurePayload = sseEventData(event.Bytes())
				class, capacity := codexAbsorbableStreamFailure(failurePayload)
				return restitch(class, capacity, nil)
			}
			decided, class, capacity := false, codexFailureNone, false
			if len(bytes.TrimSpace(sniffed.line)) > 0 {
				event.Write(sniffed.line)
			} else if payload := sseEventData(event.Bytes()); len(payload) > 0 {
				event.Reset()
				switch turnClass, turnCapacity := codexTurnFailure(payload); {
				case turnClass == codexFailureQuota:
					decided, class, failurePayload = true, codexFailureQuota, payload
				case turnClass == codexFailureServer:
					decided, class, capacity, failurePayload = true, codexFailureServer, turnCapacity, payload
				case turnClass == codexFailureThrottle:
					decided, class, failurePayload = true, codexFailureThrottle, payload
				case turnClass == codexFailureClient:
					// Terminal, but every provider refuses it the same way:
					// it passes through.
					decided = true
				case codexStreamVisibleOutput(payload):
					decided = true
				}
			} else {
				event.Reset()
			}
			if decided || peeked.Len() >= codexOverloadSniffBytes {
				close(stop)
				return restitch(class, capacity, nil)
			}
			proceed <- struct{}{}
		}
	}
}

// Stop replaying once clients may have displayed or stored any output.
func codexStreamVisibleOutput(payload []byte) bool {
	var event struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(payload, &event) != nil {
		return false
	}
	eventType := strings.ToLower(event.Type)
	switch eventType {
	case "response.completed", "response.incomplete", "response.done":
		return true
	}
	return strings.HasSuffix(eventType, ".delta") || strings.HasSuffix(eventType, ".done")
}

type codexSniffLine struct {
	line []byte
	err  error
}

// Yield the outstanding line before anyone resumes reading from bufio.
type codexPendingLine struct {
	lines <-chan codexSniffLine
	buf   []byte
	err   error
	done  bool
}

func (p *codexPendingLine) Read(dst []byte) (int, error) {
	if !p.done {
		sniffed := <-p.lines
		p.buf, p.err, p.done = sniffed.line, sniffed.err, true
		if p.err == io.EOF {
			p.err = nil
		}
	}
	if len(p.buf) > 0 {
		n := copy(dst, p.buf)
		p.buf = p.buf[n:]
		return n, nil
	}
	if p.err != nil {
		return 0, p.err
	}
	return 0, io.EOF
}

// codexPeekedBody is a restitched stream that remembers the peek's verdict
// until the first byte is read, so stacked transports classify once.
type codexPeekedBody struct {
	io.Reader
	io.Closer
	class    codexFailureClass
	capacity bool
	consumed bool
	// payload is the failure event (or JSON error body) the verdict came
	// from, kept for its retry hints.
	payload []byte
}

func (b *codexPeekedBody) Read(p []byte) (int, error) {
	b.consumed = true
	return b.Reader.Read(p)
}

// Only quota and server failures remain useful at a partial event boundary.
func codexAbsorbableStreamFailure(payload []byte) (codexFailureClass, bool) {
	switch class, capacity := codexTurnFailure(payload); class {
	case codexFailureQuota:
		return codexFailureQuota, false
	case codexFailureServer:
		return codexFailureServer, capacity
	}
	return codexFailureNone, false
}

func bufioReaderForSniff(body io.Reader) *bufio.Reader {
	return bufio.NewReader(body)
}

type readCloser struct {
	io.Reader
	io.Closer
}

// sseEventData concatenates the data lines of one SSE event block.
func sseEventData(event []byte) []byte {
	var data []byte
	for _, line := range bytes.Split(event, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		value, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data = append(data, bytes.TrimSpace(value)...)
	}
	return data
}

func codexEncryptedContentRejected(body []byte) bool {
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	if payload.Error.Code == "invalid_encrypted_content" {
		return true
	}
	return strings.Contains(strings.ToLower(payload.Error.Message), "encrypted content")
}

// Repair foreign sealed content while keeping readable conversation history.
func stripCodexEncryptedReasoning(payload map[string]json.RawMessage) bool {
	raw, ok := payload["input"]
	if !ok {
		return false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return false
	}
	kept := make([]json.RawMessage, 0, len(items))
	changed := false
	for _, item := range items {
		var fields map[string]json.RawMessage
		if json.Unmarshal(item, &fields) != nil {
			kept = append(kept, item)
			continue
		}
		// Compaction items can carry sealed blobs too.
		if _, sealed := fields["encrypted_content"]; !sealed {
			kept = append(kept, item)
			continue
		}
		changed = true
		// An item whose only payload was the sealed blob has nothing left to
		// send; keeping an empty shell invites a different rejection.
		delete(fields, "encrypted_content")
		if codexSealedItemIsEmpty(fields) {
			continue
		}
		rebuilt, err := json.Marshal(fields)
		if err != nil {
			return false
		}
		kept = append(kept, rebuilt)
	}
	if !changed {
		return false
	}
	rebuilt, err := json.Marshal(kept)
	if err != nil {
		return false
	}
	payload["input"] = rebuilt
	return true
}

// codexSealedItemIsEmpty reports whether an item carries no visible
// content once its sealed blob is gone.
func codexSealedItemIsEmpty(fields map[string]json.RawMessage) bool {
	for _, field := range []string{"summary", "content", "text", "output"} {
		raw, ok := fields[field]
		if !ok {
			continue
		}
		var entries []json.RawMessage
		if json.Unmarshal(raw, &entries) == nil && len(entries) > 0 {
			return false
		}
	}
	return true
}

func decodedJSONRequestBody(wireBody []byte, contentEncoding string, maxBytes int64) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(contentEncoding)) {
	case "", "identity":
		return wireBody, nil
	case "zstd":
		decoder, err := zstd.NewReader(
			bytes.NewReader(wireBody),
			zstd.WithDecoderMaxMemory(uint64(maxBytes)),
		)
		if err != nil {
			return nil, errors.New("request body has invalid zstd encoding")
		}
		defer decoder.Close()
		body, err := io.ReadAll(io.LimitReader(decoder, maxBytes+1))
		if err != nil {
			if errors.Is(err, zstd.ErrDecoderSizeExceeded) || errors.Is(err, zstd.ErrWindowSizeExceeded) {
				return nil, errors.New("decoded request body is too large to validate")
			}
			return nil, errors.New("request body has invalid zstd encoding")
		}
		if int64(len(body)) > maxBytes {
			return nil, errors.New("decoded request body is too large to validate")
		}
		return body, nil
	default:
		return nil, errors.New("request body content encoding is unsupported")
	}
}
