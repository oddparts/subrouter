package proxy

import (
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestV2CalibrationHoldoutAndDrift(t *testing.T) {
	a := accounts.Account{ID: "calibration-fixture", Provider: accounts.ProviderQwenToken}
	idStore := newV2Identities("")
	id, err := idStore.id(a)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(v2CalibrationAccountsEnv, id)
	dir := t.TempDir()
	store := newV2CalibrationStore(dir)
	store.setIdentities(idStore)

	now := time.Now().UTC()
	maxReset := now.Add(24 * time.Hour)
	row := calibrationTestRow(a, now, maxReset, 5)
	store.observe(a, row, now)
	var check tokenUsage
	for i := range 32 {
		dimension := i % 4
		count := int64(2000 + 1000*((i/4)%3))
		v := [4]int64{}
		v[dimension] = count
		usage := tokenUsage{InputTokens: v[0] + v[1] + v[2], CachedInputTokens: v[1], CacheWriteInputTokens: v[2], OutputTokens: v[3]}
		attempt := store.begin(a, now.Add(10*time.Second))
		attempt.finish("model-fixture", usage, true, now.Add(15*time.Second))
		row.Windows[0].UsedPercent += float64(count) * [4]float64{0.00032, 0.00017, 0.00040, 0.00087}[dimension]
		now = now.Add(time.Minute)
		calibrationTestTimestamp(&row, now)
		store.observe(a, row, now)
		if dimension == 3 {
			check = usage
		}
	}
	debits := store.estimate(a, "model-fixture", check, now)
	if len(debits) != 1 || debits[0].Samples != 32 || debits[0].Confidence == "" || debits[0].RateRevision == "" ||
		debits[0].WindowID != "monthly" || debits[0].Unit != "percentage_point" ||
		math.Abs(debits[0].Amount-float64(check.OutputTokens)*0.00087) > 0.01 {
		t.Fatalf("estimate = %+v", debits)
	}
	restored := newV2CalibrationStore(dir)
	restored.setIdentities(idStore)
	if got := restored.estimate(a, "model-fixture", check, now); len(got) != 0 {
		t.Fatalf("restored rates used without a fresh observation: %+v", got)
	}
	restored.observe(a, row, now)
	if got := restored.estimate(a, "model-fixture", check, now); len(got) != 1 || got[0] != debits[0] {
		t.Fatalf("restored estimate = %+v, want %+v", got, debits)
	}
	attempt := store.begin(a, now.Add(10*time.Second))
	attempt.finish("model-fixture", check, true, now.Add(15*time.Second))
	now = now.Add(time.Minute)
	calibrationTestTimestamp(&row, now)
	row.Windows[0].UsedPercent += 12
	store.observe(a, row, now)
	if got := store.estimate(a, "model-fixture", check, now); len(got) != 0 {
		t.Fatalf("estimate survived an unexpected debit: %+v", got)
	}
}

func TestV2CalibrationRejectsAmbiguousIntervals(t *testing.T) {
	for _, name := range []string{"outside spend", "missing usage", "mixed models", "overlapping calls", "overlapping quota read", "reset", "replenishment", "stale", "unknown window", "credential rotation", "no exclusivity"} {
		t.Run(name, func(t *testing.T) {
			a := accounts.Account{ID: "calibration-fixture", Provider: accounts.ProviderQwenToken}
			ids := newV2Identities("")
			id, err := ids.id(a)
			if err != nil {
				t.Fatal(err)
			}
			if name == "no exclusivity" {
				id = ""
			}
			t.Setenv(v2CalibrationAccountsEnv, id)
			store := newV2CalibrationStore("")
			store.setIdentities(ids)
			start := time.Now().UTC()
			row := calibrationTestRow(a, start, start.Add(time.Hour), 12)
			interval := time.Minute
			if name == "unknown window" {
				row.Windows[0].LimitWindowSeconds = 0
				row.Windows[0].Name = "unknown"
			}
			store.observe(a, row, start)
			if name != "outside spend" {
				first := store.begin(a, start.Add(5*time.Second))
				tokens := tokenUsage{InputTokens: 500, OutputTokens: 30}
				switch name {
				case "overlapping calls":
					second := store.begin(a, start.Add(10*time.Second))
					second.finish("model-fixture", tokens, true, start.Add(15*time.Second))
				case "reset":
					row.Windows[0].ResetAt = start.Add(2 * time.Hour)
				case "replenishment":
					row.Windows[0].UsedPercent = 7
				case "stale":
					interval = 15 * time.Minute
				}
				first.finish("model-fixture", tokens, name != "missing usage", start.Add(20*time.Second))
				if name == "mixed models" {
					second := store.begin(a, start.Add(25*time.Second))
					second.finish("different-model", tokens, true, start.Add(30*time.Second))
				}
			}
			calibrationTestTimestamp(&row, start.Add(interval))
			if name == "overlapping quota read" {
				row.calibrationObservation.started = start.Add(10 * time.Second)
			}
			if name == "credential rotation" {
				a.CredentialVersion = "new-generation"
			}
			row.Windows[0].UsedPercent += 2
			store.observe(a, row, start.Add(interval))
			if len(store.series) != 0 {
				t.Fatalf("collected %d series from %s", len(store.series), name)
			}
		})
	}
}

func TestV2CalibrationTracksCompletePhysicalResponses(t *testing.T) {
	const usage = `data: {"model":"model-fixture","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":30,"prompt_tokens_details":{"cached_tokens":5,"cache_write_tokens":0}}}` + "\n\n"
	const stop = `data: {"choices":[{"finish_reason":"stop"}]}` + "\n\n"
	const done = "data: [DONE]\n\n"
	const messageStart = `data: {"type":"message_start","message":{"model":"model-fixture","usage":{"input_tokens":45,"cache_read_input_tokens":5,"cache_creation_input_tokens":0,"output_tokens":0}}}` + "\n\n"
	const messageDelta = `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":30}}` + "\n\n"
	const messageStop = `data: {"type":"message_stop"}` + "\n\n"
	for _, tc := range []struct {
		name, body string
		messages   bool
		want       int
	}{
		{"completed", stop + usage + done, false, 1},
		{"interrupted", stop + usage, false, 0},
		{"truncated marker", stop + usage + "data: [DONE]\n", false, 0},
		{"partial tokens", stop + strings.Replace(usage, `,"completion_tokens":30`, "", 1) + done, false, 0},
		{"missing chat cache write", stop + strings.Replace(usage, `,"cache_write_tokens":0`, "", 1) + done, false, 0},
		{"messages shares token plan", messageStart + messageDelta + messageStop, true, 1},
		{"missing messages cache read", strings.Replace(messageStart, `,"cache_read_input_tokens":5`, "", 1) + messageDelta + messageStop, true, 0},
		{"missing messages cache write", strings.Replace(messageStart, `,"cache_creation_input_tokens":0`, "", 1) + messageDelta + messageStop, true, 0},
		{"missing final output", messageStart + strings.Replace(messageDelta, `"output_tokens":30`, "", 1) + messageStop, true, 0},
		{"late incomplete totals", messageStart + strings.Replace(messageDelta, `"output_tokens":30`, `"input_tokens":20,"output_tokens":30`, 1) + messageStop, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := accounts.Account{ID: "calibration-fixture", Provider: accounts.ProviderQwenToken}
			ids := newV2Identities("")
			id, err := ids.id(account)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv(v2CalibrationAccountsEnv, id)
			store := newV2CalibrationStore("")
			store.setIdentities(ids)
			now := time.Now()
			row := calibrationTestRow(account, now.Add(-time.Second), now.Add(time.Hour), 5)
			store.observe(account, row, now)

			routed, path := account, "/chat/completions"
			if tc.messages {
				routed.Provider = accounts.ProviderQwenAnthropic
				path = "/apps/anthropic/v1/messages"
			}
			transport := recoveryPhysicalTransport{
				base: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					}, nil
				}),
				attempt: &upstreamAttempt{server: &Server{v2Calibration: store}, account: routed},
			}
			req, err := http.NewRequest(http.MethodPost, "https://example.test"+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := transport.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadAll(resp.Body); err != nil {
				t.Fatal(err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			row.Windows[0].UsedPercent += 2
			now = time.Now().Add(2 * time.Second)
			calibrationTestTimestamp(&row, now)
			store.observe(account, row, now)
			if got := len(store.series); got != tc.want {
				t.Fatalf("calibration series = %d, want %d", got, tc.want)
			}
			for key, series := range store.series {
				if key.Provider != accounts.ProviderQwenToken || series.Samples[0].Tokens != [4]float64{45, 5, 0, 30} {
					t.Fatalf("provider %q, counts %v", key.Provider, series.Samples[0].Tokens)
				}
			}
		})
	}
}

func calibrationTestRow(a accounts.Account, at, reset time.Time, used float64) AccountUsageStatus {
	row := AccountUsageStatus{
		AccountStatus: AccountStatus{Provider: a.Provider, ID: a.ID},
		UsageFresh:    true, QuotaUsageKnown: true, PlanType: "Elite",
		calibrationObservation: &v2CalibrationObservation{credential: usageStatusCredentialKey(a)},
		Windows:                []accounts.UsageWindow{{Name: "monthly", ResetAt: reset, LimitWindowSeconds: 30 * 24 * 60 * 60, UsedPercent: used}},
	}
	calibrationTestTimestamp(&row, at)
	return row
}

func calibrationTestTimestamp(row *AccountUsageStatus, at time.Time) {
	row.UsageFetchedAt = at
	row.calibrationObservation = &v2CalibrationObservation{
		credential: row.calibrationObservation.credential, started: at.Add(-time.Second), observed: at,
	}
}
