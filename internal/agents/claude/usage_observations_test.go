package claude

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestUsageWindowsPreservesAbsentNullAndMeasuredZero(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, body string
		want       []accounts.UsageWindow
	}{
		{name: "absent", body: `{}`},
		{name: "explicit null", body: `{"five_hour":null,"seven_day":null}`, want: []accounts.UsageWindow{{Name: "5h", LimitWindowSeconds: 18000}, {Name: "7d", LimitWindowSeconds: 604800}}},
		{name: "zero", body: `{"seven_day":{"utilization":0,"resets_at":"2030-01-02T00:00:00Z"}}`, want: []accounts.UsageWindow{{Name: "7d", LimitWindowSeconds: 604800, ResetAt: now.Add(24 * time.Hour), ResetAfterSeconds: 86400}}},
		{name: "missing utilization", body: `{"seven_day":{}}`},
		{name: "invalid utilization", body: `{"five_hour":{"utilization":-1},"seven_day":{"utilization":101}}`},
		{name: "model only", body: `{"seven_day_opus":{"utilization":20}}`, want: []accounts.UsageWindow{{Name: "opus-weekly", UsedPercent: 20, LimitWindowSeconds: 604800, Feature: OpusFeature}}},
		{name: "null model", body: `{"seven_day_sonnet":null}`, want: []accounts.UsageWindow{{Name: "sonnet-weekly", LimitWindowSeconds: 604800, Feature: SonnetFeature}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usage UsageResponse
			if err := json.Unmarshal([]byte(tc.body), &usage); err != nil {
				t.Fatal(err)
			}
			if got := UsageWindows(&usage, now); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("windows=%+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestUsageWindowsDoesNotTreatManualMissingFieldsAsObservedZero(t *testing.T) {
	if got := UsageWindows(&UsageResponse{}, time.Now()); len(got) != 0 {
		t.Fatalf("invented windows: %+v", got)
	}
}
