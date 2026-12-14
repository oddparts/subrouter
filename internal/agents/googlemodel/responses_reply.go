package googlemodel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

var respIDSequence atomic.Uint64

type respOutputItem struct {
	ID        string           `json:"id"`
	Type      string           `json:"type"`
	Status    string           `json:"status"`
	Role      string           `json:"role,omitempty"`
	Content   []map[string]any `json:"content,omitempty"`
	CallID    string           `json:"call_id,omitempty"`
	Name      string           `json:"name,omitempty"`
	Arguments string           `json:"arguments,omitempty"`
}

type respResponse struct {
	ID                string           `json:"id"`
	Object            string           `json:"object"`
	Status            string           `json:"status"`
	Model             string           `json:"model"`
	Output            []respOutputItem `json:"output"`
	OutputText        string           `json:"output_text"`
	Usage             map[string]any   `json:"usage,omitempty"`
	Error             any              `json:"error"`
	IncompleteDetails any              `json:"incomplete_details,omitempty"`
}

// ResponsesReply translates Gemini generateContent replies to the Codex Responses shape.
func ResponsesReply(w http.ResponseWriter, model string, stream bool, next func() ([]byte, error)) error {
	if w == nil || next == nil {
		return errors.New("missing Responses reply writer or source")
	}
	w.Header().Set("Content-Type", "application/json")
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
	}
	id := fmt.Sprintf("resp_%x_%x", time.Now().UnixNano(), respIDSequence.Add(1))
	response := respResponse{ID: id, Object: "response", Status: "completed", Model: model, Output: []respOutputItem{}, Error: nil}
	if stream {
		response.Status = "in_progress"
		if err := respWriteEvent(w, "response.created", map[string]any{"type": "response.created", "response": response}); err != nil {
			return err
		}
	}
	var totalBytes int
	var text strings.Builder
	finishSeen := false
	incomplete := ""
	streamTextIndex := -1
	for {
		raw, err := next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if stream {
				_ = respWriteEvent(w, "response.failed", map[string]any{"type": "response.failed", "response": map[string]any{"id": id, "object": "response", "status": "failed", "error": map[string]string{"message": "upstream generation failed"}}})
			}
			return err
		}
		totalBytes += len(raw)
		if totalBytes > respMaxBody {
			return errors.New("Gemini response exceeds size limit")
		}
		var chunk geminiResponse
		if err := json.Unmarshal(raw, &chunk); err != nil {
			return fmt.Errorf("decode Gemini response: %w", err)
		}
		for _, candidate := range chunk.Candidates {
			if candidate.FinishReason != "" {
				finishSeen = true
				if candidate.FinishReason == "SAFETY" || candidate.FinishReason == "RECITATION" {
					incomplete = "content_filter"
				} else if candidate.FinishReason == "MAX_TOKENS" {
					incomplete = "max_output_tokens"
				} else if candidate.FinishReason != "STOP" {
					return errors.New("invalid Gemini finish reason")
				}
			}
			for _, part := range candidate.Content.Parts {
				var item respOutputItem
				if part.FunctionCall != nil {
					c := part.FunctionCall
					args := string(c.Args)
					if args == "" {
						args = "{}"
					}
					callID := c.ID
					if callID == "" {
						callID = fmt.Sprintf("call_%x", respCallIDSequence.Add(1))
					}
					item = respOutputItem{ID: respItemID(len(response.Output)), Type: "function_call", Status: "completed", CallID: respEncodeCallID(callID, part.ThoughtSignature), Name: c.Name, Arguments: args}
				} else if part.Text != "" && part.Thought {
					item = respOutputItem{ID: respItemID(len(response.Output)), Type: "reasoning", Status: "completed", Content: []map[string]any{{"type": "reasoning_text", "text": part.Text}}}
				} else if part.Text != "" {
					text.WriteString(part.Text)
					if stream {
						if streamTextIndex < 0 {
							streamTextIndex = len(response.Output)
							item = respOutputItem{ID: respItemID(streamTextIndex), Type: "message", Status: "in_progress", Role: "assistant", Content: []map[string]any{{"type": "output_text", "text": "", "annotations": []any{}}}}
							response.Output = append(response.Output, item)
							if err := respWriteEvent(w, "response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": streamTextIndex, "item": item}); err != nil {
								return err
							}
							if err := respWriteEvent(w, "response.content_part.added", map[string]any{"type": "response.content_part.added", "item_id": item.ID, "output_index": streamTextIndex, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}}); err != nil {
								return err
							}
						}
						if err := respWriteEvent(w, "response.output_text.delta", map[string]any{"type": "response.output_text.delta", "item_id": response.Output[streamTextIndex].ID, "output_index": streamTextIndex, "content_index": 0, "delta": part.Text}); err != nil {
							return err
						}
						response.OutputText = text.String()
						response.Output[streamTextIndex].Content[0]["text"] = response.OutputText
						continue
					}
					continue
				} else {
					continue
				}
				index := len(response.Output)
				response.Output = append(response.Output, item)
				if stream {
					if err := respWriteEvent(w, "response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": index, "item": item}); err != nil {
						return err
					}
					if item.Type == "function_call" {
						if err := respWriteEvent(w, "response.function_call_arguments.delta", map[string]any{"type": "response.function_call_arguments.delta", "item_id": item.ID, "output_index": index, "delta": item.Arguments}); err != nil {
							return err
						}
						if err := respWriteEvent(w, "response.function_call_arguments.done", map[string]any{"type": "response.function_call_arguments.done", "item_id": item.ID, "output_index": index, "arguments": item.Arguments}); err != nil {
							return err
						}
					}
					if err := respWriteEvent(w, "response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": index, "item": item}); err != nil {
						return err
					}
				}
			}
		}
		if chunk.Usage.Total > 0 {
			response.Usage = map[string]any{
				"input_tokens": chunk.Usage.Prompt, "input_tokens_details": map[string]int{"cached_tokens": chunk.Usage.Cached},
				"output_tokens": chunk.Usage.Output + chunk.Usage.Thoughts, "output_tokens_details": map[string]int{"reasoning_tokens": chunk.Usage.Thoughts},
				"total_tokens": chunk.Usage.Total,
			}
		}
	}
	if !finishSeen {
		if stream {
			_ = respWriteEvent(w, "response.failed", map[string]any{"type": "response.failed", "response": map[string]any{"id": id, "object": "response", "status": "failed", "error": map[string]string{"message": "Gemini response ended before a finish reason"}}})
		}
		return errors.New("Gemini response ended before a finish reason")
	}
	if incomplete != "" {
		response.Status = "incomplete"
		response.IncompleteDetails = map[string]string{"reason": incomplete}
	}
	if text.Len() > 0 {
		response.OutputText = text.String()
		if !stream {
			response.Output = append(response.Output, respOutputItem{ID: respItemID(len(response.Output)), Type: "message", Status: "completed", Role: "assistant", Content: []map[string]any{{"type": "output_text", "text": response.OutputText, "annotations": []any{}}}})
		}
	}
	if stream {
		return respFinishStream(w, response, streamTextIndex)
	}
	return json.NewEncoder(w).Encode(response)
}

func respItemID(n int) string { return fmt.Sprintf("msg_%d", n+1) }
func respWriteEvent(w http.ResponseWriter, name string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b); err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}
func respFinishStream(w http.ResponseWriter, r respResponse, textIndex int) error {
	if textIndex >= 0 {
		item := r.Output[textIndex]
		item.Status = "completed"
		if err := respWriteEvent(w, "response.output_text.done", map[string]any{"type": "response.output_text.done", "item_id": item.ID, "output_index": textIndex, "content_index": 0, "text": r.OutputText}); err != nil {
			return err
		}
		if err := respWriteEvent(w, "response.content_part.done", map[string]any{"type": "response.content_part.done", "item_id": item.ID, "output_index": textIndex, "content_index": 0, "part": item.Content[0]}); err != nil {
			return err
		}
		if err := respWriteEvent(w, "response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": textIndex, "item": item}); err != nil {
			return err
		}
		r.Output[textIndex] = item
	}
	event := "response.completed"
	if r.Status == "incomplete" {
		event = "response.incomplete"
	}
	return respWriteEvent(w, event, map[string]any{"type": event, "response": r})
}
