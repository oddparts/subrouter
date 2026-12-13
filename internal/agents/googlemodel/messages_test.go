package googlemodel

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMessagesRequestConvertsPartsConfigAndToolRoundTrip(t *testing.T) {
	callID := msgsEncodeCallID("call-7", "opaque signature", "lookup", "test-call")
	input := `{"system":"rules","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"` + callID + `","name":"lookup","input":{"q":"x"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + callID + `","content":{"ok":true}}]}],"temperature":0.3,"max_tokens":90,"thinking":{"type":"enabled","budget_tokens":1200},"tools":[{"name":"lookup","description":"find","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}]}`
	out, err := MessagesRequest([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	contents := got["contents"].([]any)
	modelParts := contents[0].(map[string]any)["parts"].([]any)
	modelPart := modelParts[0].(map[string]any)
	call := modelPart["functionCall"].(map[string]any)
	if modelPart["thoughtSignature"] != "opaque signature" || call["id"] != "call-7" {
		t.Fatal("tool call identity lost")
	}
	userParts := contents[1].(map[string]any)["parts"].([]any)
	fr := userParts[0].(map[string]any)["functionResponse"].(map[string]any)
	if fr["name"] != "lookup" || fr["id"] != "call-7" {
		t.Fatal("tool result identity lost")
	}
	cfg := got["generationConfig"].(map[string]any)
	if cfg["maxOutputTokens"] != float64(90) {
		t.Fatal("max output tokens missing")
	}
	if _, ok := cfg["thinkingConfig"]; !ok {
		t.Fatal("thinking config missing")
	}
	if _, ok := got["systemInstruction"]; !ok {
		t.Fatal("system instruction missing")
	}
}

func TestMessagesRequestRejectsUnsupportedImageSource(t *testing.T) {
	_, err := MessagesRequest([]byte(`{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://example.invalid/x"}}]}]}`))
	if err == nil || !strings.Contains(err.Error(), "base64") {
		t.Fatalf("expected image source error, got %v", err)
	}
}

func TestMessagesReplyJSONAndStream(t *testing.T) {
	body := []byte(`{"candidates":[{"content":{"parts":[{"text":"hello"},{"functionCall":{"id":"c1","name":"lookup","args":{"x":1}},"thoughtSignature":"sig"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3}}`)
	read := msgsTestReader(body)
	w := httptest.NewRecorder()
	if err := MessagesReply(w, "gemini-test", false, read); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["stop_reason"] != "tool_use" || got["model"] != "gemini-test" {
		t.Fatal("tool call response had incorrect stop reason")
	}
	if got["id"] == "msg_gemini" || strings.Contains(got["id"].(string), ":") {
		t.Fatal("response id is not unique-format")
	}
	blocks := got["content"].([]any)
	tool := blocks[1].(map[string]any)
	if id := tool["id"].(string); id == "" || strings.Contains(id, ":") {
		t.Fatal("tool call id missing or invalid")
	}

	count := 0
	streamRead := func() ([]byte, error) {
		if count == 0 {
			count++
			return body, nil
		}
		return nil, io.EOF
	}
	w = httptest.NewRecorder()
	if err := MessagesReply(w, "gemini-test", true, streamRead); err != nil {
		t.Fatal(err)
	}
	if w.Header().Get("Content-Type") != "text/event-stream" || !strings.Contains(w.Body.String(), "event: message_stop") {
		t.Fatal("invalid SSE reply")
	}
	stream := w.Body.String()
	firstStart := strings.Index(stream, "event: content_block_start")
	textStop := strings.Index(stream, "event: content_block_stop")
	secondStart := strings.Index(stream[firstStart+1:], "event: content_block_start")
	if firstStart < 0 || textStop < 0 || secondStart < 0 || textStop > firstStart+1+secondStart {
		t.Fatal("SSE blocks overlap or are out of order")
	}
}

func TestMessagesReplyMakesParallelEmptyIDCallsUniqueAndMapsUsage(t *testing.T) {
	body := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"n":1}},"thoughtSignature":"sig-a"},{"functionCall":{"name":"lookup","args":{"n":2}},"thoughtSignature":"sig-b"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":4,"candidatesTokenCount":3,"thoughtsTokenCount":2}}`)
	w := httptest.NewRecorder()
	if err := MessagesReply(w, "gemini-test", false, msgsTestReader(body)); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	blocks := got["content"].([]any)
	id0 := blocks[0].(map[string]any)["id"].(string)
	id1 := blocks[1].(map[string]any)["id"].(string)
	if id0 == id1 || strings.Contains(id0, ":") || strings.Contains(id1, ":") {
		t.Fatal("parallel tool ids are not unique")
	}
	usage := got["usage"].(map[string]any)
	if usage["input_tokens"] != float64(6) || usage["cache_read_input_tokens"] != float64(4) || usage["output_tokens"] != float64(5) {
		t.Fatal("usage token accounting is incorrect")
	}
	input, err := MessagesRequest([]byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"` + id0 + `","name":"lookup","input":{"n":1}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var converted map[string]any
	if err := json.Unmarshal(input, &converted); err != nil {
		t.Fatal(err)
	}
	part := converted["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)
	if part["thoughtSignature"] != "sig-a" {
		t.Fatal("tool thought signature was not retained")
	}
}

func TestMessagesReplyIDsChangeBetweenResponses(t *testing.T) {
	body := []byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)
	first, second := httptest.NewRecorder(), httptest.NewRecorder()
	if err := MessagesReply(first, "gemini-test", false, msgsTestReader(body)); err != nil {
		t.Fatal(err)
	}
	if err := MessagesReply(second, "gemini-test", false, msgsTestReader(body)); err != nil {
		t.Fatal(err)
	}
	var a, b map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if a["id"] == b["id"] {
		t.Fatal("response ids were reused")
	}
}

func TestMessagesReplyStreamClosesThinkingAndTextBlocksInOrder(t *testing.T) {
	body := []byte(`{"candidates":[{"content":{"parts":[{"text":"reason","thought":true},{"text":"answer"},{"functionCall":{"name":"lookup","args":{"q":1}}}]},"finishReason":"STOP"}]}`)
	w := httptest.NewRecorder()
	if err := MessagesReply(w, "gemini-test", true, msgsTestReader(body)); err != nil {
		t.Fatal(err)
	}
	stream := w.Body.String()
	firstStart := strings.Index(stream, "event: content_block_start")
	if firstStart < 0 {
		t.Fatal("missing content block")
	}
	firstStop := strings.Index(stream[firstStart+1:], "event: content_block_stop") + firstStart + 1
	secondStart := strings.Index(stream[firstStart+1:], "event: content_block_start") + firstStart + 1
	if firstStop <= firstStart || secondStart <= firstStop {
		t.Fatal("expected sequential thinking, text, and tool blocks")
	}
	secondStop := strings.Index(stream[secondStart+1:], "event: content_block_stop") + secondStart + 1
	thirdStart := strings.Index(stream[secondStart+1:], "event: content_block_start") + secondStart + 1
	if secondStop <= secondStart || thirdStart <= secondStop {
		t.Fatal("SSE block did not stop before the next block")
	}
}

func msgsTestReader(body []byte) func() ([]byte, error) {
	read := false
	return func() ([]byte, error) {
		if read {
			return nil, io.EOF
		}
		read = true
		return body, nil
	}
}

func TestMessagesReplyDoesNotSucceedOnEmptyEOF(t *testing.T) {
	w := httptest.NewRecorder()
	err := MessagesReply(w, "gemini-test", true, func() ([]byte, error) { return nil, io.EOF })
	if err == nil || !strings.Contains(err.Error(), "without a candidate") {
		t.Fatalf("expected truncated stream error, got %v", err)
	}
}

func TestMessagesReplyDoesNotSucceedBeforeFinishReason(t *testing.T) {
	count := 0
	w := httptest.NewRecorder()
	err := MessagesReply(w, "gemini-test", true, func() ([]byte, error) {
		if count == 0 {
			count++
			return []byte(`{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`), nil
		}
		return nil, io.EOF
	})
	if err == nil || !strings.Contains(err.Error(), "finish reason") {
		t.Fatal("expected truncated stream error")
	}
}
