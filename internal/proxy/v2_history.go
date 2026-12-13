package proxy

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/fsutil"
)

const (
	v2HistoryAge      = 30 * 24 * time.Hour
	v2HistoryBuckets  = 3720
	v2HistoryWindows  = 64
	v2HistoryMaxBytes = 64 << 20
	v2HistoryVersion  = 1
)

type v2HistoryReading struct {
	piReading
	Plan          string `json:"plan,omitempty"`
	Discontinuous bool   `json:"discontinuous,omitempty"`
}

type v2HistoryWindow struct {
	Window   piWindow           `json:"window"`
	Feature  string             `json:"feature,omitempty"`
	Readings []v2HistoryReading `json:"readings"`
}

type v2HistoryDocument struct {
	Version    int                        `json:"version"`
	Generation string                     `json:"generation"`
	Windows    map[string]v2HistoryWindow `json:"windows"`
}

type v2HistoryOwner struct {
	CredentialKey string    `json:"credential_key"`
	Generation    string    `json:"generation"`
	BoundAt       time.Time `json:"bound_at"`
}

type v2HistoryStore struct {
	dir string
	key string
}

func v2HistoryFor(store accounts.CodexStore, account accounts.Account) v2HistoryStore {
	provider, identity, err := v2AccountIdentity(account)
	if store.Dir == "" || err != nil {
		return v2HistoryStore{}
	}
	return v2HistoryStore{filepath.Join(store.StoreDir(), ".v2-usage-history"), v2IdentityKey(provider, identity)}
}

func compactV2History(readings []v2HistoryReading, now time.Time) []v2HistoryReading {
	slices.SortStableFunc(readings, func(a, b v2HistoryReading) int { return a.At.Compare(b.At) })
	out := readings[:0]
	var lastBucket time.Time
	var lastResolution time.Duration
	cutoff := now.Add(-v2HistoryAge)
	for _, reading := range readings {
		if reading.At.Before(cutoff) || reading.At.After(now) {
			continue
		}
		resolution := time.Minute
		switch age := now.Sub(reading.At); {
		case age > 7*24*time.Hour:
			resolution = time.Hour
		case age > 24*time.Hour:
			resolution = 5 * time.Minute
		}
		bucket := reading.At.Truncate(resolution)
		if len(out) > 0 && resolution == lastResolution && bucket.Equal(lastBucket) {
			previous := out[len(out)-1]
			if reading.At.Equal(previous.At) {
				continue
			}
			reading.Discontinuous = reading.Discontinuous || previous.Discontinuous ||
				reading.Plan != previous.Plan || reading.Unit != previous.Unit ||
				!piTimestampEqual(reading.ResetAt, previous.ResetAt) ||
				reading.Used != nil && previous.Used != nil && *reading.Used < *previous.Used
			out[len(out)-1] = reading
			continue
		}
		out = append(out, reading)
		lastBucket, lastResolution = bucket, resolution
	}
	return out[max(0, len(out)-v2HistoryBuckets):]
}

func (h v2HistoryStore) withLock(update func() error) error {
	if h.dir == "" {
		return nil
	}
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(h.dir, ".lock-"+h.key[:2]), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	locked, err := lockAdmissionFile(f, true, false)
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("usage history lock unavailable")
	}
	return update()
}

func (h v2HistoryStore) path(suffix string) string {
	return filepath.Join(h.dir, h.key+suffix)
}

func readV2HistoryFile(path string, value any, limit int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > limit {
		return errors.New("usage history file too large")
	}
	return json.Unmarshal(body, value)
}

func writeV2HistoryFile(path string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(body) > v2HistoryMaxBytes {
		return errors.New("usage history file too large")
	}
	return fsutil.WriteFileAtomic(path, body, 0o600)
}

func (h v2HistoryStore) owner() (v2HistoryOwner, error) {
	var owner v2HistoryOwner
	err := readV2HistoryFile(h.path(".owner"), &owner, 4096)
	if errors.Is(err, os.ErrNotExist) {
		return owner, nil
	}
	return owner, err
}

func (h v2HistoryStore) document(owner v2HistoryOwner) (v2HistoryDocument, error) {
	empty := v2HistoryDocument{Version: v2HistoryVersion, Generation: owner.Generation, Windows: make(map[string]v2HistoryWindow)}
	if owner.Generation == "" {
		return empty, nil
	}
	var doc v2HistoryDocument
	err := readV2HistoryFile(h.path(".json"), &doc, v2HistoryMaxBytes)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, err
	}
	if doc.Version != v2HistoryVersion || len(doc.Windows) > v2HistoryWindows {
		return empty, errors.New("unsupported usage history document")
	}
	if doc.Generation != owner.Generation || doc.Windows == nil {
		return empty, nil
	}
	return doc, nil
}

func (h v2HistoryStore) read(a accounts.Account) (v2HistoryDocument, error) {
	if h.dir == "" {
		return v2HistoryDocument{}, nil
	}
	owner, err := h.owner()
	if err != nil || owner.CredentialKey != usageStatusCredentialKey(a) {
		return v2HistoryDocument{}, err
	}
	return h.document(owner)
}

func (h v2HistoryStore) observe(a accounts.Account, row AccountUsageStatus, now time.Time) error {
	if h.dir == "" || row.UsageFetchedAt.IsZero() || row.UsageFetchedAt.Before(now.Add(-v2HistoryAge)) {
		return nil
	}
	windows := piUsageWindows(row)
	if len(windows) == 0 {
		return nil
	}
	key := usageStatusCredentialKey(a)
	return h.withLock(func() error {
		owner, err := h.owner()
		if err != nil {
			return err
		}
		changed := owner.CredentialKey != key
		if changed {
			if row.UsageFetchedAt.Before(owner.BoundAt) {
				return nil
			}
			owner = v2HistoryOwner{CredentialKey: key, Generation: rand.Text(), BoundAt: now}
		}
		doc := v2HistoryDocument{Version: v2HistoryVersion, Generation: owner.Generation, Windows: make(map[string]v2HistoryWindow)}
		if !changed {
			doc, err = h.document(owner)
			if err != nil {
				return err
			}
		}
		if !doc.observe(windows, row.PlanType, now) {
			return nil
		}
		if err := writeV2HistoryFile(h.path(".json"), doc); err != nil {
			return err
		}
		if changed {
			return writeV2HistoryFile(h.path(".owner"), owner)
		}
		return nil
	})
}

func (doc *v2HistoryDocument) observe(windows []piWindow, plan string, now time.Time) bool {
	changed := false
	for _, window := range windows {
		if window.ObservedAt == nil || window.ObservedAt.After(now) || len(window.ID) > 2048 {
			continue
		}
		series := doc.Windows[window.ID]
		if slices.ContainsFunc(series.Readings, func(p v2HistoryReading) bool { return p.At.Equal(*window.ObservedAt) }) {
			continue
		}
		if series.Window.ObservedAt == nil || window.ObservedAt.After(*series.Window.ObservedAt) {
			series.Window, series.Feature = window, window.feature
		}
		series.Readings = compactV2History(append(series.Readings, v2HistoryReading{piReading: window.reading(), Plan: plan}), now)
		doc.Windows[window.ID] = series
		changed = true
	}
	if changed {
		for id, series := range doc.Windows {
			if series.Window.ObservedAt == nil || series.Window.ObservedAt.Before(now.Add(-v2HistoryAge)) {
				delete(doc.Windows, id)
			}
		}
	}
	for len(doc.Windows) > v2HistoryWindows {
		var oldest *time.Time
		var oldestID string
		for id, series := range doc.Windows {
			observed := series.Window.ObservedAt
			if oldest == nil || observed.Before(*oldest) || observed.Equal(*oldest) && id < oldestID {
				oldest, oldestID = observed, id
			}
		}
		delete(doc.Windows, oldestID)
	}
	return changed
}

func (h v2HistoryStore) migrate(previous, current accounts.Account) error {
	if h.dir == "" {
		return nil
	}
	if _, err := os.Stat(h.path(".owner")); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return h.withLock(func() error {
		owner, err := h.owner()
		if err != nil || owner.CredentialKey != usageStatusCredentialKey(previous) {
			return err
		}
		owner.CredentialKey = usageStatusCredentialKey(current)
		owner.BoundAt = time.Now().UTC()
		return writeV2HistoryFile(h.path(".owner"), owner)
	})
}

func (h v2HistoryStore) retire(previous accounts.Account) error {
	if h.dir == "" {
		return nil
	}
	if _, err := os.Stat(h.path(".owner")); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return h.withLock(func() error {
		owner, err := h.owner()
		if err != nil || owner.CredentialKey != usageStatusCredentialKey(previous) {
			return err
		}
		for _, suffix := range []string{".owner", ".json"} {
			if err := os.Remove(h.path(suffix)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("retire usage history: %w", err)
			}
		}
		return fsutil.SyncDir(h.dir)
	})
}
