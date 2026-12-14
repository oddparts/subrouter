package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gorilla/websocket"
)

const googleWebSocketHistoryLimit = 4 << 20
const googleWebSocketPendingLimit = 4 << 20

// googleWebSocket adapts Responses WebSocket turns to the Google HTTP/SSE path.
func (s Server) googleWebSocket(w http.ResponseWriter, r *http.Request) {
	if !webSocketOriginAllowed(r) {
		http.Error(w, "websocket origin not allowed", http.StatusForbidden)
		return
	}
	upgrader := websocket.Upgrader{}
	headers := make(http.Header)
	r = s.accountingWebSocketUpgrade(r, headers)
	client, err := upgrader.Upgrade(w, r, headers)
	if err != nil {
		return
	}
	markWebSocketUpgraded(r.Context())
	defer client.Close()
	client.SetReadLimit(maxWebSocketMessageBytes)
	type clientMessage struct {
		kind int
		data []byte
		err  error
	}
	incoming := make(chan clientMessage, 1)
	go func() {
		for {
			kind, data, err := client.ReadMessage()
			select {
			case incoming <- clientMessage{kind: kind, data: data, err: err}:
			case <-r.Context().Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	var activeCancel context.CancelFunc
	defer func() {
		if activeCancel != nil {
			activeCancel()
		}
	}()
	responses := make(map[string][]json.RawMessage)
	var historyBytes int
	var pending [][]byte
	var pendingBytes int
	var boundModel string
	for {
		var data []byte
		if len(pending) > 0 {
			data = pending[0]
			pendingBytes -= len(data)
			pending = pending[1:]
		} else {
			message := <-incoming
			if message.err != nil {
				return
			}
			if message.kind != websocket.TextMessage {
				continue
			}
			data = message.data
		}
		var event map[string]json.RawMessage
		if json.Unmarshal(data, &event) != nil {
			_ = writeGoogleWebSocketError(client, "invalid_request", "Invalid response.create event")
			continue
		}
		typ := jsonString(event["type"])
		if typ == "response.cancel" {
			if activeCancel != nil {
				activeCancel()
			}
			continue
		}
		if typ != "response.create" {
			continue
		}
		create := event
		model := jsonString(create["model"])
		requestID := rand.Text()
		turn := s.newAccountingRequest(r, requestID, "websocket", model)
		if boundModel != "" && model != "" && model != boundModel {
			turn.finish(0, "rejected")
			_ = writeGoogleWebSocketError(client, "model_mismatch", "A WebSocket session cannot change models")
			continue
		}
		if boundModel == "" && model != "" {
			boundModel = model
		}
		if boundModel != "" && model == "" {
			create["model"], _ = json.Marshal(boundModel)
		}
		var input []json.RawMessage
		if previous := jsonString(create["previous_response_id"]); previous != "" {
			prior, ok := responses[previous]
			if !ok {
				turn.finish(0, "rejected")
				_ = writeGoogleWebSocketError(client, "invalid_previous_response_id", "The previous response is not available in this WebSocket session")
				continue
			}
			input = append(input, prior...)
		}
		if raw := create["input"]; len(raw) != 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			var items []json.RawMessage
			if json.Unmarshal(raw, &items) == nil {
				input = append(input, items...)
			} else {
				var text string
				if json.Unmarshal(raw, &text) == nil {
					message, _ := json.Marshal(map[string]any{"role": "user", "content": []map[string]string{{"type": "input_text", "text": text}}})
					input = append(input, message)
				} else {
					input = append(input, append(json.RawMessage(nil), raw...))
				}
			}
		}
		if generate, ok := create["generate"]; ok && bytes.Equal(bytes.TrimSpace(generate), []byte("false")) {
			id := "resp_" + nextTranscriptStreamID()
			created, _ := json.Marshal(map[string]any{"type": "response.created", "response": map[string]any{"id": id, "object": "response", "status": "in_progress", "model": boundModel, "output": []any{}}})
			completed, _ := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"id": id, "object": "response", "status": "completed", "model": boundModel, "output": []any{}}})
			if client.WriteMessage(websocket.TextMessage, created) != nil {
				turn.finish(0, "interrupted")
				return
			}
			turn.firstByte()
			if client.WriteMessage(websocket.TextMessage, completed) != nil {
				turn.finish(0, "interrupted")
				return
			}
			turn.finish(0, "success")
			if len(responses) >= 256 {
				responses = make(map[string][]json.RawMessage)
				historyBytes = 0
			}
			responses[id] = []json.RawMessage{}
			continue
		}
		body, err := googleResponsesBody(create, input)
		if err != nil {
			turn.finish(0, "rejected")
			_ = writeGoogleWebSocketError(client, "invalid_request", "Could not encode response.create event")
			continue
		}
		ctx, cancel := context.WithCancel(withAccountingRequest(r.Context(), turn))
		activeCancel = cancel
		responseID := "resp_" + nextTranscriptStreamID()
		collector := &googleWebSocketSSEWriter{conn: client, responseID: responseID, accounting: turn}
		collector.Header().Set("X-Subrouter-Request-ID", requestID)
		req := r.Clone(ctx)
		req.Method = http.MethodPost
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
		req.Header = r.Header.Clone()
		req.Header.Set("Content-Type", "application/json")
		// Each connection processes one turn at a time, matching Responses WS ordering.
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer collector.finishAccounting(ctx)
			s.googleResponses(collector, req)
		}()
		finished := false
		for !finished {
			select {
			case <-done:
				finished = true
			case message := <-incoming:
				if message.err != nil {
					cancel()
					_ = client.Close()
					<-done
					return
				}
				if message.kind != websocket.TextMessage {
					continue
				}
				var control map[string]json.RawMessage
				if json.Unmarshal(message.data, &control) == nil && jsonString(control["type"]) == "response.cancel" {
					cancel()
				} else if len(pending) < 8 && pendingBytes+len(message.data) <= googleWebSocketPendingLimit {
					pending = append(pending, message.data)
					pendingBytes += len(message.data)
				} else {
					cancel()
					<-done
					activeCancel = nil
					_ = writeGoogleWebSocketError(client, "too_many_pending_requests", "Too many queued response.create events")
					return
				}
			}
		}
		cancel()
		activeCancel = nil
		if collector.err != nil {
			return
		}
		if collector.completed == nil {
			_ = writeGoogleWebSocketError(client, "google_request_failed", "Google Responses request failed")
			continue
		}
		resp := collector.completed
		id := jsonString(resp["id"])
		output := responseOutput(resp)
		if id != "" && output != nil {
			size := 0
			for _, item := range input {
				size += len(item)
			}
			for _, item := range output {
				size += len(item)
			}
			if size > googleWebSocketHistoryLimit-historyBytes || len(responses) >= 256 {
				responses = make(map[string][]json.RawMessage)
				historyBytes = 0
			} else {
				responses[id] = append(append([]json.RawMessage(nil), input...), output...)
				historyBytes += size
			}
		}
	}
}

func writeGoogleWebSocketError(conn *websocket.Conn, code, message string) error {
	event, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"code": code, "message": message}})
	return conn.WriteMessage(websocket.TextMessage, event)
}

func googleResponsesBody(create map[string]json.RawMessage, input []json.RawMessage) ([]byte, error) {
	request := make(map[string]json.RawMessage, len(create)+1)
	for key, value := range create {
		switch key {
		case "type", "previous_response_id", "generate", "input":
			continue
		}
		request[key] = value
	}
	rawInput, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	request["input"] = rawInput
	request["stream"] = json.RawMessage("true")
	return json.Marshal(request)
}

func responseOutput(response map[string]json.RawMessage) []json.RawMessage {
	var items []json.RawMessage
	if json.Unmarshal(response["output"], &items) != nil {
		return nil
	}
	return items
}

func jsonString(value json.RawMessage) string {
	var result string
	_ = json.Unmarshal(value, &result)
	return result
}

type googleWebSocketSSEWriter struct {
	header     http.Header
	conn       *websocket.Conn
	responseID string
	buffer     []byte
	completed  map[string]json.RawMessage
	err        error
	accounting *accountingRequest
	status     int
	outcome    string
}

func (w *googleWebSocketSSEWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *googleWebSocketSSEWriter) WriteHeader(status int) { w.status = status }
func (w *googleWebSocketSSEWriter) Flush()                 {}

func (w *googleWebSocketSSEWriter) finishAccounting(ctx context.Context) {
	outcome := w.outcome
	if outcome == "" || outcome == "interrupted" {
		switch {
		case ctx.Err() != nil:
			outcome = "cancelled"
		case w.status >= 400:
			outcome = ""
		default:
			outcome = "interrupted"
		}
	}
	w.accounting.finish(w.status, outcome)
}

func (w *googleWebSocketSSEWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.buffer = append(w.buffer, p...)
	if len(w.buffer) > maxWebSocketMessageBytes {
		w.err = errors.New("google websocket event too large")
		return 0, w.err
	}
	for {
		at := bytes.Index(w.buffer, []byte("\n\n"))
		if at < 0 {
			break
		}
		frame := append([]byte(nil), w.buffer[:at]...)
		w.buffer = w.buffer[at+2:]
		var payload []byte
		for _, line := range bytes.Split(frame, []byte("\n")) {
			line = bytes.TrimSuffix(line, []byte("\r"))
			if bytes.HasPrefix(line, []byte("data:")) {
				payload = append(payload, bytes.TrimSpace(line[len("data:"):])...)
			}
		}
		if len(payload) == 0 {
			continue
		}
		var event map[string]json.RawMessage
		var kind, status string
		if json.Unmarshal(payload, &event) == nil {
			kind = jsonString(event["type"])
			if response, err := decodeRawObject(event["response"]); err == nil && response != nil {
				response["id"], _ = json.Marshal(w.responseID)
				event["response"], _ = json.Marshal(response)
				payload, _ = json.Marshal(event)
				status = jsonString(response["status"])
				if kind == "response.completed" || kind == "response.incomplete" || kind == "response.failed" {
					w.completed = response
				}
			}
		}
		if err := w.conn.WriteMessage(websocket.TextMessage, payload); err != nil {
			w.err = err
			return 0, err
		}
		w.accounting.firstByte()
		if outcome, _ := webSocketTerminalOutcome(kind, status, codexFailureNone); outcome != "" {
			if jsonString(event["code"]) == "stream_interrupted" {
				outcome = "interrupted"
			}
			w.outcome = outcome
		}
	}
	return len(p), nil
}

func decodeRawObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var value map[string]json.RawMessage
	err := json.Unmarshal(raw, &value)
	return value, err
}
