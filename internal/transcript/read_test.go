package transcript

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTranscriptSummariesKeepUserHashes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "transcripts")
	recorder := NewRecorder(dir)
	usage := []byte(`{"type":"response.completed","response":{"model":"gpt-5.5","usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11}}}`)
	for session, hash := range map[string]string{"session-1:0": "aaaa1111", "session-2:0": "bbbb2222"} {
		recorder.RecordMeta("codex", session, map[string]any{"user_hash": hash, "account": "acct"})
		recorder.RecordPayload("codex", session, "websocket_message", "upstream_to_client", usage, nil)
	}
	if err := recorder.Flush(); err != nil {
		t.Fatal(err)
	}
	summaries, err := ListSummaries(dir)
	if err != nil {
		t.Fatal(err)
	}
	users := map[string]bool{}
	for _, summary := range summaries {
		users[summary.User] = true
	}
	if len(users) != 2 || !users["user:aaaa1111"] || !users["user:bbbb2222"] {
		t.Fatalf("summary users = %v, want both user hashes", users)
	}
}

func TestReadRawSessionDecodesTextBodies(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "transcripts")
	recorder := NewRecorder(dir)
	recorder.RecordPayload("codex", "session-1:0", "http_body", "upstream_to_client", []byte("secret body"), nil)

	if err := recorder.Flush(); err != nil {
		t.Fatal(err)
	}
	events, err := ReadRawSession(dir, "codex", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("len(events) = %d, want 1", len(events))
	}
	if events[0].BodyText != "secret body" {
		t.Fatalf("BodyText = %q", events[0].BodyText)
	}
	if _, ok := events[0].Payload["body_base64"]; ok {
		t.Fatal("body_base64 should move out of payload")
	}
	if strings.TrimSpace(events[0].BodyBase64) != "" {
		t.Fatalf("BodyBase64 = %q", events[0].BodyBase64)
	}
}

func TestChunkedPayloadsReassembleForRawSessionAndSummary(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "transcripts")
	recorder := NewRecorder(dir)
	body := []byte("data: {\"response\":{\"model\":\"gpt-5.5\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\ndata: [DONE]\n")

	recorder.RecordMeta("codex", "session-1:0", map[string]any{
		"user":    "user@example.com",
		"account": "account@example.com",
	})
	recorder.RecordPayloadChunk("codex", "session-1:0", "http_body", "upstream_to_client", "stream-1", 0, 0, body[:40], map[string]any{"status": 200})
	recorder.RecordPayloadChunk("codex", "session-1:0", "http_body", "upstream_to_client", "stream-1", 1, 40, body[40:], map[string]any{"status": 200})
	recorder.RecordPayloadSummary("codex", "session-1:0", "http_body", "upstream_to_client", "stream-1", int64(len(body)), "sha", 2, map[string]any{"status": 200})

	if err := recorder.Flush(); err != nil {
		t.Fatal(err)
	}
	events, err := ReadRawSession(dir, "codex", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := events[len(events)-1].BodyText; got != string(body) {
		t.Fatalf("BodyText = %q, want %q", got, string(body))
	}

	summaries, err := ListSummaries(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].Usage.TotalTokens != 12 || !summaries[0].HasBodies {
		t.Fatalf("Summaries = %+v, want chunked 12-token summary", summaries)
	}

}
