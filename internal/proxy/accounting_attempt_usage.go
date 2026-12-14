package proxy

import (
	"bytes"
	"encoding/json"
	"strings"

	"oddparts.dev/subrouter/internal/accounting"
)

type accountingUsageEvidence struct {
	responseID        string
	tokens            accounting.Usage
	claudeInput       *int64
	model             string
	terminal, failed  bool
	finishReason      bool
	openRouter        bool
	openRouterCredits string
}

func accountingTokenCount(count *int64) *int64 {
	if !reportedTokenCount(count) || *count > 1e9 {
		return nil
	}
	return count
}

func (e *accountingUsageEvidence) observeUsage(eventType string, w *tokenUsageWire) {
	if w == nil {
		return
	}
	switch {
	case eventType == "message_start", eventType == "message_delta", eventType == "message", w.anthropic(), w.CacheCreation != nil:
		e.observeClaude(eventType, w)
	case w.PromptTokenCount != nil || w.CandidatesTokenCount != nil || w.ThoughtsTokenCount != nil || w.CachedContentTokenCount != nil:
		e.tokens = accounting.Usage{
			Input:     accountingTokenCount(w.PromptTokenCount),
			Cached:    accountingTokenCount(w.CachedContentTokenCount),
			Reasoning: accountingTokenCount(w.ThoughtsTokenCount),
		}
		if candidates := accountingTokenCount(w.CandidatesTokenCount); candidates != nil {
			total := *candidates + int64Value(e.tokens.Reasoning)
			e.tokens.Output = &total
		}
	case w.PromptTokens != nil || w.CompletionTokens != nil:
		e.observeOpenAI(w.PromptTokens, w.CompletionTokens, w.PromptTokensDetails)
		if w.CompletionTokensDetails != nil {
			e.tokens.Reasoning = accountingTokenCount(w.CompletionTokensDetails.ReasoningTokens)
		}
	case w.any():
		e.observeOpenAI(w.InputTokens, w.OutputTokens, w.InputTokensDetails)
		if w.OutputTokensDetails != nil {
			e.tokens.Reasoning = accountingTokenCount(w.OutputTokensDetails.ReasoningTokens)
		}
	}
}

func (e *accountingUsageEvidence) observeOpenAI(input, output *int64, details *tokenUsageInputDetails) {
	e.tokens = accounting.Usage{Input: accountingTokenCount(input), Output: accountingTokenCount(output)}
	if details != nil {
		e.tokens.Cached = accountingTokenCount(details.CachedTokens)
		e.tokens.CacheWrite = accountingTokenCount(details.CacheWriteTokens)
	}
}

func (e *accountingUsageEvidence) observeClaude(eventType string, w *tokenUsageWire) {
	update := func(count *int64, dst **int64) {
		if count != nil || eventType != "message_delta" {
			*dst = accountingTokenCount(count)
		}
	}
	update(w.InputTokens, &e.claudeInput)
	update(w.CacheReadInputTokens, &e.tokens.Cached)
	previousWrite := e.tokens.CacheWrite
	update(w.CacheCreationInputTokens, &e.tokens.CacheWrite)
	if w.CacheCreation != nil {
		update(w.CacheCreation.FiveMinutes, &e.tokens.CacheWrite5m)
		update(w.CacheCreation.OneHour, &e.tokens.CacheWrite1h)
		if w.CacheCreationInputTokens == nil && e.tokens.CacheWrite5m != nil && e.tokens.CacheWrite1h != nil {
			total := *e.tokens.CacheWrite5m + *e.tokens.CacheWrite1h
			e.tokens.CacheWrite = &total
		}
	} else if eventType != "message_delta" || w.CacheCreationInputTokens != nil &&
		(previousWrite == nil || int64Value(e.tokens.CacheWrite) != *previousWrite) {
		e.tokens.CacheWrite5m, e.tokens.CacheWrite1h = nil, nil
	}
	if eventType != "message_start" {
		update(w.OutputTokens, &e.tokens.Output)
	}
	if e.claudeInput != nil {
		total := *e.claudeInput + int64Value(e.tokens.Cached) + int64Value(e.tokens.CacheWrite)
		e.tokens.Input = &total
	}
}

func (e *accountingUsageEvidence) usage() *accounting.Usage {
	if e.tokens == (accounting.Usage{}) {
		return nil
	}
	return &e.tokens
}

func accountingMayEnd(payload []byte) bool {
	return bytes.Contains(payload, []byte(`"error"`)) ||
		bytes.Contains(payload, []byte(`"response.completed"`)) || bytes.Contains(payload, []byte(`"response.done"`)) ||
		bytes.Contains(payload, []byte(`"response.failed"`)) || bytes.Contains(payload, []byte(`"response.incomplete"`))
}

func accountingUsageSuffix(suffix []byte, eventType string, google bool) bool {
	// Skip usage objects nested inside tool output when the real field is absent.
	switch {
	case google:
		return json.Valid(append([]byte(`{"usageMetadata":0`), suffix...)) ||
			json.Valid(append([]byte(`{"response":{"usageMetadata":0`), suffix...))
	case strings.HasPrefix(eventType, "response."), eventType == "message_start":
		return json.Valid(append([]byte(`{"response":{"usage":0`), suffix...))
	default:
		return json.Valid(append([]byte(`{"usage":0`), suffix...))
	}
}

func (e *accountingUsageEvidence) observeEnd(eventType, stop string) {
	switch eventType {
	case "error", "response.failed", "response.incomplete":
		e.terminal, e.failed = true, true
	case "response.completed", "response.done":
		e.terminal = true
		e.failed = e.failed || stop == "failed" || strings.HasPrefix(stop, "incomplete")
	case "", "chat.completion.chunk":
		// Gemini and Chat Completions report their end on a candidate or choice.
		e.finishReason = e.finishReason || stop != ""
		e.failed = e.failed || stop == "failed" || strings.HasPrefix(stop, "incomplete")
	}
}
