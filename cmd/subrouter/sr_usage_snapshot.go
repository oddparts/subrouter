package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
	agentkimi "oddparts.dev/subrouter/internal/agents/kimi"
	"oddparts.dev/subrouter/internal/agents/qwensubscription"
	"oddparts.dev/subrouter/internal/proxy"
	"oddparts.dev/subrouter/selectacct"
	"oddparts.dev/subrouter/session"
)

func (r srRunner) usageSources() []proxy.OAuthAccountSource {
	kimi := r.kimi
	if kimi == nil {
		kimi = agentkimi.ServingStore()
	}
	return []proxy.OAuthAccountSource{kimi, r.grokStore(), qwensubscription.Store{}}
}

// Offline views share the controller's credential/generation-fenced decoder.
// Provider stores only list local credentials here; none is refreshed.
func (r srRunner) fetchUsageRowsSnapshot(ctx context.Context) ([]srUsageRow, error) {
	statuses, err := proxy.ReadUsageSnapshot(ctx, r.store, agentclaude.DefaultStoreForReadOnlyInspection(), r.usageSources())
	if err != nil {
		return nil, err
	}
	return r.localUsageRows(statuses)
}

// Explicit local refresh uses the serving collector and its shared attempt
// budget. The CLI does not know daemon upstream overrides for API keys.
func (r srRunner) fetchUsageRowsRefresh(ctx context.Context) ([]srUsageRow, error) {
	statuses, err := proxy.RefreshUsageSnapshot(ctx, r.store, agentclaude.DefaultStore(), r.client, r.usageSources())
	if err != nil {
		return nil, err
	}
	rows, err := r.localUsageRows(statuses)
	if err != nil {
		return nil, err
	}
	enrichClaudeRowsWithWebBalancesForStatus(withSRObservationRefresh(ctx, true), rows)
	return rows, nil
}

func (r srRunner) localUsageRows(statuses []proxy.AccountUsageStatus) ([]srUsageRow, error) {
	body, err := json.Marshal(statuses)
	if err != nil {
		return nil, err
	}
	var wire []remoteServerUsageStatus
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, err
	}
	rows := usageRowsFromServerUsageStatuses(wire)
	admins, err := r.store.ListAdminKeys()
	if err != nil {
		return nil, err
	}
	for i := range rows {
		row := &rows[i]
		if row.authMode != accounts.AuthModeAPIKey {
			continue
		}
		stored, found, err := r.store.FindStored(row.email)
		if err != nil || !found {
			continue
		}
		row.apiKeyHint = "no admin key, run 'subrouter add-admin-key' to enable spend display"
		if len(admins) > 0 {
			row.apiKeyHint = "no admin key linked"
		}
		if admin, ok, err := r.store.PickAdminKeyFor(stored); err == nil && ok {
			row.apiKeyHint = fmt.Sprintf("no cached usage, run 'subrouter usage' (admin: %s)", admin.Label)
			if cached, ok, err := r.store.ReadUsageCacheStale(admin.Label, stored.ProjectID); err == nil && ok {
				row.apiKeySpend = &cached
				row.apiKeyHint = ""
			}
		}
	}
	// A separate CLI cannot infer a daemon's custom session-store path.
	if path := strings.TrimSpace(os.Getenv("SUBROUTER_SESSIONS")); path != "" {
		if sessions, err := session.NewStore(path); err == nil {
			pool := make([]accounts.Account, 0, len(rows))
			for _, row := range rows {
				pool = append(pool, accounts.Account{ID: row.email, Provider: usageProvider(row)})
			}
			counts := proxy.SchedulerSessionCounts(sessions, pool...)
			for i := range rows {
				row := &rows[i]
				row.assignedSessions = counts[selectacct.ScoreKey(usageProvider(*row), row.email)]
				row.sessionsKnown = true
				if row.provider == accounts.ProviderKimi || row.provider == accounts.ProviderQwenOAuth || row.provider == accounts.ProviderGrok {
					row.active = row.assignedSessions > 0
				}
			}
		}
	}
	rankUsageRows(rows)
	return rows, nil
}
