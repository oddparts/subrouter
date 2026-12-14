package googlemodel

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

type geminiResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text             string `json:"text"`
				Thought          bool   `json:"thought"`
				ThoughtSignature string `json:"thoughtSignature"`
				FunctionCall     *struct {
					ID   string          `json:"id"`
					Name string          `json:"name"`
					Args json.RawMessage `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	Usage struct {
		Prompt   int `json:"promptTokenCount"`
		Output   int `json:"candidatesTokenCount"`
		Total    int `json:"totalTokenCount"`
		Cached   int `json:"cachedContentTokenCount"`
		Thoughts int `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
}

// MessagesReply converts one-candidate Gemini responses to Anthropic Messages JSON or SSE.
func MessagesReply(w http.ResponseWriter, model string, stream bool, next func() ([]byte, error)) error {
	if next == nil {
		return errors.New("nil Gemini response reader")
	}
	responseID := "msg_" + rand.Text()
	if stream {
		return msgsStreamReply(w, responseID, model, next)
	}
	w.Header().Set("Content-Type", "application/json")
	raw, err := next()
	if err != nil {
		return err
	}
	if len(raw) > msgsMaxJSON {
		return errors.New("Gemini response exceeds size limit")
	}
	var r geminiResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("decode Gemini response: %w", err)
	}
	if len(r.Candidates) == 0 {
		return errors.New("Gemini response ended without a candidate")
	}
	c := r.Candidates[0]
	content := make([]any, 0, len(c.Content.Parts))
	hasTools := false
	callIndex := 0
	for _, p := range c.Content.Parts {
		if p.Text != "" && p.Thought {
			content = append(content, map[string]any{"type": "thinking", "thinking": p.Text, "signature": p.ThoughtSignature})
		}
		if p.Text != "" && !p.Thought {
			content = append(content, map[string]any{"type": "text", "text": p.Text})
		}
		if p.FunctionCall != nil {
			hasTools = true
			var input any = map[string]any{}
			if len(p.FunctionCall.Args) > 0 {
				if err := json.Unmarshal(p.FunctionCall.Args, &input); err != nil {
					return fmt.Errorf("decode function arguments: %w", err)
				}
			}
			id := msgsEncodeCallID(p.FunctionCall.ID, p.ThoughtSignature, p.FunctionCall.Name, responseID+"_"+strconv.Itoa(callIndex))
			callIndex++
			content = append(content, map[string]any{"type": "tool_use", "id": id, "name": p.FunctionCall.Name, "input": input})
		}
	}
	stop := msgsStopReason(c.FinishReason, hasTools)
	if stop == "" {
		return errors.New("Gemini response has no final finish reason")
	}
	msg := map[string]any{"id": responseID, "type": "message", "role": "assistant", "model": model, "content": content, "stop_reason": stop, "stop_sequence": nil, "usage": msgsUsage(r.Usage.Prompt, r.Usage.Cached, r.Usage.Output, r.Usage.Thoughts)}
	return json.NewEncoder(w).Encode(msg)
}

func msgsStreamReply(w http.ResponseWriter, responseID, model string, next func() ([]byte, error)) error {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	blockIndex := 0
	activeKey := ""
	activeIndex := -1
	activeSignature := ""
	var usage map[string]int
	var finalReason string
	seen := false
	started := false
	toolCount := 0
	for {
		chunk, err := next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if len(chunk) == 0 {
			continue
		}
		if len(chunk) > msgsMaxJSON {
			return errors.New("Gemini response chunk exceeds size limit")
		}
		var r geminiResponse
		if err := json.Unmarshal(chunk, &r); err != nil {
			return fmt.Errorf("decode Gemini response chunk: %w", err)
		}
		if r.Usage.Total > 0 || r.Usage.Prompt > 0 || r.Usage.Output > 0 || r.Usage.Thoughts > 0 {
			usage = msgsUsage(r.Usage.Prompt, r.Usage.Cached, r.Usage.Output, r.Usage.Thoughts)
		}
		if len(r.Candidates) == 0 {
			continue
		}
		seen = true
		c := r.Candidates[0]
		if !started {
			start := map[string]any{"type": "message_start", "message": map[string]any{"id": responseID, "type": "message", "role": "assistant", "model": model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": msgsUsage(r.Usage.Prompt, r.Usage.Cached, 0, 0)}}
			if err := msgsSSE(w, "message_start", start); err != nil {
				return err
			}
			started = true
		}

		for _, p := range c.Content.Parts {
			kind, key := "", ""
			if p.FunctionCall != nil {
				kind = "tool_use"
				key = "tool_" + strconv.Itoa(toolCount)
			} else if p.Text != "" && p.Thought {
				kind, key = "thinking", "thinking"
			} else if p.Text != "" {
				kind, key = "text", "text"
			}
			if kind != "" && key != activeKey {
				if activeIndex >= 0 {
					if err := msgsSSE(w, "content_block_stop", map[string]any{"type": "content_block_stop", "index": activeIndex}); err != nil {
						return err
					}
				}
				activeIndex = blockIndex
				blockIndex++
				activeKey = key
				activeSignature = p.ThoughtSignature
				block := map[string]any{}
				switch kind {
				case "text":
					block = map[string]any{"type": "text", "text": ""}
				case "thinking":
					block = map[string]any{"type": "thinking", "thinking": "", "signature": p.ThoughtSignature}
				case "tool_use":
					id := msgsEncodeCallID(p.FunctionCall.ID, p.ThoughtSignature, p.FunctionCall.Name, responseID+"_"+strconv.Itoa(toolCount))
					toolCount++
					block = map[string]any{"type": "tool_use", "id": id, "name": p.FunctionCall.Name, "input": map[string]any{}}
				}
				if err := msgsSSE(w, "content_block_start", map[string]any{"type": "content_block_start", "index": activeIndex, "content_block": block}); err != nil {
					return err
				}
			}
			if kind == "thinking" {
				if err := msgsSSE(w, "content_block_delta", map[string]any{"type": "content_block_delta", "index": activeIndex, "delta": map[string]any{"type": "thinking_delta", "thinking": p.Text}}); err != nil {
					return err
				}
				if p.ThoughtSignature != "" && p.ThoughtSignature != activeSignature {
					activeSignature = p.ThoughtSignature
					if err := msgsSSE(w, "content_block_delta", map[string]any{"type": "content_block_delta", "index": activeIndex, "delta": map[string]any{"type": "signature_delta", "signature": p.ThoughtSignature}}); err != nil {
						return err
					}
				}
			}
			if kind == "text" {
				if err := msgsSSE(w, "content_block_delta", map[string]any{"type": "content_block_delta", "index": activeIndex, "delta": map[string]any{"type": "text_delta", "text": p.Text}}); err != nil {
					return err
				}
			}
			if p.FunctionCall != nil {
				args := p.FunctionCall.Args
				if len(args) == 0 {
					args = []byte("{}")
				}
				if err := msgsSSE(w, "content_block_delta", map[string]any{"type": "content_block_delta", "index": activeIndex, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(args)}}); err != nil {
					return err
				}
			}
		}
		if c.FinishReason != "" {
			finalReason = c.FinishReason
		}
	}
	if !seen {
		return errors.New("Gemini stream ended without a candidate")
	}
	if finalReason == "" {
		return errors.New("Gemini stream ended without a final finish reason")
	}
	if activeIndex >= 0 {
		if err := msgsSSE(w, "content_block_stop", map[string]any{"type": "content_block_stop", "index": activeIndex}); err != nil {
			return err
		}
	}
	stop := msgsStopReason(finalReason, toolCount > 0)
	if stop == "" {
		return errors.New("invalid Gemini finish reason")
	}
	if usage == nil {
		usage = map[string]int{"output_tokens": 0}
	}
	if err := msgsSSE(w, "message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": usage}); err != nil {
		return err
	}
	if err := msgsSSE(w, "message_stop", map[string]any{"type": "message_stop"}); err != nil {
		return err
	}
	return nil
}

func msgsUsage(input, cached, output, thoughts int) map[string]int {
	input = max(0, input)
	cached = min(input, max(0, cached))
	output = max(0, output)
	thoughts = max(0, thoughts)
	uncached := input - cached
	return map[string]int{"input_tokens": uncached, "cache_read_input_tokens": cached, "cache_creation_input_tokens": 0, "output_tokens": output + thoughts}
}
func msgsStopReason(reason string, hasTools bool) string {
	switch strings.ToUpper(reason) {
	case "STOP":
		if hasTools {
			return "tool_use"
		}
		return "end_turn"
	case "MAX_TOKENS":
		return "max_tokens"
	case "SAFETY", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII":
		return "refusal"

	}
	return ""
}
func msgsSSE(w http.ResponseWriter, event string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
	if err == nil {
		msgsFlush(w)
	}
	return err
}
func msgsFlush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
