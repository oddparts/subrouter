package proxy

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
)

type ccStreamOutcome uint8

const (
	ccStreamPending ccStreamOutcome = iota
	ccStreamCompleted
	ccStreamFailed
	ccStreamInterrupted
)

// ccEmitter writes a Messages response, either as server-sent events or, for stream:false callers, as one JSON body.
type ccEmitter struct {
	w            http.ResponseWriter
	stream       bool
	started      bool
	model        string
	index        int
	open         string
	content      []map[string]any
	usage        map[string]any
	stop         string
	failed       map[string]any
	outcome      ccStreamOutcome
	writeErr     error
	overflow     string
	reasoningTag string
	contentBytes int
}

func newCCEmitter(w http.ResponseWriter, model string, stream bool) *ccEmitter {
	return &ccEmitter{w: w, stream: stream, model: model, index: -1, usage: map[string]any{"input_tokens": 0, "output_tokens": 0, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}}
}

// begin sends the stream's headers and message_start on the first output, so a failure before it is an HTTP error.
func (e *ccEmitter) begin() {
	if !e.stream || e.started || e.writeErr != nil {
		return
	}
	e.started = true
	e.w.Header().Set("Content-Type", "text/event-stream")
	e.w.Header().Set("Cache-Control", "no-cache")
	e.w.WriteHeader(http.StatusOK)
	e.send("message_start", map[string]any{"message": map[string]any{"id": ccMessageID(), "type": "message", "role": "assistant", "model": e.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0}}})
}

func ccMessageID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "msg_" + hex.EncodeToString(b)
}

func (e *ccEmitter) send(event string, data map[string]any) {
	if e.writeErr != nil {
		return
	}
	data["type"] = event
	raw, _ := json.Marshal(data)
	frame := "event: " + event + "\ndata: " + string(raw) + "\n\n"
	n, err := io.WriteString(e.w, frame)
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = http.NewResponseController(e.w).Flush()
		if errors.Is(err, http.ErrNotSupported) {
			err = nil
		}
	}
	if err != nil {
		e.writeErr = err
		e.outcome = ccStreamInterrupted
		e.failed = map[string]any{"type": "api_error", "message": "client response write failed"}
	}
}

func (e *ccEmitter) closeBlock() {
	if e.open == "" {
		return
	}
	if e.stream {
		e.send("content_block_stop", map[string]any{"index": e.index})
	}
	e.open = ""
}

func (e *ccEmitter) startBlock(kind string, block map[string]any) {
	e.begin()
	e.closeBlock()
	e.index++
	e.open = kind
	copied := map[string]any{}
	for k, v := range block {
		copied[k] = v
	}
	if e.stream {
		e.send("content_block_start", map[string]any{"index": e.index, "content_block": block})
	} else {
		e.content = append(e.content, copied)
	}
}

func (e *ccEmitter) delta(d map[string]any) {
	if e.stream {
		e.send("content_block_delta", map[string]any{"index": e.index, "delta": d})
	}
}

func (e *ccEmitter) setUsage(input, cached, output int) {
	e.usage["input_tokens"] = max(0, input-cached)
	e.usage["cache_read_input_tokens"] = cached
	e.usage["output_tokens"] = output
}

func (e *ccEmitter) text(t string) {
	if e.open != "text" {
		e.startBlock("text", map[string]any{"type": "text", "text": ""})
	}
	e.collectText("text", t)
	e.delta(map[string]any{"type": "text_delta", "text": t})
}

func (e *ccEmitter) thinking(t string) {
	if e.open != "thinking" {
		e.startBlock("thinking", map[string]any{"type": "thinking", "thinking": "", "signature": ""})
	}
	e.collectText("thinking", t)
	e.delta(map[string]any{"type": "thinking_delta", "thinking": t})
}

func (e *ccEmitter) collectText(key, text string) {
	if e.stream || e.failed != nil {
		return
	}
	e.contentBytes += len(text)
	if e.contentBytes > claudeCodeMaxBody {
		e.fail("api_error", "upstream response exceeds the buffer limit")
		return
	}
	e.content[e.index][key] = stringField(e.content[e.index], key) + text
}

func (e *ccEmitter) signature(sig string) {
	if e.open != "thinking" {
		e.startBlock("thinking", map[string]any{"type": "thinking", "thinking": "", "signature": ""})
	}
	e.collectText("signature", sig)
	e.delta(map[string]any{"type": "signature_delta", "signature": sig})
	e.closeBlock()
}

func ccToolArguments(name, args string) (map[string]any, error) {
	if name == "" {
		return nil, errors.New("upstream tool call has no name")
	}
	input := map[string]any{}
	if strings.TrimSpace(args) != "" {
		if err := json.Unmarshal([]byte(args), &input); err != nil || input == nil {
			return nil, errors.New("upstream tool arguments are not a complete JSON object")
		}
	}
	return input, nil
}

func (e *ccEmitter) tool(id, name, args string) {
	if e.failed != nil {
		return
	}
	input, err := ccToolArguments(name, args)
	if err != nil {
		e.fail("api_error", err.Error())
		return
	}
	e.startBlock("tool", map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}})
	if strings.TrimSpace(args) != "" {
		e.delta(map[string]any{"type": "input_json_delta", "partial_json": args})
	}
	if !e.stream {
		e.content[e.index]["input"] = input
	}
	e.closeBlock()
}

func (e *ccEmitter) end(stop string) {
	if e.failed != nil {
		return
	}
	e.begin()
	e.closeBlock()
	if e.writeErr != nil {
		return
	}
	if e.stream {
		e.send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": e.usage})
		e.send("message_stop", map[string]any{})
	}
	if e.writeErr == nil {
		e.stop = stop
		e.outcome = ccStreamCompleted
	}
}

// fail reports an upstream failure without completing an unfinished content block.
func (e *ccEmitter) fail(kind, message string) {
	if e.failed != nil {
		return
	}
	if ccContextOverflow(message) && e.overflow != "" {
		kind, message = "invalid_request_error", e.overflow
	}
	e.failed = map[string]any{"type": kind, "message": message}
	e.outcome = ccStreamFailed
	switch {
	case e.stream && e.started:
		e.send("error", map[string]any{"error": e.failed})
	case e.stream:
		status := 529
		if kind == "invalid_request_error" {
			status = http.StatusBadRequest
		}
		writeCCError(e.w, status, kind, message)
	}
}

func (e *ccEmitter) interrupt(message string) {
	e.fail("api_error", message)
	e.outcome = ccStreamInterrupted
}

// message is the collected response for stream:false callers.
func (e *ccEmitter) message() map[string]any {
	return map[string]any{"id": ccMessageID(), "type": "message", "role": "assistant", "model": e.model, "content": e.content, "stop_reason": e.stop, "stop_sequence": nil, "usage": e.usage}
}

// ccEvents yields the JSON data of each server-sent event.
func ccEvents(body io.Reader, yield func(map[string]any) bool) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), 64<<20)
	var data strings.Builder
	flush := func() (bool, error) {
		raw := strings.TrimSpace(data.String())
		data.Reset()
		if raw == "" {
			return true, nil
		}
		if raw == "[DONE]" {
			return false, nil
		}
		var ev map[string]any
		if json.Unmarshal([]byte(raw), &ev) != nil || ev == nil {
			return false, errors.New("upstream sent malformed stream event")
		}
		return yield(ev), nil
	}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if more, err := flush(); !more || err != nil {
				return err
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "data:"); ok {
			if data.Len()+len(rest) > claudeCodeMaxBody {
				return errors.New("upstream stream event exceeds the buffer limit")
			}
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(rest, " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	_, err := flush()
	return err
}

func ccInt(v any) int {
	switch value := v.(type) {
	case int:
		return value
	case int64:
		if int64(int(value)) == value {
			return int(value)
		}
	case float64:
		return int(value)
	case json.Number:
		number, err := value.Int64()
		if err == nil && int64(int(number)) == number {
			return int(number)
		}
	}
	return 0
}

// ccChatStream converts a chat-completions stream. Tool calls are buffered: parallel calls interleave their argument deltas.
func ccChatStream(body io.Reader, e *ccEmitter) {
	type call struct{ id, name, args string }
	calls := map[int]*call{}
	toolBytes := 0
	stop := ""
	err := ccEvents(body, func(ev map[string]any) bool {
		if e.writeErr != nil {
			return false
		}
		if failure, ok := ev["error"]; ok {
			raw, _ := json.Marshal(failure)
			e.fail("api_error", string(raw))
			return false
		}
		if u, ok := ev["usage"].(map[string]any); ok {
			details, _ := u["prompt_tokens_details"].(map[string]any)
			e.setUsage(ccInt(u["prompt_tokens"]), ccInt(details["cached_tokens"]), ccInt(u["completion_tokens"]))
		}
		choices, _ := ev["choices"].([]any)
		if len(choices) == 0 {
			return true
		}
		choice, _ := choices[0].(map[string]any)
		d, _ := choice["delta"].(map[string]any)
		if t := stringField(d, "reasoning_content"); t != "" {
			e.thinking(t)
		}
		if t := stringField(d, "content"); t != "" {
			e.text(t)
		}
		if e.writeErr != nil {
			return false
		}
		list, _ := d["tool_calls"].([]any)
		for _, item := range list {
			tc, _ := item.(map[string]any)
			k := len(calls)
			if idx, ok := tc["index"].(float64); ok {
				k = int(idx)
			}
			c, ok := calls[k]
			if !ok {
				c = &call{}
				calls[k] = c
			}
			if id := stringField(tc, "id"); id != "" {
				if c.id != "" && c.id != id {
					e.fail("api_error", "upstream changed a tool call identity")
					return false
				}
				c.id = id
			}
			fn, _ := tc["function"].(map[string]any)
			name, args := stringField(fn, "name"), stringField(fn, "arguments")
			toolBytes += len(name) + len(args)
			if toolBytes > claudeCodeMaxBody || len(calls) > 4096 {
				e.fail("api_error", "upstream tool calls exceed the buffer limit")
				return false
			}
			c.name += name
			c.args += args
		}
		switch reason := stringField(choice, "finish_reason"); reason {
		case "stop":
			stop = "end_turn"
		case "tool_calls":
			stop = "tool_use"
		case "length":
			stop = "max_tokens"
		case "":
		default:
			e.fail("api_error", "upstream returned an unsupported finish reason")
			return false
		}
		return e.writeErr == nil
	})
	if e.failed != nil {
		return
	}
	if err != nil {
		e.interrupt("upstream stream ended: " + err.Error())
		return
	}
	if stop == "" {
		e.interrupt("upstream stream ended without a completion marker")
		return
	}
	if len(calls) > 0 && stop != "tool_use" {
		e.interrupt("upstream ended before completing tool output")
		return
	}
	if len(calls) == 0 && stop == "tool_use" {
		e.fail("api_error", "upstream tool completion has no tool calls")
		return
	}
	ids := map[string]bool{}
	for _, c := range calls {
		if strings.TrimSpace(c.id) == "" || ids[c.id] {
			e.fail("api_error", "upstream tool call identity is missing or duplicated")
			return
		}
		ids[c.id] = true
		if _, err := ccToolArguments(c.name, c.args); err != nil {
			e.fail("api_error", err.Error())
			return
		}
	}
	keys := make([]int, 0, len(calls))
	for k := range calls {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		e.tool(calls[k].id, calls[k].name, calls[k].args)
	}
	if len(calls) > 0 {
		stop = "tool_use"
	}
	e.end(stop)
}

func ccResponsesStream(body io.Reader, e *ccEmitter) {
	stop := ""
	var calls []map[string]any
	toolBytes := 0
	err := ccEvents(body, func(ev map[string]any) bool {
		if e.writeErr != nil {
			return false
		}
		switch stringField(ev, "type") {
		case "response.reasoning_summary_text.delta":
			e.thinking(stringField(ev, "delta"))
		case "response.output_text.delta":
			e.text(stringField(ev, "delta"))
		case "response.output_item.done":
			item, _ := ev["item"].(map[string]any)
			switch stringField(item, "type") {
			case "reasoning":
				if stringField(item, "encrypted_content") != "" {
					e.signature(e.reasoningTag + ccEncodeReasoning(item))
				}
			case "function_call":
				args, name := stringField(item, "arguments"), stringField(item, "name")
				id := stringField(item, "call_id")
				toolBytes += len(args) + len(name) + len(id)
				if toolBytes > claudeCodeMaxBody || len(calls) >= 4096 {
					e.fail("api_error", "upstream tool calls exceed the buffer limit")
					return false
				}
				calls = append(calls, map[string]any{"arguments": args, "name": name, "call_id": id})
			}
		case "response.completed", "response.incomplete":
			response, ok := ev["response"].(map[string]any)
			if !ok {
				e.fail("api_error", "upstream completion has no response")
				return false
			}
			if u, ok := response["usage"].(map[string]any); ok {
				details, _ := u["input_tokens_details"].(map[string]any)
				e.setUsage(ccInt(u["input_tokens"]), ccInt(details["cached_tokens"]), ccInt(u["output_tokens"]))
			}
			if ev["type"] == "response.incomplete" {
				details, _ := response["incomplete_details"].(map[string]any)
				if stringField(details, "reason") != "max_output_tokens" {
					e.fail("api_error", "upstream response was incomplete")
					return false
				}
				stop = "max_tokens"
			} else {
				stop = "end_turn"
			}
			return false
		case "response.failed", "error":
			failure := ev["error"]
			if response, ok := ev["response"].(map[string]any); ok && response["error"] != nil {
				failure = response["error"]
			}
			raw, _ := json.Marshal(failure)
			kind := "api_error"
			if ccContextOverflow(string(raw)) {
				kind = "invalid_request_error"
			}
			e.fail(kind, string(raw))
			return false
		}
		return e.writeErr == nil
	})
	if e.failed != nil {
		return
	}
	if err != nil {
		e.interrupt("upstream stream ended: " + err.Error())
		return
	}
	if stop == "" {
		e.interrupt("upstream stream ended without a completion marker")
		return
	}
	if len(calls) > 0 && stop == "max_tokens" {
		e.interrupt("upstream ended before completing tool output")
		return
	}
	ids := map[string]bool{}
	for _, c := range calls {
		id := stringField(c, "call_id")
		if strings.TrimSpace(id) == "" || ids[id] {
			e.fail("api_error", "upstream tool call identity is missing or duplicated")
			return
		}
		ids[id] = true
		if _, err := ccToolArguments(stringField(c, "name"), stringField(c, "arguments")); err != nil {
			e.fail("api_error", err.Error())
			return
		}
	}
	for _, c := range calls {
		e.tool(stringField(c, "call_id"), stringField(c, "name"), stringField(c, "arguments"))
	}
	if len(calls) > 0 {
		stop = "tool_use"
	}
	e.end(stop)
}
