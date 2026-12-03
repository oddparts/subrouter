package proxy

import (
	"context"
	"errors"
	"net/http"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
)

// ReadUsageSnapshot displays saved observations for the current credentials
// without starting the account controller.
func ReadUsageSnapshot(ctx context.Context, store accounts.CodexStore, claudeStore agentclaude.Store, sources []OAuthAccountSource) ([]AccountUsageStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	before, err := readAccountDiskGeneration(store.StoreDir())
	if err != nil {
		return nil, err
	}
	loaded, err := loadAccountRefAccounts(store, claudeStore, sources)
	if err != nil {
		return nil, err
	}
	after, err := readAccountDiskGeneration(store.StoreDir())
	if err != nil {
		return nil, err
	}
	if before != after {
		return nil, errors.New("account snapshot changed while reading saved usage")
	}
	ref := &AccountRef{accounts: loaded, store: store, claudeStore: claudeStore, diskGeneration: after}
	ref.restoreUsageStatusSnapshot()
	if rows, ok := ref.UsageStatusSnapshot(); ok {
		return rows, nil
	}
	return ref.pendingUsageStatuses(), nil
}

// RefreshUsageSnapshot shares the serving collector's budget. Local clients
// lack daemon upstream overrides, so only known endpoints can be probed.
func RefreshUsageSnapshot(ctx context.Context, store accounts.CodexStore, claudeStore agentclaude.Store, client *http.Client, sources []OAuthAccountSource) ([]AccountUsageStatus, error) {
	ref, err := OpenAccountRefWithSources(ctx, store, claudeStore, client, sources)
	if err != nil {
		return nil, err
	}
	rows := ref.UsageStatusesFresh(context.WithValue(ctx, unknownAPIKeyUpstreamsKey{}, true))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return rows, nil
}

type unknownAPIKeyUpstreamsKey struct{}
