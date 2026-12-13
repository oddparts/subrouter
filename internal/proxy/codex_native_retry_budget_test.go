package proxy

import (
	"testing"
	"time"
)

func TestNativeCodexRetryBudgets(t *testing.T) {
	for _, tc := range []struct {
		name      string
		config    *CodexOverloadFailoverConfig
		stay      overloadRetryPolicy
		retry     time.Duration
		stayWait  time.Duration
		unbounded bool
	}{
		{name: "default stay", retry: 4 * time.Minute, stayWait: 4 * time.Minute},
		{name: "explicit wait", stay: overloadRetryPolicy{maxWait: 20 * time.Minute}, retry: 4 * time.Minute, stayWait: 20 * time.Minute},
		{name: "configured failover", config: &CodexOverloadFailoverConfig{Enabled: true}, retry: 10 * time.Second, stayWait: 4 * time.Minute},
		{name: "unbounded stay", config: &CodexOverloadFailoverConfig{StayUnbounded: true}, stay: overloadRetryPolicy{unbounded: true}, retry: 0, stayWait: 4 * time.Minute, unbounded: true},
		{name: "operator retry cap", config: &CodexOverloadFailoverConfig{RetryBudget: time.Second}, retry: time.Second, stayWait: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := Server{CodexOverloadFailover: tc.config}
			if retry := server.codexCapacityRetryBudget(); retry != tc.retry {
				t.Errorf("default retry budget = %s, want %s", retry, tc.retry)
			}
			if wait, unbounded := server.codexStayBudget(tc.stay); wait != tc.stayWait || unbounded != tc.unbounded {
				t.Errorf("stay budget = %s, unbounded=%t; want %s, unbounded=%t", wait, unbounded, tc.stayWait, tc.unbounded)
			}
		})
	}
}
