package proxy

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounting"
	"oddparts.dev/subrouter/internal/tenant"
)

const (
	accountingPageMaxBytes    = 1 << 20
	accountingCursorBytes     = 512
	accountingCursorSaltBytes = 16
)

var accountingFeedReaders = make(chan struct{}, 4)

type accountingFeedCursor struct {
	Version  int       `json:"v"`
	SourceID string    `json:"source"`
	Epoch    string    `json:"epoch"`
	PoolID   string    `json:"pool"`
	Scope    string    `json:"scope"`
	From     time.Time `json:"from,omitzero"`
	To       time.Time `json:"to,omitzero"`
	After    uint64    `json:"after"`
	Through  *uint64   `json:"through,omitempty"`
}

func accountingCursorCipher(key, salt []byte) (cipher.AEAD, error) {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("subrouter/accounting-feed/cursor/v1\x00"))
	mac.Write(salt)
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (c accountingFeedCursor) encode(key []byte) (string, error) {
	// A durable key can outlive the seal limit for one AES-GCM key.
	var salt [accountingCursorSaltBytes]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", err
	}
	sealer, err := accountingCursorCipher(key, salt[:])
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	// Fix the ciphertext length so it cannot reveal changes in journal positions.
	var payload [accountingCursorBytes]byte
	if copy(payload[:], data) != len(data) {
		return "", errors.New("accounting cursor exceeds size limit")
	}
	return base64.RawURLEncoding.EncodeToString(sealer.Seal(salt[:], nil, payload[:], nil)), nil
}

func decodeAccountingFeedCursor(key []byte, value string) (accountingFeedCursor, bool) {
	var cursor accountingFeedCursor
	if strings.ContainsAny(value, "\r\n") {
		return cursor, false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(raw) < accountingCursorSaltBytes {
		return cursor, false
	}
	salt, encrypted := raw[:accountingCursorSaltBytes], raw[accountingCursorSaltBytes:]
	sealer, err := accountingCursorCipher(key, salt)
	if err != nil {
		return cursor, false
	}
	data, err := sealer.Open(nil, nil, encrypted, nil)
	valid := err == nil && len(data) == accountingCursorBytes && json.Unmarshal(bytes.TrimRight(data, "\x00"), &cursor) == nil && cursor.Version == 1
	return cursor, valid
}

type accountingFeedPage struct {
	Data                []accounting.Event  `json:"data"`
	NextCursor          *string             `json:"next_cursor"`
	Through             *uint64             `json:"through,omitempty"`
	EarliestAvailableAt *time.Time          `json:"earliest_available_at"`
	AsOf                time.Time           `json:"as_of"`
	Complete            bool                `json:"complete"`
	Gaps                []accountingFeedGap `json:"gaps"`
}

type accountingFeedGap struct {
	Reason              string     `json:"reason"`
	From                *time.Time `json:"from,omitempty"`
	To                  *time.Time `json:"to,omitempty"`
	Dropped             *uint64    `json:"dropped"`
	LastDurablePosition *uint64    `json:"last_durable_position,omitempty"`
}

func (s Server) v2AccountingFeed(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.RawQuery) > 4096 {
		piError(w, "", http.StatusBadRequest, "invalid_query", "Accounting query exceeds 4096 bytes")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || !validAccountingFeedQuery(q) {
		piError(w, "", http.StatusBadRequest, "invalid_query", "Invalid accounting query")
		return
	}
	limit := 100
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > 500 {
			piError(w, "", http.StatusBadRequest, "invalid_limit", "Expected a limit between 1 and 500")
			return
		}
	}
	from, to, ok := accountingFeedRange(q)
	if !ok {
		piError(w, "", http.StatusBadRequest, "invalid_range", "Expected an RFC 3339 time range")
		return
	}
	poolID, exportPool := q.Get("pool_id"), s.accountingExportPool(r)
	if exportPool != "" && poolID != "" && poolID != exportPool {
		piError(w, "", http.StatusForbidden, "permission_error", "Accounting access does not cover this pool")
		return
	}
	if s.Accounting == nil || s.Accounting.Journal == nil {
		accountingFeedUnavailable(w)
		return
	}
	journal := s.Accounting.Journal
	identity := journal.Identity()
	scope := "operator"
	if exportPool != "" {
		scope = "export"
	}
	cursor := accountingFeedCursor{Version: 1, SourceID: identity.SourceID, Epoch: identity.Epoch, PoolID: poolID, Scope: scope, From: from, To: to}
	resuming := q.Has("cursor")
	if resuming {
		cursor, ok = decodeAccountingFeedCursor(identity.CursorKey, q.Get("cursor"))
		if !ok {
			piError(w, "", http.StatusBadRequest, "invalid_cursor", "Invalid accounting cursor")
			return
		}
		if cursor.Scope != scope || poolID != "" && cursor.PoolID != poolID || exportPool != "" && cursor.PoolID != exportPool {
			piError(w, "", http.StatusForbidden, "permission_error", "Accounting cursor does not cover this scope")
			return
		}
		if q.Has("from") && !cursor.From.Equal(from) || q.Has("to") && !cursor.To.Equal(to) {
			piError(w, "", http.StatusBadRequest, "invalid_cursor", "Accounting cursor filters cannot change")
			return
		}
	} else if cursor.PoolID == "" {
		cursor.PoolID = exportPool
		if cursor.PoolID == "" {
			cursor.PoolID = "default"
		}
	}
	if !s.accountingPoolActive(cursor.PoolID) {
		piError(w, "", http.StatusForbidden, "permission_error", "Accounting pool is unavailable")
		return
	}
	select {
	case accountingFeedReaders <- struct{}{}:
		defer func() { <-accountingFeedReaders }()
	default:
		accountingFeedUnavailable(w)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Second))
	query := accounting.ReplayQuery{
		PoolID: cursor.PoolID, After: cursor.After, Through: cursor.Through, Resume: resuming,
		From: cursor.From, To: cursor.To, Limit: limit,
		MaxBytes: accountingPageMaxBytes - (64 << 10), // Leave room for envelope and coverage metadata.
	}
	replaced := cursor.SourceID != identity.SourceID || cursor.Epoch != identity.Epoch
	if replaced {
		query = accounting.ReplayQuery{PoolID: cursor.PoolID, Limit: 1, MaxBytes: query.MaxBytes}
	}
	page, err := journal.Replay(r.Context(), query)
	if err != nil {
		accountingFeedUnavailable(w)
		return
	}
	operator := scope == "operator"
	if page.Expired || replaced {
		writeAccountingFeedExpired(w, page, replaced, operator)
		return
	}
	var next *string
	if !page.Done || cursor.To.IsZero() {
		cursor.After = page.Position
		if !cursor.To.IsZero() {
			cursor.Through = &page.Through
		}
		value, err := cursor.encode(identity.CursorKey)
		if err != nil {
			accountingFeedUnavailable(w)
			return
		}
		next = &value
	}
	result := accountingFeedPage{
		Data: page.Data, NextCursor: next, AsOf: page.AsOf, Complete: len(page.Gaps) == 0,
		Gaps: make([]accountingFeedGap, 0, len(page.Gaps)),
	}
	if result.Data == nil {
		result.Data = []accounting.Event{}
	}
	for _, gap := range page.Gaps {
		projected := accountingFeedGap{Reason: gap.Reason}
		if operator || gap.PoolID == cursor.PoolID {
			projected.From, projected.To, projected.Dropped = &gap.From, &gap.To, gap.Dropped
		}
		if operator {
			projected.LastDurablePosition = &gap.LastDurablePosition
		}
		result.Gaps = append(result.Gaps, projected)
	}
	if operator {
		result.Through = &page.Through
		if !page.EarliestAvailableAt.IsZero() {
			result.EarliestAvailableAt = &page.EarliestAvailableAt
		}
	}
	body, err := json.Marshal(result)
	if err != nil || len(body) > accountingPageMaxBytes {
		accountingFeedUnavailable(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func accountingFeedUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	piError(w, "", http.StatusServiceUnavailable, "accounting_unavailable", "Accounting feed unavailable")
}

func writeAccountingFeedExpired(w http.ResponseWriter, page accounting.ReplayPage, replaced, operator bool) {
	reason, message := "history_expired", "Accounting history has expired"
	if replaced {
		reason, message = "epoch_replaced", "Accounting export epoch has changed"
	}
	result := map[string]any{
		"error":                 map[string]string{"code": reason, "message": message},
		"request_id":            w.Header().Get("X-Subrouter-Request-ID"),
		"earliest_available_at": nil,
		"gap_reason":            reason,
	}
	if operator {
		result["earliest_available_position"] = page.Earliest
		if !page.EarliestAvailableAt.IsZero() {
			result["earliest_available_at"] = page.EarliestAvailableAt
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusGone)
	_ = json.NewEncoder(w).Encode(result)
}

func validAccountingFeedQuery(q url.Values) bool {
	for name, values := range q {
		if len(values) != 1 || values[0] == "" {
			return false
		}
		switch name {
		case "cursor", "from", "to", "limit":
		case "pool_id":
			id, tenantPool := strings.CutPrefix(values[0], "tenant/")
			if values[0] != "default" && (!tenantPool || id != strings.TrimSpace(id) || !tenant.ValidExternalID(id)) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func accountingFeedRange(q url.Values) (from, to time.Time, ok bool) {
	from, fromOK := accountingFeedTime(q.Get("from"))
	to, toOK := accountingFeedTime(q.Get("to"))
	return from, to, fromOK && toOK && (from.IsZero() || to.IsZero() || from.Before(to))
}

func accountingFeedTime(value string) (time.Time, bool) {
	if value == "" {
		return time.Time{}, true
	}
	valueTime, err := time.Parse(time.RFC3339Nano, value)
	valueTime = valueTime.UTC()
	return valueTime, err == nil && !valueTime.IsZero() && valueTime.Year() >= 0 && valueTime.Year() <= 9999
}
