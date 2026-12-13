package googlemodel

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const msgsMaxJSON = 8 << 20

type msgsRequest struct {
	System        json.RawMessage `json:"system"`
	Messages      []msgsMessage   `json:"messages"`
	Temperature   *float64        `json:"temperature"`
	TopP          *float64        `json:"top_p"`
	TopK          *int            `json:"top_k"`
	MaxTokens     *int            `json:"max_tokens"`
	StopSequences []string        `json:"stop_sequences"`
	Tools         []msgsTool      `json:"tools"`
	ToolChoice    json.RawMessage `json:"tool_choice"`
	ThinkingLevel string          `json:"thinking_level"`
	Thinking      *struct {
		Type   string `json:"type"`
		Budget *int   `json:"budget_tokens"`
		Level  string `json:"level"`
	} `json:"thinking"`
}

type msgsMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}
type msgsTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"input_schema"`
}

// MessagesRequest converts Anthropic Messages input into Gemini generateContent JSON.
func MessagesRequest(raw []byte) ([]byte, error) {
	if len(raw) > msgsMaxJSON {
		return nil, errors.New("messages request exceeds size limit")
	}
	var in msgsRequest
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("decode messages request: %w", err)
	}
	if len(in.Messages) == 0 {
		return nil, errors.New("messages request has no messages")
	}
	out := map[string]any{"contents": []any{}}
	contents := make([]any, 0, len(in.Messages))
	callNames := make(map[string]string)
	for _, m := range in.Messages {
		role := "user"
		if m.Role == "assistant" {
			role = "model"
		} else if m.Role != "user" {
			return nil, fmt.Errorf("unsupported message role %q", m.Role)
		}
		parts, err := msgsParts(m.Content, callNames)
		if err != nil {
			return nil, err
		}
		contents = append(contents, map[string]any{"role": role, "parts": parts})
	}
	out["contents"] = contents
	if in.System != nil {
		parts, err := msgsParts(in.System, nil)
		if err != nil {
			return nil, fmt.Errorf("system: %w", err)
		}
		out["systemInstruction"] = map[string]any{"parts": parts}
	}
	cfg := map[string]any{}
	if in.Temperature != nil {
		cfg["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		cfg["topP"] = *in.TopP
	}
	if in.TopK != nil {
		cfg["topK"] = *in.TopK
	}
	if in.MaxTokens != nil {
		cfg["maxOutputTokens"] = *in.MaxTokens
	}
	if len(in.StopSequences) > 0 {
		cfg["stopSequences"] = in.StopSequences
	}
	if in.Thinking != nil {
		tc := map[string]any{}
		if in.Thinking.Budget != nil {
			tc["thinkingBudget"] = *in.Thinking.Budget
		}
		if level := msgsThinkingLevel(in.Thinking.Level); level != "" {
			tc["thinkingLevel"] = level
		}
		if in.Thinking.Type == "enabled" {
			tc["includeThoughts"] = true
		}
		if in.Thinking.Type == "disabled" {
			tc["thinkingBudget"] = 0
		}
		if len(tc) > 0 {
			cfg["thinkingConfig"] = tc
		}
	}
	if level := msgsThinkingLevel(in.ThinkingLevel); level != "" {
		tc, _ := cfg["thinkingConfig"].(map[string]any)
		if tc == nil {
			tc = map[string]any{}
			cfg["thinkingConfig"] = tc
		}
		tc["thinkingLevel"] = level
	}
	if len(cfg) > 0 {
		out["generationConfig"] = cfg
	}
	if len(in.Tools) > 0 {
		decls := make([]any, 0, len(in.Tools))
		for _, tool := range in.Tools {
			if tool.Name == "" {
				return nil, errors.New("tool has no name")
			}
			var schema any = map[string]any{"type": "object"}
			if len(tool.Schema) > 0 {
				if err := json.Unmarshal(tool.Schema, &schema); err != nil {
					return nil, fmt.Errorf("tool %s schema: %w", tool.Name, err)
				}
			}
			decls = append(decls, map[string]any{"name": tool.Name, "description": tool.Description, "parameters": schema})
		}
		out["tools"] = []any{map[string]any{"functionDeclarations": decls}}
	}
	if len(in.ToolChoice) > 0 {
		var choice map[string]any
		if err := json.Unmarshal(in.ToolChoice, &choice); err == nil {
			mode := "AUTO"
			switch choice["type"] {
			case "any":
				mode = "ANY"
			case "none":
				mode = "NONE"
			case "tool":
				mode = "ANY"
			}
			fc := map[string]any{"mode": mode}
			if name, ok := choice["name"].(string); ok && name != "" {
				fc["allowedFunctionNames"] = []string{name}
			}
			out["toolConfig"] = map[string]any{"functionCallingConfig": fc}
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func msgsThinkingLevel(level string) string {
	switch strings.ToLower(level) {
	case "minimal":
		return "MINIMAL"
	case "low":
		return "LOW"
	case "medium":
		return "MEDIUM"
	case "high":
		return "HIGH"
	default:
		return ""
	}
}

func msgsParts(raw json.RawMessage, callNames map[string]string) ([]any, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []any{map[string]any{"text": s}}, nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, errors.New("content must be a string or block array")
	}
	parts := make([]any, 0, len(blocks))
	for _, block := range blocks {
		var b struct {
			Type      string `json:"type"`
			Text      string `json:"text"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
			Source    struct {
				Type      string `json:"type"`
				MediaType string `json:"media_type"`
				Data      string `json:"data"`
				URL       string `json:"url"`
			} `json:"source"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			ToolUseID string          `json:"tool_use_id"`
			Content   json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(block, &b); err != nil {
			return nil, err
		}
		switch b.Type {
		case "text":
			parts = append(parts, map[string]any{"text": b.Text})
		case "thinking":
			if b.Thinking != "" && b.Signature != "" {
				parts = append(parts, map[string]any{"text": b.Thinking, "thought": true, "thoughtSignature": b.Signature})
			}
		case "image":
			if b.Source.Type != "base64" {
				return nil, errors.New("only base64 images are supported")
			}
			parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": b.Source.MediaType, "data": b.Source.Data}})
		case "tool_use":
			var args any = map[string]any{}
			if len(b.Input) > 0 {
				if err := json.Unmarshal(b.Input, &args); err != nil {
					return nil, fmt.Errorf("tool input: %w", err)
				}
			}
			id, sig, _ := msgsDecodeCallID(b.ID)
			if callNames != nil {
				callNames[b.ID] = b.Name
			}
			fc := map[string]any{"name": b.Name, "args": args}
			part := map[string]any{"functionCall": fc}
			if id != "" {
				fc["id"] = id
			}
			if sig != "" {
				part["thoughtSignature"] = sig
			}
			parts = append(parts, part)
		case "tool_result":
			response := map[string]any{}
			if len(b.Content) > 0 {
				var decoded any
				if json.Unmarshal(b.Content, &decoded) == nil {
					if object, ok := decoded.(map[string]any); ok {
						response = object
					} else {
						response["content"] = decoded
					}
				} else {
					response["content"] = string(b.Content)
				}
			}
			id, _, name := msgsDecodeCallID(b.ToolUseID)
			if name == "" && callNames != nil {
				name = callNames[b.ToolUseID]
			}
			if name == "" {
				return nil, errors.New("tool result id has no matching function name")
			}
			fr := map[string]any{"name": name, "response": response}
			if id != "" {
				fr["id"] = id
			}
			parts = append(parts, map[string]any{"functionResponse": fr})
		default:
			return nil, fmt.Errorf("unsupported content block %q", b.Type)
		}
	}
	return parts, nil
}

type msgsCallIdentity struct {
	ID        string `json:"i"`
	Signature string `json:"s"`
	Name      string `json:"n"`
	Nonce     string `json:"u"`
}

func msgsEncodeCallID(id, signature, name, nonce string) string {
	b, _ := json.Marshal(msgsCallIdentity{ID: id, Signature: signature, Name: name, Nonce: nonce})
	return "gm_" + base64.RawURLEncoding.EncodeToString(b)
}
func msgsDecodeCallID(value string) (string, string, string) {
	if !strings.HasPrefix(value, "gm_") {
		return value, "", ""
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(value, "gm_"))
	if err != nil {
		return value, "", ""
	}
	var v msgsCallIdentity
	if json.Unmarshal(b, &v) != nil || (v.Signature == "" && v.Name == "") {
		return value, "", ""
	}
	return v.ID, v.Signature, v.Name
}
