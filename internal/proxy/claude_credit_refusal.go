package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
)

const claudeCodeBetaHeader = "claude-code-20250219"

// claudeIdentityLines are system prompts by which a request identifies
// itself as Claude Code or an Agent SDK app. Anthropic matches the first
// system block exactly: the same line followed by more text does not count.
var claudeIdentityLines = []string{
	"You are Claude Code, Anthropic's official CLI for Claude.",
	"You are Claude Code, Anthropic's official CLI for Claude, running within the Claude Agent SDK.",
	"You are a Claude agent, built on Anthropic's Claude Agent SDK.",
}

// claudeCodeIdentified reports whether req identifies itself as Claude Code
// or an Agent SDK app, by Anthropic's own markers.
func claudeCodeIdentified(req *http.Request) bool {
	if req == nil {
		return false
	}
	for _, value := range req.Header.Values("Anthropic-Beta") {
		for part := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), claudeCodeBetaHeader) {
				return true
			}
		}
	}
	if req.GetBody == nil {
		return false
	}
	body, err := req.GetBody()
	if err != nil {
		return false
	}
	defer body.Close()
	raw, err := io.ReadAll(body)
	if err != nil {
		return false
	}
	return claudeSystemIdentified(raw)
}

func claudeSystemIdentified(body []byte) bool {
	var request struct {
		System json.RawMessage `json:"system"`
	}
	if json.Unmarshal(body, &request) != nil || len(request.System) == 0 {
		return false
	}
	var first string
	var text string
	if json.Unmarshal(request.System, &text) == nil {
		first = text
	} else {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(request.System, &blocks) != nil || len(blocks) == 0 || blocks[0].Type != "text" {
			return false
		}
		first = blocks[0].Text
	}
	return slices.Contains(claudeIdentityLines, strings.TrimSpace(first))
}
