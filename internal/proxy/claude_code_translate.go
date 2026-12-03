package proxy

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// The Messages request is kept as generic JSON so fields this file does not know survive untouched.
type ccRequest = map[string]any

const claudeCodeReasoningSignature = "rsn:"

func ccBlocks(content any) []map[string]any {
	switch c := content.(type) {
	case string:
		return []map[string]any{{"type": "text", "text": c}}
	case []map[string]any:
		return c
	case []any:
		out := make([]map[string]any, 0, len(c))
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func ccSystemText(system any) string {
	if s, ok := system.(string); ok {
		return s
	}
	parts := []string{}
	for _, b := range ccBlocks(system) {
		if t := stringField(b, "text"); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

func ccMessages(req ccRequest) []map[string]any {
	list, _ := req["messages"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func ccTools(req ccRequest) []map[string]any {
	list, _ := req["tools"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// ccEachBlock visits every content block, including those nested in tool results, and lets edit replace it.
func ccEachBlock(req ccRequest, edit func(map[string]any) map[string]any) {
	var walk func(content any) any
	walk = func(content any) any {
		list, ok := content.([]any)
		if !ok {
			return content
		}
		out := make([]any, 0, len(list))
		for _, item := range list {
			b, ok := item.(map[string]any)
			if !ok {
				out = append(out, item)
				continue
			}
			if b["type"] == "tool_result" {
				b["content"] = walk(b["content"])
			}
			if replaced := edit(b); replaced != nil {
				out = append(out, replaced)
			}
		}
		return out
	}
	for _, m := range ccMessages(req) {
		m["content"] = walk(m["content"])
	}
}

// ccResolveDeferredTools does what Anthropic does server-side: a deferred tool is offered only once a tool_reference names it.
func ccResolveDeferredTools(req ccRequest) {
	referenced := map[string]bool{}
	ccEachBlock(req, func(b map[string]any) map[string]any {
		if b["type"] == "tool_reference" {
			referenced[stringField(b, "tool_name")] = true
			return map[string]any{"type": "text", "text": "Tool " + stringField(b, "tool_name") + " is now available."}
		}
		return b
	})
	var kept []any
	for _, t := range ccTools(req) {
		name := stringField(t, "name")
		if name == "DeferredToolPlaceholder" {
			continue
		}
		if deferred, _ := t["defer_loading"].(bool); deferred && !referenced[name] {
			continue
		}
		delete(t, "defer_loading")
		kept = append(kept, t)
	}
	if len(kept) == 0 {
		delete(req, "tools")
		delete(req, "tool_choice")
		return
	}
	req["tools"] = kept
}

// ccKeepThinking drops thinking blocks the target cannot verify. keep may also rewrite the block it keeps.
func ccKeepThinking(req ccRequest, keep func(map[string]any) bool) {
	for _, m := range ccMessages(req) {
		list, ok := m["content"].([]any)
		if !ok {
			continue
		}
		out := list[:0:0]
		for _, item := range list {
			if b, ok := item.(map[string]any); ok && (b["type"] == "thinking" || b["type"] == "redacted_thinking") && !keep(b) {
				continue
			}
			out = append(out, item)
		}
		// The Messages API refuses an empty assistant turn, which a turn of only foreign thinking would become.
		if len(out) == 0 && len(list) > 0 {
			out = append(out, map[string]any{"type": "text", "text": "(reasoning omitted)"})
		}
		m["content"] = out
	}
}

// ccForeignThinking reports whether a Claude request carries thinking that another provider produced.
func ccForeignThinking(req ccRequest) bool {
	found := false
	for _, m := range ccMessages(req) {
		for _, b := range ccBlocks(m["content"]) {
			if b["type"] == "thinking" {
				sig := stringField(b, "signature")
				found = found || sig == "" || ccTaggedSignature(sig)
			}
		}
	}
	return found
}

func ccTaggedSignature(sig string) bool {
	return strings.HasPrefix(sig, claudeCodeModelPrefix) || strings.HasPrefix(sig, claudeCodeReasoningSignature)
}

func ccHasServerWebSearch(req ccRequest) bool {
	for _, t := range ccTools(req) {
		if strings.HasPrefix(stringField(t, "type"), "web_search") {
			return true
		}
	}
	return false
}

func ccEffortFor(want string, supported []string) string {
	if len(supported) == 0 {
		if want == "max" {
			return "xhigh"
		}
		return want
	}
	for _, level := range supported {
		if level == want {
			return want
		}
		if want == "max" && level == "xhigh" {
			return "xhigh"
		}
	}
	// An unsupported explicit setting must be rejected, not silently lowered.
	return want
}

func ccEffort(req ccRequest) string {
	if cfg, ok := req["output_config"].(map[string]any); ok {
		return stringField(cfg, "effort")
	}
	return ""
}

func ccThinkingOff(req ccRequest) bool {
	t, ok := req["thinking"].(map[string]any)
	return ok && t["type"] == "disabled"
}

func ccDataURL(source map[string]any) string {
	return "data:" + stringField(source, "media_type") + ";base64," + stringField(source, "data")
}

func ccDocumentText(b map[string]any) (string, bool) {
	source, _ := b["source"].(map[string]any)
	switch stringField(source, "type") {
	case "text":
		return stringField(source, "data"), true
	case "content":
		parts := []string{}
		for _, x := range ccBlocks(source["content"]) {
			parts = append(parts, stringField(x, "text"))
		}
		return strings.Join(parts, "\n"), true
	}
	return "", false
}

// ccParts converts Messages content to OpenAI content parts; textType and the other names differ between the two OpenAI APIs.
func ccParts(content any, responses bool) []map[string]any {
	textType, imageType, fileType := "text", "image_url", "file"
	if responses {
		textType, imageType, fileType = "input_text", "input_image", "input_file"
	}
	var parts []map[string]any
	for _, b := range ccBlocks(content) {
		source, _ := b["source"].(map[string]any)
		switch b["type"] {
		case "text":
			parts = append(parts, map[string]any{"type": textType, "text": stringField(b, "text")})
		case "image":
			url := stringField(source, "url")
			if stringField(source, "type") == "base64" {
				url = ccDataURL(source)
			}
			if url == "" {
				continue
			}
			if responses {
				parts = append(parts, map[string]any{"type": imageType, "image_url": url})
			} else {
				parts = append(parts, map[string]any{"type": imageType, "image_url": map[string]any{"url": url}})
			}
		case "document":
			if text, ok := ccDocumentText(b); ok {
				parts = append(parts, map[string]any{"type": textType, "text": text})
				continue
			}
			if stringField(source, "type") != "base64" {
				continue
			}
			name := stringField(b, "title")
			if name == "" {
				name = "document.pdf"
			}
			if responses {
				parts = append(parts, map[string]any{"type": fileType, "filename": name, "file_data": ccDataURL(source)})
			} else {
				parts = append(parts, map[string]any{"type": fileType, "file": map[string]any{"filename": name, "file_data": ccDataURL(source)}})
			}
		}
	}
	return parts
}

// ccToolOutput is a tool result as one string when it is all text, else as content parts.
func ccToolOutput(b map[string]any, responses bool) any {
	parts := ccParts(b["content"], responses)
	texts := []string{}
	for _, p := range parts {
		if p["type"] != "text" && p["type"] != "input_text" {
			return parts
		}
		texts = append(texts, stringField(p, "text"))
	}
	text := strings.Join(texts, "\n")
	if text == "" {
		text = "(empty)"
	}
	if isErr, _ := b["is_error"].(bool); isErr {
		text = "Error: " + text
	}
	return text
}

func ccToolChoice(req ccRequest, responses bool) any {
	choice, _ := req["tool_choice"].(map[string]any)
	switch stringField(choice, "type") {
	case "any":
		return "required"
	case "none":
		return "none"
	case "tool":
		if responses {
			return map[string]any{"type": "function", "name": stringField(choice, "name")}
		}
		return map[string]any{"type": "function", "function": map[string]any{"name": stringField(choice, "name")}}
	}
	return "auto"
}

func ccToChat(req ccRequest, model string, facts claudeCodeFacts) map[string]any {
	var msgs []any
	if sys := ccSystemText(req["system"]); sys != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": sys})
	}
	for _, m := range ccMessages(req) {
		role := stringField(m, "role")
		switch role {
		case "system":
			msgs = append(msgs, map[string]any{"role": "system", "content": ccSystemText(m["content"])})
		case "user":
			var rest []any
			for _, b := range ccBlocks(m["content"]) {
				if b["type"] == "tool_result" {
					msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": stringField(b, "tool_use_id"), "content": ccToolOutput(b, false)})
					continue
				}
				rest = append(rest, b)
			}
			if parts := ccParts(rest, false); len(parts) > 0 {
				msgs = append(msgs, map[string]any{"role": "user", "content": parts})
			}
		default:
			text, calls := []string{}, []any{}
			for _, b := range ccBlocks(m["content"]) {
				switch b["type"] {
				case "text":
					text = append(text, stringField(b, "text"))
				case "tool_use":
					args, _ := json.Marshal(b["input"])
					calls = append(calls, map[string]any{"id": stringField(b, "id"), "type": "function", "function": map[string]any{"name": stringField(b, "name"), "arguments": string(args)}})
				}
			}
			if len(text) == 0 && len(calls) == 0 {
				continue
			}
			msg := map[string]any{"role": "assistant", "content": nil}
			if joined := strings.Join(text, ""); joined != "" {
				msg["content"] = joined
			}
			if len(calls) > 0 {
				msg["tool_calls"] = calls
			}
			msgs = append(msgs, msg)
		}
	}
	out := map[string]any{"model": model, "messages": msgs, "stream": true, "stream_options": map[string]any{"include_usage": true}}
	if v, ok := req["max_tokens"]; ok {
		out["max_tokens"] = v
	}
	for _, key := range []string{"temperature", "top_p"} {
		if v, ok := req[key]; ok {
			out[key] = v
		}
	}
	if stops, ok := req["stop_sequences"].([]any); ok && len(stops) > 0 {
		out["stop"] = stops
	}
	var tools []any
	for _, t := range ccTools(req) {
		if schema, ok := t["input_schema"]; ok {
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": stringField(t, "name"), "description": stringField(t, "description"), "parameters": schema}})
		}
	}
	if len(tools) > 0 {
		out["tools"] = tools
		out["tool_choice"] = ccToolChoice(req, false)
	}
	if effort := ccEffort(req); effort != "" {
		out["reasoning_effort"] = ccEffortFor(effort, facts.Efforts)
	}
	if !facts.NoThinkingParam || claudeCodeExplicitThinking(req) {
		_, thinking := req["thinking"].(map[string]any)
		out["enable_thinking"] = thinking && !ccThinkingOff(req) || !thinking && facts.Thinking
	}
	return out
}

func ccToResponses(req ccRequest, model string, facts claudeCodeFacts, cacheKey string) map[string]any {
	var input []any
	for _, m := range ccMessages(req) {
		switch stringField(m, "role") {
		case "system":
			input = append(input, map[string]any{"role": "developer", "content": ccParts(m["content"], true)})
		case "user":
			var rest []any
			for _, b := range ccBlocks(m["content"]) {
				if b["type"] == "tool_result" {
					input = append(input, map[string]any{"type": "function_call_output", "call_id": stringField(b, "tool_use_id"), "output": ccToolOutput(b, true)})
					continue
				}
				rest = append(rest, b)
			}
			if parts := ccParts(rest, true); len(parts) > 0 {
				input = append(input, map[string]any{"role": "user", "content": parts})
			}
		default:
			for _, b := range ccBlocks(m["content"]) {
				switch b["type"] {
				case "thinking":
					if item, ok := ccDecodeReasoning(stringField(b, "signature")); ok {
						input = append(input, item)
					}
				case "text":
					if t := stringField(b, "text"); t != "" {
						input = append(input, map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": t}}})
					}
				case "tool_use":
					args, _ := json.Marshal(b["input"])
					input = append(input, map[string]any{"type": "function_call", "call_id": stringField(b, "id"), "name": stringField(b, "name"), "arguments": string(args)})
				}
			}
		}
	}
	instructions := ccSystemText(req["system"])
	if instructions == "" {
		instructions = "You are a helpful assistant."
	}
	effort := ccEffort(req)
	if effort == "" {
		effort = "medium"
	}
	if ccThinkingOff(req) {
		effort = "none"
	}
	out := map[string]any{
		"model": model, "instructions": instructions, "input": input, "stream": true, "store": false,
		"reasoning": map[string]any{"effort": ccEffortFor(effort, facts.Efforts), "summary": "auto"},
		"include":   []any{"reasoning.encrypted_content"},
	}
	if v, ok := req["max_tokens"]; ok {
		out["max_output_tokens"] = v
	}
	if cacheKey != "" {
		out["prompt_cache_key"] = cacheKey
	}
	var tools []any
	for _, t := range ccTools(req) {
		if schema, ok := t["input_schema"]; ok {
			tools = append(tools, map[string]any{"type": "function", "name": stringField(t, "name"), "description": stringField(t, "description"), "parameters": schema, "strict": false})
		}
	}
	if len(tools) > 0 {
		out["tools"] = tools
		out["tool_choice"] = ccToolChoice(req, true)
		out["parallel_tool_calls"] = true
	}
	return out
}

// Encrypted reasoning rides in the thinking block's signature so the next turn can hand it back to the Responses API.
func ccEncodeReasoning(item map[string]any) string {
	keep := map[string]any{"type": "reasoning", "id": item["id"], "summary": item["summary"], "encrypted_content": item["encrypted_content"]}
	if keep["summary"] == nil {
		keep["summary"] = []any{}
	}
	raw, _ := json.Marshal(keep)
	return claudeCodeReasoningSignature + base64.StdEncoding.EncodeToString(raw)
}

func ccDecodeReasoning(sig string) (map[string]any, bool) {
	rest, ok := strings.CutPrefix(sig, claudeCodeReasoningSignature)
	if !ok {
		return nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(rest)
	if err != nil {
		return nil, false
	}
	var item map[string]any
	return item, json.Unmarshal(raw, &item) == nil
}

// ccEstimateTokens is a rough count for the window check: text at four characters a token, media at a flat rate.
func ccEstimateTokens(req ccRequest) int {
	tools, _ := json.Marshal(req["tools"])
	chars, media := len(ccSystemText(req["system"]))+len(tools), 0
	var walk func(any)
	walk = func(content any) {
		for _, b := range ccBlocks(content) {
			switch b["type"] {
			case "text":
				chars += len(stringField(b, "text"))
			case "thinking":
				chars += len(stringField(b, "thinking"))
			case "tool_use":
				raw, _ := json.Marshal(b["input"])
				chars += len(raw)
			case "tool_result":
				walk(b["content"])
			case "image":
				media += 1600
			case "document":
				source, _ := b["source"].(map[string]any)
				media += len(stringField(source, "data")) / 8
			}
		}
	}
	for _, m := range ccMessages(req) {
		walk(m["content"])
	}
	return chars/4 + media
}
