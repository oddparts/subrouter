package main

import (
	"oddparts.dev/subrouter/internal/accounts"
	"os"
	"path/filepath"
	"testing"
)

func TestObservationLocalSnapshotRejectsRemovedAccount(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	body := `{"version":1,"disk_generation":"obsolete-generation","rows":[{"credential_key":"removed-grant","status":{"id":"removed-user","provider":"codex","auth_mode":"oauth","email":"removed@example.test","quota_usage_known":true,"windows":[{"Name":"weekly","UsedPercent":99}]}}]}`
	if err := os.WriteFile(filepath.Join(dir, ".usage-status-snapshot.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	runner := srRunner{store: accounts.CodexStore{Dir: filepath.Join(dir, "accounts")}}
	rows, err := runner.fetchUsageRowsSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.provider == accounts.ProviderCodex {
			t.Fatal("offline status resurrected removed credential's snapshot despite obsolete generation and no stored accounts")
		}
	}
}
