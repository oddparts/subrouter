package googlemodel

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
)

const respMaxBody = 16 << 20

var respCallIDSequence atomic.Uint64

type respInput struct {
	ToolChoice      json.RawMessage `json:"tool_choice"`
	Previous        string          `json:"previous_response_id"`
	Model           string          `json:"model"`
	Input           json.RawMessage `json:"input"`
	Instructions    string          `json:"instructions"`
	Tools           []respTool      `json:"tools"`
	MaxOutputTokens int             `json:"max_output_tokens"`
	Reasoning       struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
}
type respTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}
type respInputItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Text      string          `json:"text"`
	CallID    string          `json:"call_id"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}
type respContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	ImageURL json.RawMessage `json:"image_url"`
	Detail   string          `json:"detail"`
}
type respGeminiRequest struct {
	SystemInstruction *respGeminiContent  `json:"systemInstruction,omitempty"`
	Contents          []respGeminiContent `json:"contents"`
	Tools             []any               `json:"tools,omitempty"`
	GenerationConfig  map[string]any      `json:"generationConfig,omitempty"`
}
type respGeminiContent struct {
	Role  string           `json:"role,omitempty"`
	Parts []map[string]any `json:"parts"`
}

// ResponsesRequest converts a Codex Responses request to Gemini generateContent JSON.
func ResponsesRequest(raw []byte) ([]byte, error) {
	if len(raw) > respMaxBody {
		return nil, errors.New("Responses request exceeds size limit")
	}
	var in respInput
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("decode Responses request: %w", err)
	}
	if in.Previous != "" {
		return nil, errors.New("previous_response_id needs a live WebSocket session")
	}
	if len(in.Input) == 0 {
		return nil, errors.New("Responses request has no input")
	}
	out := respGeminiRequest{}
	if in.Instructions != "" {
		out.SystemInstruction = &respGeminiContent{Parts: []map[string]any{{"text": in.Instructions}}}
	}
	if in.MaxOutputTokens < 0 {
		return nil, errors.New("max_output_tokens must not be negative")
	}
	if in.MaxOutputTokens > 0 {
		out.GenerationConfig = map[string]any{"maxOutputTokens": in.MaxOutputTokens}
	}
	var textInput string
	if err := json.Unmarshal(in.Input, &textInput); err == nil {
		out.Contents = append(out.Contents, respGeminiContent{Role: "user", Parts: []map[string]any{{"text": textInput}}})
	} else {
		var items []respInputItem
		if err := json.Unmarshal(in.Input, &items); err != nil {
			return nil, errors.New("Responses input must be text or an array")
		}
		callNames := make(map[string]string)
		for _, item := range items {
			if item.Type == "function_call" && item.CallID != "" {
				callNames[item.CallID] = item.Name
			}
		}
		for _, item := range items {
			if item.Type == "reasoning" {
				continue
			}
			switch item.Type {
			case "message", "":
				role := item.Role
				if role == "assistant" {
					role = "model"
				}
				if role == "developer" || role == "system" {
					parts, err := respInputParts(item.Content, item.Text)
					if err != nil {
						return nil, err
					}
					if out.SystemInstruction == nil {
						out.SystemInstruction = &respGeminiContent{}
					}
					out.SystemInstruction.Parts = append(out.SystemInstruction.Parts, parts...)
					continue
				}
				if role != "user" && role != "model" {
					return nil, fmt.Errorf("unsupported message role %q", role)
				}
				parts, err := respInputParts(item.Content, item.Text)
				if err != nil {
					return nil, err
				}
				out.Contents = append(out.Contents, respGeminiContent{Role: role, Parts: parts})
			case "function_call":
				if item.Name == "" {
					return nil, errors.New("function call has no name")
				}
				arg, err := respFunctionArguments(item.Arguments)
				if err != nil {
					return nil, err
				}
				id, sig := respDecodeCallID(item.CallID)
				if id == "" {
					id = fmt.Sprintf("call_%x", respCallIDSequence.Add(1))
				}
				p := map[string]any{"functionCall": map[string]any{"name": item.Name, "args": arg}}
				call := p["functionCall"].(map[string]any)
				if id != "" {
					call["id"] = id
				}
				if sig != "" {
					p["thoughtSignature"] = sig
				}
				out.Contents = append(out.Contents, respGeminiContent{Role: "model", Parts: []map[string]any{p}})
			case "function_call_output":
				name := item.Name
				if name == "" {
					name = callNames[item.CallID]
				}
				if name == "" {
					name = "function"
				}
				var result any
				if err := json.Unmarshal(item.Output, &result); err != nil {
					result = string(item.Output)
				}
				p := map[string]any{"functionResponse": map[string]any{"name": name, "response": map[string]any{"result": result}}}
				if item.CallID != "" {
					id, _ := respDecodeCallID(item.CallID)
					p["functionResponse"].(map[string]any)["id"] = id
				}
				out.Contents = append(out.Contents, respGeminiContent{Role: "user", Parts: []map[string]any{p}})
			default:
				return nil, fmt.Errorf("unsupported Responses input item %q", item.Type)
			}
		}
	}
	declarations := make([]any, 0, len(in.Tools))
	for _, tool := range in.Tools {
		// Codex automatically offers server-only tools even for a plain text turn.
		if tool.Type == "namespace" || tool.Type == "web_search" || tool.Type == "web_search_preview" || tool.Type == "custom" {
			if len(in.ToolChoice) == 0 || string(in.ToolChoice) == `"auto"` {
				continue
			}

			return nil, fmt.Errorf("Codex tool %q is not supported by Gemini", tool.Type)
		}
		if tool.Type != "function" {
			return nil, fmt.Errorf("unsupported tool type %q", tool.Type)
		}
		if tool.Name == "" {
			return nil, errors.New("function tool has no name")
		}
		var schema any
		if len(tool.Parameters) > 0 {
			if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
				return nil, errors.New("invalid function parameters")
			}
		}
		decl := map[string]any{"name": tool.Name}
		if tool.Description != "" {
			decl["description"] = tool.Description
		}
		if schema != nil {
			decl["parameters"] = schema
		}
		declarations = append(declarations, decl)
	}
	if len(declarations) > 0 {
		out.Tools = []any{map[string]any{"functionDeclarations": declarations}}
	}
	if in.Reasoning.Effort != "" {
		levels := map[string]string{"low": "LOW", "medium": "MEDIUM", "high": "HIGH", "xhigh": "HIGH"}
		level, ok := levels[in.Reasoning.Effort]
		if !ok {
			return nil, fmt.Errorf("unsupported reasoning effort %q", in.Reasoning.Effort)
		}
		thinking := map[string]any{"includeThoughts": true}
		if !strings.HasPrefix(in.Model, "gemini-2.") {
			thinking["thinkingLevel"] = level
		} else {
			budgets := map[string]int{"low": 1024, "medium": 4096, "high": 8192, "xhigh": 16384}
			thinking["thinkingBudget"] = budgets[in.Reasoning.Effort]
		}
		if out.GenerationConfig == nil {
			out.GenerationConfig = make(map[string]any)
		}
		out.GenerationConfig["thinkingConfig"] = thinking
	}
	return json.Marshal(out)
}

func respInputParts(raw json.RawMessage, fallback string) ([]map[string]any, error) {
	if len(raw) == 0 {
		if fallback != "" {
			return []map[string]any{{"text": fallback}}, nil
		}
		return nil, errors.New("message has no content")
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []map[string]any{{"text": s}}, nil
	}
	var parts []respContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, errors.New("invalid message content")
	}
	result := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "input_text", "text", "output_text":
			result = append(result, map[string]any{"text": p.Text})
		case "input_image":
			var url string
			if len(p.ImageURL) > 0 {
				_ = json.Unmarshal(p.ImageURL, &url)
				if url == "" {
					var o map[string]string
					_ = json.Unmarshal(p.ImageURL, &o)
					url = o["url"]
				}
			}
			if !strings.HasPrefix(url, "data:") {
				return nil, errors.New("only data URL images are supported")
			}
			comma := strings.IndexByte(url, ',')
			if comma < 0 {
				return nil, errors.New("invalid image data URL")
			}
			media := strings.TrimSuffix(strings.TrimPrefix(strings.Split(url[5:comma], ";")[0], "image/"), " ")
			data, err := base64.StdEncoding.DecodeString(url[comma+1:])
			if err != nil {
				return nil, errors.New("invalid image data")
			}
			result = append(result, map[string]any{"inlineData": map[string]any{"mimeType": "image/" + media, "data": base64.StdEncoding.EncodeToString(data)}})
		default:
			return nil, fmt.Errorf("unsupported content part %q", p.Type)
		}
	}
	return result, nil
}

func respFunctionArguments(raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, errors.New("invalid function arguments")
	}
	if text, ok := value.(string); ok {
		if err := json.Unmarshal([]byte(text), &value); err != nil {
			return nil, errors.New("invalid function arguments")
		}
	}
	if _, ok := value.(map[string]any); !ok {
		return nil, errors.New("function arguments must be a JSON object")
	}
	return value, nil
}

func respEncodeCallID(id, sig string) string {
	if sig == "" {
		return id
	}
	return id + ".gsig." + base64.RawURLEncoding.EncodeToString([]byte(sig))
}
func respDecodeCallID(value string) (string, string) {
	i := strings.LastIndex(value, ".gsig.")
	if i < 0 {
		return value, ""
	}
	b, err := base64.RawURLEncoding.DecodeString(value[i+6:])
	if err != nil {
		return value, ""
	}
	return value[:i], string(b)
}
