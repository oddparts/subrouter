package proxy

import (
	"testing"
	"time"
)

// Persist mode with the failover off only makes the same-account gaps
// faster: it never shortens the wait the operator configured, and keeps an
// operator's unbounded wait.
func TestCodexPersistPresetNeverShortensOperatorWait(t *testing.T) {
	persist := codexCapacityRetryPolicy{persist: true, persistBudget: 2 * time.Minute}
	cases := []struct {
		name          string
		config        *CodexOverloadFailoverConfig
		wantMaxWait   time.Duration
		wantUnbounded bool
	}{
		{"unconfigured: the 4m default beats the 2m budget", nil, codexCapacityDefaultStayMaxWait, false},
		{"operator default", &CodexOverloadFailoverConfig{}, codexCapacityDefaultStayMaxWait, false},
		{"shorter operator wait: the budget wins", &CodexOverloadFailoverConfig{StayMaxWait: time.Minute}, 2 * time.Minute, false},
		{"longer operator wait wins", &CodexOverloadFailoverConfig{StayMaxWait: 10 * time.Minute}, 10 * time.Minute, false},
		{"operator unbounded stays unbounded", &CodexOverloadFailoverConfig{StayUnbounded: true}, 0, true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			stay := test.config.stayPolicy(persist)
			if stay.interval != codexCapacityPersistStayInterval || stay.unbounded != test.wantUnbounded {
				t.Fatalf("stay = %+v, want 1s gaps and unbounded=%t", stay, test.wantUnbounded)
			}
			if !test.wantUnbounded && stay.maxWait != test.wantMaxWait {
				t.Fatalf("stay max wait = %v, want %v", stay.maxWait, test.wantMaxWait)
			}
		})
	}
	// A longer persist budget still wins over the operator default.
	long := codexCapacityRetryPolicy{persist: true, persistBudget: 8 * time.Minute}
	if stay := (&CodexOverloadFailoverConfig{}).stayPolicy(long); stay.maxWait != 8*time.Minute {
		t.Fatalf("stay max wait = %v, want the 8m persist budget", stay.maxWait)
	}
}
