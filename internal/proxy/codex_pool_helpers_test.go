package proxy

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
	"oddparts.dev/subrouter/session"
)

func codexPoolTestServer(t *testing.T, poolURL *url.URL, accountCount int) Server {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	pool := make([]accounts.Account, 0, accountCount)
	for index := range accountCount {
		pool = append(pool, accounts.Account{
			ID:       fmt.Sprintf("codex-account-%d", index),
			AuthMode: accounts.AuthModeOAuth,
			Token:    fmt.Sprintf("oauth-token-%d", index),
		})
	}
	server := Server{
		CodexUpstream:         poolURL,
		Accounts:              pool,
		Sessions:              store,
		Scheduler:             selectacct.NewScheduler(nil),
		MaxBodyBytes:          1 << 20,
		Logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
		CodexOverloadFailover: withoutCapacityRetry(),
	}
	return server
}

func withoutCapacityRetry() *CodexOverloadFailoverConfig {
	return &CodexOverloadFailoverConfig{RetryBudget: time.Nanosecond}
}

func writeCodexOverloaded(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")
	_, _ = io.WriteString(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_is_overloaded\",\"message\":\"capacity\"}}}\n\n")
}

func writeCodexCompleted(w http.ResponseWriter, region string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")
	_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"served-from-"+region+"\"}]}]}}\n\n")
}

func postCodexResponses(t *testing.T, proxyURL, sessionID string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, proxyURL+"/responses",
		strings.NewReader(`{"model":"gpt-6-astra","session_id":"`+sessionID+`","input":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(CodexCapacityRetryableHeader, "1")
	req.Header.Set(AgentRetryPolicyHeader, "bounded")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}
