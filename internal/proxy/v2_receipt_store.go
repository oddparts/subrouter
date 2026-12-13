package proxy

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"oddparts.dev/subrouter/internal/fsutil"
)

const (
	v2ReceiptTTL           = 24 * time.Hour
	v2ReceiptShards        = 32
	v2ReceiptShardLimit    = 64
	v2ReceiptCallerLimit   = 16
	v2ReceiptShardMaxBytes = 1 << 20
)

type v2ReceiptRow struct {
	Receipt v2ReceiptData `json:"receipt"`
	Caller  string        `json:"caller"`
	Proof   string        `json:"proof_hash"`
	Slot    int           `json:"slot"`
}

type v2ReceiptStore struct {
	dir string
	now func() time.Time

	mu     sync.Mutex
	memory [v2ReceiptShards]map[string]v2ReceiptRow
}

func newV2ReceiptStore(dir string) *v2ReceiptStore {
	if dir != "" {
		dir = filepath.Join(dir, ".v2-receipts")
	}
	return &v2ReceiptStore{dir: dir, now: time.Now}
}

func v2ReceiptShard(id string) int {
	return int(sha256.Sum256([]byte(id))[0]) % v2ReceiptShards
}

func (s *v2ReceiptStore) reserve(row v2ReceiptRow) (*os.File, bool) {
	id := row.Receipt.RequestID
	shard := v2ReceiptShard(id)
	var lease *os.File
	admitted := false
	err := s.update(shard, func(rows map[string]v2ReceiptRow) bool {
		if _, exists := rows[id]; exists {
			return false
		}
		callerCount := 0
		for _, current := range rows {
			if current.Caller == row.Caller {
				callerCount++
			}
		}
		var evict string
		if callerCount >= v2ReceiptCallerLimit {
			evict = s.oldestAvailable(shard, rows, row.Caller)
			if evict == "" {
				return false
			}
		} else if len(rows) >= v2ReceiptShardLimit {
			evict = s.oldestAvailable(shard, rows, "")
			if evict == "" {
				return false
			}
		}
		var occupied [v2ReceiptShardLimit]bool
		for key, current := range rows {
			if key != evict {
				occupied[current.Slot] = true
			}
		}
		for slot, used := range occupied {
			if used {
				continue
			}
			lease, admitted = s.lockSlot(shard, slot)
			if admitted {
				row.Slot = slot
				delete(rows, evict)
				rows[id] = row
				return true
			}
		}
		return false
	})
	if err != nil {
		if lease != nil {
			_ = lease.Close()
		}
		return nil, false
	}
	return lease, admitted
}

func (s *v2ReceiptStore) oldestAvailable(shard int, rows map[string]v2ReceiptRow, caller string) string {
	var oldest string
	for id, row := range rows {
		if caller != "" && row.Caller != caller || row.Receipt.State == "pending" && s.pending(shard, row.Slot) {
			continue
		}
		if oldest == "" || row.Receipt.StartedAt.Before(rows[oldest].Receipt.StartedAt) {
			oldest = id
		}
	}
	return oldest
}

// A fixed slot's advisory lock distinguishes a live request from a crashed worker.
func (s *v2ReceiptStore) lockSlot(shard, slot int) (*os.File, bool) {
	if s.dir == "" {
		return nil, true
	}
	name := filepath.Join(s.dir, fmt.Sprintf("%02x-%02x.lease", shard, slot))
	file, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if locked, err := lockAdmissionFile(file, true, true); err != nil || !locked {
		_ = file.Close()
		return nil, false
	}
	return file, true
}

func (s *v2ReceiptStore) pending(shard, slot int) bool {
	if s.dir == "" {
		return true
	}
	lease, available := s.lockSlot(shard, slot)
	if lease != nil {
		_ = lease.Close()
	}
	return !available
}

func (s *v2ReceiptStore) lookup(id, caller, proofHash string) (v2ReceiptData, bool) {
	shard := v2ReceiptShard(id)
	var receipt v2ReceiptData
	found := false
	err := s.update(shard, func(rows map[string]v2ReceiptRow) bool {
		row, ok := rows[id]
		if !ok || row.Caller != caller || subtle.ConstantTimeCompare([]byte(row.Proof), []byte(proofHash)) != 1 {
			return false
		}
		found = true
		abandoned := row.Receipt.State == "pending" && !s.pending(shard, row.Slot)
		if abandoned {
			finished := s.now().UTC()
			row.Receipt.State, row.Receipt.FinishedAt = "interrupted", &finished
			rows[id] = row
		}
		receipt = row.Receipt
		return abandoned
	})
	return receipt, found && err == nil
}

func (s *v2ReceiptStore) finish(proofHash string, receipt v2ReceiptData) {
	id := receipt.RequestID
	_ = s.update(v2ReceiptShard(id), func(rows map[string]v2ReceiptRow) bool {
		row, found := rows[id]
		if !found || row.Proof != proofHash || row.Receipt.State != "pending" {
			return false
		}
		row.Receipt = receipt
		rows[id] = row
		return true
	})
}

func (s *v2ReceiptStore) expire(rows map[string]v2ReceiptRow) bool {
	cutoff := s.now().Add(-v2ReceiptTTL)
	changed := false
	for id, row := range rows {
		if !row.Receipt.StartedAt.After(cutoff) {
			delete(rows, id)
			changed = true
		}
	}
	return changed
}

func (s *v2ReceiptStore) update(shard int, apply func(map[string]v2ReceiptRow) bool) error {
	if s.dir == "" {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.memory[shard] == nil {
			s.memory[shard] = make(map[string]v2ReceiptRow)
		}
		rows := s.memory[shard]
		s.expire(rows)
		apply(rows)
		return nil
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(s.dir, fmt.Sprintf("%02x.json", shard))
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if locked, err := lockAdmissionFile(lock, true, false); err != nil || !locked {
		return errors.New("could not lock request receipts")
	}
	rows, err := readV2ReceiptShard(path)
	if err != nil {
		return err
	}
	expired := s.expire(rows)
	if changed := apply(rows); !changed && !expired {
		return nil
	}
	return writeV2ReceiptShard(path, rows)
}

func readV2ReceiptShard(path string) (map[string]v2ReceiptRow, error) {
	rows := make(map[string]v2ReceiptRow)
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return rows, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, v2ReceiptShardMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > v2ReceiptShardMaxBytes || json.Unmarshal(raw, &rows) != nil || rows == nil || len(rows) > v2ReceiptShardLimit {
		return nil, errors.New("invalid request receipt store")
	}
	var occupied [v2ReceiptShardLimit]bool
	for id, row := range rows {
		if row.Slot < 0 || row.Slot >= v2ReceiptShardLimit || occupied[row.Slot] || row.Receipt.RequestID != id {
			return nil, errors.New("invalid request receipt slot")
		}
		occupied[row.Slot] = true
	}
	return rows, nil
}

func writeV2ReceiptShard(path string, rows map[string]v2ReceiptRow) error {
	raw, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if len(raw) > v2ReceiptShardMaxBytes {
		return errors.New("request receipts exceed the shard limit")
	}
	// The shard lock gives its temporary file one writer and a bounded name.
	temp := path + ".tmp"
	file, err := os.OpenFile(temp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	_, writeErr := file.Write(raw)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return err
	}
	return fsutil.SyncDir(filepath.Dir(path))
}
