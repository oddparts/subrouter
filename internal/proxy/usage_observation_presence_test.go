package proxy

import (
	"encoding/json"
	"testing"

	"oddparts.dev/subrouter/internal/agents/claude"
)

func TestClaudeUsageWindowsKeepsMissingQuotaUnknown(t *testing.T) {
	var usage claude.UsageResponse
	if err := json.Unmarshal([]byte(`{"five_hour":{"utilization":0},"seven_day_sonnet":null}`), &usage); err != nil {
		t.Fatal(err)
	}
	windows := claudeUsageWindows(&usage)
	if len(windows) != 2 || windows[0].Name != "5h" || windows[0].UsedPercent != 0 || windows[1].Name != "sonnet-weekly" || windows[1].UsedPercent != 0 {
		t.Fatalf("usage windows = %+v, want measured zero and explicit null only", windows)
	}
}
