package googlemodel

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResponsesRequestConvertsInstructionsToolsAndCallSignature(t *testing.T) {
	raw := []byte(`{"instructions":"be concise","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"function_call","call_id":"call-1.gsig.c2ln","name":"weather","arguments":"{\"city\":\"Oslo\"}"}],"tools":[{"type":"function","name":"weather","parameters":{"type":"object"}}],"reasoning":{"effort":"medium"}}`)
	got, err := ResponsesRequest(raw)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(got, &body); err != nil {
		t.Fatal(err)
	}
	if body["systemInstruction"] == nil || body["tools"] == nil || body["generationConfig"] == nil {
		t.Fatal("missing converted fields")
	}
	contents := body["contents"].([]any)
	parts := contents[1].(map[string]any)["parts"].([]any)
	part := parts[0].(map[string]any)
	if part["thoughtSignature"] != "sig" {
		t.Fatal("signature lost")
	}
}

func TestResponsesRequestHandlesCodexHistoryAndGemini3Config(t *testing.T) {
	raw := []byte(`{"model":"gemini-3-pro","instructions":"system","max_output_tokens":700,"input":[{"type":"message","role":"developer","content":"developer rule"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"earlier answer"}]},{"type":"reasoning","summary":[{"type":"summary_text","text":"private thought"}]},{"type":"function_call","call_id":"call-9","name":"lookup","arguments":"{\"q\":\"x\"}"}],"tools":[{"type":"function","name":"lookup"},{"type":"function","name":"other"}],"reasoning":{"effort":"high"}}`)
	got, err := ResponsesRequest(raw)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(got, &body); err != nil {
		t.Fatal(err)
	}
	system := body["systemInstruction"].(map[string]any)["parts"].([]any)
	if len(system) != 2 {
		t.Fatal("developer content not merged")
	}
	contents := body["contents"].([]any)
	if len(contents) != 2 {
		t.Fatal("reasoning item was not skipped")
	}
	assistant := contents[0].(map[string]any)
	if assistant["role"] != "model" || assistant["parts"].([]any)[0].(map[string]any)["text"] != "earlier answer" {
		t.Fatal("assistant output_text not converted")
	}
	call := contents[1].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionCall"].(map[string]any)
	if _, ok := call["args"].(map[string]any); !ok {
		t.Fatal("function arguments remained a string")
	}
	tools := body["tools"].([]any)
	if len(tools) != 1 || len(tools[0].(map[string]any)["functionDeclarations"].([]any)) != 2 {
		t.Fatal("tools were not consolidated")
	}
	config := body["generationConfig"].(map[string]any)
	thinking := config["thinkingConfig"].(map[string]any)
	if thinking["thinkingLevel"] != "HIGH" || thinking["thinkingBudget"] != nil || config["maxOutputTokens"] != float64(700) {
		t.Fatal("unexpected Gemini 3 config")
	}
}

func TestResponsesRequestRejectsUnsupportedCodexTools(t *testing.T) {
	if _, err := ResponsesRequest([]byte(`{"input":"hi","tool_choice":{"type":"web_search_preview"},"tools":[{"type":"web_search_preview"}]}`)); err == nil || !strings.Contains(err.Error(), "not supported by Gemini") {
		t.Fatalf("unsupported tool was not rejected clearly: %v", err)
	}
}

func TestResponsesReplyProducesOutputAndUsage(t *testing.T) {
	chunks := [][]byte{[]byte(`{"candidates":[{"content":{"parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3}}`)}
	i := 0
	next := func() ([]byte, error) {
		if i == len(chunks) {
			return nil, io.EOF
		}
		v := chunks[i]
		i++
		return v, nil
	}
	rr := httptest.NewRecorder()
	if err := ResponsesReply(rr, "gemini-test", false, next); err != nil {
		t.Fatal(err)
	}
	var got respResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.OutputText != "hello" || got.Usage["total_tokens"] != float64(3) {
		t.Fatal("unexpected response")
	}
}

func TestResponsesReplyCreatesCallIDWhenGeminiOmitsIt(t *testing.T) {
	called := false
	rr := httptest.NewRecorder()
	err := ResponsesReply(rr, "gemini-test", false, func() ([]byte, error) {
		if called {
			return nil, io.EOF
		}
		called = true
		return []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"q":"x"}}}]},"finishReason":"STOP"}]}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var got respResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Output) != 1 || !strings.HasPrefix(got.Output[0].CallID, "call_") {
		t.Fatal("missing generated call ID")
	}
}

func TestResponsesReplyRejectsUnfinishedEOF(t *testing.T) {
	rr := httptest.NewRecorder()
	called := false
	err := ResponsesReply(rr, "gemini-test", false, func() ([]byte, error) {
		if called {
			return nil, io.EOF
		}
		called = true
		return []byte(`{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`), nil
	})
	if err == nil {
		t.Fatal("unfinished response succeeded")
	}
	if strings.Contains(rr.Body.String(), "partial") {
		t.Fatal("wrote truncated success")
	}
}

func TestResponsesReplySSEEvents(t *testing.T) {
	rr := httptest.NewRecorder()
	step := 0
	err := ResponsesReply(rr, "gemini-test", true, func() ([]byte, error) {
		step++
		if step == 1 {
			return []byte(`{"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`), nil
		}
		if !strings.Contains(rr.Body.String(), "response.output_text.delta") {
			t.Error("text event was not emitted before upstream EOF")
		}
		if step == 2 {
			return []byte(`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`), nil
		}
		return nil, io.EOF
	})
	if err != nil {
		t.Fatal(err)
	}
	if rr.Header().Get("Content-Type") != "text/event-stream" || !strings.Contains(rr.Body.String(), "response.completed") {
		t.Fatal("invalid event stream")
	}
}
