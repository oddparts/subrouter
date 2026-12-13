package transcript

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"sort"
	"strings"
	"unicode/utf8"
)

type Usage struct {
	Requests          int64 `json:"requests"`
	InputTokens       int64 `json:"input_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	ReasoningTokens   int64 `json:"reasoning_tokens"`
	TotalTokens       int64 `json:"total_tokens"`
	PayloadBytes      int64 `json:"payload_bytes"`
}

type RawEvent struct {
	Timestamp  string         `json:"timestamp"`
	Type       string         `json:"type"`
	Payload    map[string]any `json:"payload"`
	BodyText   string         `json:"body_text,omitempty"`
	BodyBase64 string         `json:"body_base64,omitempty"`
}

func ReadRawSession(dir, agentType, sessionID string) ([]RawEvent, error) {
	path := SessionPath(dir, agentType, sessionID)
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var events []RawEvent
	chunks := bodyChunkAccumulator{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for scanner.Scan() {
		var event Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return nil, err
		}
		raw := RawEvent{
			Timestamp: event.Timestamp,
			Type:      event.Type,
			Payload:   clonePayload(event.Payload),
		}
		delete(raw.Payload, "body_base64")
		if body, ok := chunks.bodyFromEvent(event); ok {
			if utf8.Valid(body) {
				raw.BodyText = string(body)
			} else {
				raw.BodyBase64 = base64.StdEncoding.EncodeToString(body)
			}
		}
		events = append(events, raw)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

func extractUsage(body []byte) []Usage {
	var usages []Usage
	for _, payload := range jsonPayloads(body) {
		usage, ok := usageFromPayload(payload)
		if ok {
			usages = append(usages, usage)
		}
	}
	return usages
}

type bodyChunkAccumulator struct {
	streams map[string]*bodyChunkStream
}

type bodyChunkStream struct {
	chunks map[int][]byte
	order  []int
}

func (a *bodyChunkAccumulator) bodyFromEvent(event Event) ([]byte, bool) {
	if encoded, ok := stringValue(event.Payload["body_base64"]); ok {
		body, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, false
		}
		if isBodyChunk(event) {
			a.addChunk(event, body)
			return nil, false
		}
		return body, true
	}
	if isBodyChunkedSummary(event) {
		streamID, ok := stringValue(event.Payload["stream_id"])
		if !ok {
			return nil, false
		}
		return a.take(streamID)
	}
	return nil, false
}

func (a *bodyChunkAccumulator) addChunk(event Event, body []byte) {
	streamID, ok := stringValue(event.Payload["stream_id"])
	if !ok {
		return
	}
	if a.streams == nil {
		a.streams = map[string]*bodyChunkStream{}
	}
	stream := a.streams[streamID]
	if stream == nil {
		stream = &bodyChunkStream{chunks: map[int][]byte{}}
		a.streams[streamID] = stream
	}
	index := len(stream.order)
	if value, ok := numericValue(event.Payload["chunk_index"]); ok {
		index = int(value)
	}
	if _, exists := stream.chunks[index]; !exists {
		stream.order = append(stream.order, index)
	}
	stream.chunks[index] = append([]byte(nil), body...)
}

func (a *bodyChunkAccumulator) take(streamID string) ([]byte, bool) {
	if a.streams == nil {
		return nil, false
	}
	stream := a.streams[streamID]
	if stream == nil {
		return nil, false
	}
	delete(a.streams, streamID)
	sort.Ints(stream.order)
	var body bytes.Buffer
	for _, index := range stream.order {
		body.Write(stream.chunks[index])
	}
	return body.Bytes(), true
}

func isBodyChunk(event Event) bool {
	return boolField(event.Payload, "body_chunk") || strings.HasSuffix(event.Type, "_chunk")
}

func isBodyChunkedSummary(event Event) bool {
	return boolField(event.Payload, "body_chunked")
}

func boolField(values map[string]any, key string) bool {
	value, _ := values[key].(bool)
	return value
}

func jsonPayloads(body []byte) []map[string]any {
	var payload map[string]any
	if json.Unmarshal(body, &payload) == nil {
		return []map[string]any{payload}
	}

	var payloads []map[string]any
	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		line = strings.TrimPrefix(line, "data:")
		line = strings.TrimSpace(line)
		if line == "" || line == "[DONE]" {
			continue
		}
		var item map[string]any
		if json.Unmarshal([]byte(line), &item) == nil {
			payloads = append(payloads, item)
		}
	}
	return payloads
}

func usageFromPayload(payload map[string]any) (Usage, bool) {
	container := payload
	if response, ok := mapValue(payload["response"]); ok {
		container = response
	}

	usageMap, ok := mapValue(container["usage"])
	if !ok {
		return Usage{}, false
	}
	usage := Usage{
		InputTokens:  numberField(usageMap, "input_tokens", "prompt_tokens"),
		OutputTokens: numberField(usageMap, "output_tokens", "completion_tokens"),
		TotalTokens:  numberField(usageMap, "total_tokens"),
	}
	if details, ok := mapValue(usageMap["input_tokens_details"]); ok {
		usage.CachedInputTokens = numberField(details, "cached_tokens")
	}
	if details, ok := mapValue(usageMap["output_tokens_details"]); ok {
		usage.ReasoningTokens = numberField(details, "reasoning_tokens")
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	if usage.TotalTokens == 0 && usage.InputTokens == 0 && usage.OutputTokens == 0 {
		return Usage{}, false
	}
	usage.Requests = 1
	return usage, true
}

func (u *Usage) add(other Usage) {
	u.Requests += other.Requests
	u.InputTokens += other.InputTokens
	u.CachedInputTokens += other.CachedInputTokens
	u.OutputTokens += other.OutputTokens
	u.ReasoningTokens += other.ReasoningTokens
	u.TotalTokens += other.TotalTokens
	u.PayloadBytes += other.PayloadBytes
}

func numberField(values map[string]any, names ...string) int64 {
	for _, name := range names {
		if value, ok := numericValue(values[name]); ok {
			return value
		}
	}
	return 0
}

func mapValue(value any) (map[string]any, bool) {
	out, ok := value.(map[string]any)
	return out, ok
}

func clonePayload(payload map[string]any) map[string]any {
	out := make(map[string]any, len(payload))
	for key, value := range payload {
		out[key] = value
	}
	return out
}
