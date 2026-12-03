package selectacct

import (
	"time"

	"oddparts.dev/subrouter/account"
)

// AccountBlockedUntil includes model-scoped holds so a rename cannot bypass one.
func (r *SchedulerRef) AccountBlockedUntil(provider account.Provider, accountID string, now time.Time) (time.Time, bool) {
	if r == nil {
		return time.Time{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	key := ScoreKey(provider, accountID)
	models := map[string]bool{"": true}
	for model := range r.scheduler.scores[key].ModelScores {
		models[model] = true
	}
	for mark := range r.expiryMarksLocked() {
		scoreKey, _, model, ok := exhaustionKeyParts(mark)
		if ok && scoreKey == key {
			models[model] = true
		}
	}
	var until time.Time
	blocked := false
	for model := range models {
		deadline, held := r.blockedUntilLocked(provider, accountID, model, now)
		if held {
			blocked = true
			if deadline.After(until) {
				until = deadline
			}
		}
	}
	return until, blocked
}
