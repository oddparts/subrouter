package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func TestGoogleResponsesBodyDropsWebSocketFieldsAndKeepsTurnOptions(t *testing.T) {
	create := map[string]json.RawMessage{
		"type":                 json.RawMessage(`"response.create"`),
		"previous_response_id": json.RawMessage(`"resp_old"`),
		"generate":             json.RawMessage(`false`),
		"model":                json.RawMessage(`"gemini-2.5-pro"`),
		"temperature":          json.RawMessage(`0.2`),
	}
	input := []json.RawMessage{json.RawMessage(`{"role":"user","content":"hi"}`)}
	got, err := googleResponsesBody(create, input)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(got, &body); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"type", "previous_response_id", "generate"} {
		if _, ok := body[key]; ok {
			t.Errorf("body retained websocket field %q", key)
		}
	}
	if string(body["stream"]) != "true" {
		t.Fatal("WebSocket turns need SSE from the inner handler")
	}
	if string(body["model"]) != `"gemini-2.5-pro"` || string(body["temperature"]) != "0.2" {
		t.Fatal("body lost turn options")
	}
	var gotInput []json.RawMessage
	if err := json.Unmarshal(body["input"], &gotInput); err != nil || len(gotInput) != 1 {
		t.Fatal("body lost the input sequence")
	}
}

func TestGoogleWebSocketSSEWriterForwardsEventsAndKeepsCompletedResponse(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		writer := &googleWebSocketSSEWriter{conn: conn, responseID: "resp_websocket_1"}
		stream := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n" +
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"output\":[{\"type\":\"message\"}]}}\n\n"
		if _, err := writer.Write([]byte(stream[:len(stream)/2])); err != nil {
			t.Error(err)
		}
		if _, err := writer.Write([]byte(stream[len(stream)/2:])); err != nil {
			t.Error(err)
		}
		if writer.completed == nil || jsonString(writer.completed["id"]) != "resp_websocket_1" {
			t.Error("completed response was not retained")
		}
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, want := range []string{"response.output_text.delta", "response.completed"} {
		_, message, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		var event map[string]json.RawMessage
		if err := json.Unmarshal(message, &event); err != nil {
			t.Fatal(err)
		}
		if got := jsonString(event["type"]); got != want {
			t.Fatalf("event type = %q, want %q", got, want)
		}
	}
}
