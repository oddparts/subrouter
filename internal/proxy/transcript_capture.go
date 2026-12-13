package proxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
)

// Workers can write the same session file during a rollout.
var transcriptProcessToken = func() string {
	var token [4]byte
	_, _ = rand.Read(token[:])
	return hex.EncodeToString(token[:])
}()

var transcriptRequestCounter atomic.Uint64

// nextTranscriptRequestID names one client request (or one websocket
// connection) so its metadata, request body and response can be joined.
func nextTranscriptRequestID() string {
	return fmt.Sprintf("req-%s-%d", transcriptProcessToken, transcriptRequestCounter.Add(1))
}

type transcriptRequestIDKey struct{}

func withTranscriptRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, transcriptRequestIDKey{}, requestID)
}

func transcriptRequestIDFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(transcriptRequestIDKey{}).(string)
	return id
}

// transcriptClientName records the caller-declared client label.
func transcriptClientName(r *http.Request) string {
	if r == nil {
		return ""
	}
	return NormalizeClientName(r.Header.Get(ClientNameHeader))
}

func addTranscriptClient(metadata map[string]any, clientName, userEmail string) {
	if clientName != "" {
		metadata["client_name"] = clientName
	}
	if hash := userEmailHash(userEmail); hash != "" {
		metadata["user_hash"] = hash
	}
}

func (s Server) handleTranscriptStats(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int64{"dropped_events": s.Transcripts.DroppedEvents()})
}
