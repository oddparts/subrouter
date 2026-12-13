package proxy

import (
	"net/http"
	"net/url"
	"strings"

	"oddparts.dev/subrouter/internal/transcript"
)

func (s Server) handleTranscriptList(w http.ResponseWriter, _ *http.Request) {
	summaries, err := transcript.ListSummaries(s.transcriptDir())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, summaries)
}

func (s Server) handleTranscriptDetail(w http.ResponseWriter, r *http.Request) {
	agentType, sessionID, raw, ok := parseTranscriptPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}

	if raw {
		events, err := transcript.ReadRawSession(s.transcriptDir(), agentType, sessionID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{
			"agent_type": agentType,
			"session_id": sessionID,
			"events":     events,
		})
		return
	}

	events, err := transcript.ReadSanitizedSession(s.transcriptDir(), agentType, sessionID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]any{
		"agent_type": agentType,
		"session_id": sessionID,
		"events":     events,
	})
}

func parseTranscriptPath(path string) (string, string, bool, bool) {
	agentType, rest, ok := strings.Cut(strings.TrimPrefix(path, "/_subrouter/transcripts/"), "/")
	if !ok || agentType == "" || rest == "" {
		return "", "", false, false
	}
	raw := false
	if before, ok := strings.CutSuffix(rest, "/raw"); ok {
		rest = before
		raw = true
	}
	agentType, err := url.PathUnescape(agentType)
	if err != nil {
		return "", "", false, false
	}
	sessionID, err := url.PathUnescape(rest)
	if err != nil || sessionID == "" {
		return "", "", false, false
	}
	return agentType, sessionID, raw, true
}

// transcriptDir returns the transcript directory after flushing buffered
// events, so the transcript endpoints read everything recorded
// before the request.
func (s Server) transcriptDir() string {
	if s.Transcripts == nil {
		return ""
	}
	_ = s.Transcripts.Flush()
	return s.Transcripts.Dir()
}
