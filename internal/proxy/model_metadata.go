package proxy

import (
	"context"
	"net/http"
	"strings"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

type modelMetadataIntentKey struct{}

// Model discovery authenticates a metadata read. It does not need an inference
// quota sweep or inference capacity to decide whether a credential may list.
func modelMetadataRequest(r *http.Request) bool {
	if r == nil || r.URL == nil || r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	path := r.URL.Path
	if _, ok := providerForPath(path); ok {
		path = strings.TrimPrefix(path, "/"+firstPathSegment(path))
	}
	path = strings.TrimSuffix(path, "/")
	switch path {
	case "/models", "/v1/models", "/backend-api/models", "/backend-api/codex/models":
		return true
	}
	return false
}

func withModelMetadataIntent(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), modelMetadataIntentKey{}, modelMetadataRequest(r)))
}

func modelMetadataIntent(ctx context.Context) bool {
	metadata, _ := ctx.Value(modelMetadataIntentKey{}).(bool)
	return metadata
}

func (s Server) modelMetadataScheduler(items []accounts.Account) selectacct.Scheduler {
	snapshot := s.Scheduler
	if s.SchedulerRef != nil {
		snapshot = s.SchedulerRef.Get()
	}
	scores := make([]selectacct.Score, 0, len(items))
	for _, account := range items {
		provider := schedulerAccountProvider(account.Provider)
		unavailable := snapshot.ScoreFor(provider, account.ID).CredentialUnavailable
		if s.AccountRef != nil {
			_, dead := s.AccountRef.terminalCredFailure(account)
			unavailable = unavailable || dead
		}
		if _, revoked := claudeCredentialRevokedSince(s.claudeCosts, account); revoked {
			unavailable = true
		}
		headroom := 1.0
		if unavailable {
			headroom = 0
		}
		scores = append(scores, selectacct.Score{Provider: provider, AccountID: account.ID, Headroom: headroom, ShortHeadroom: headroom, WeeklyHeadroom: headroom, CredentialUnavailable: unavailable})
	}
	return selectacct.NewScheduler(scores)
}
