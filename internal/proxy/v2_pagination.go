package proxy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

func v2Range(r *http.Request) (time.Time, time.Time, error) {
	q := r.URL.Query()
	end := time.Now().UTC()
	var err error
	if q.Has("to") {
		end, err = time.Parse(time.RFC3339Nano, q.Get("to"))
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
	}
	start := end.Add(-time.Hour)
	if q.Has("from") {
		start, err = time.Parse(time.RFC3339Nano, q.Get("from"))
	}
	if err != nil || !start.Before(end) || end.Sub(start) > 30*24*time.Hour {
		return time.Time{}, time.Time{}, errors.New("invalid time range")
	}
	return start, end, nil
}

type v2CursorStore struct{}

var v2PageKey = []byte(rand.Text())

func v2Page[T any](w http.ResponseWriter, r *http.Request, rows []T, metadata ...map[string]any) {
	q := r.URL.Query()
	cursor := q.Get("cursor")
	q.Del("cursor")
	limit := 100
	if q.Has("limit") {
		limit, _ = strconv.Atoi(q.Get("limit"))
	}
	if limit < 1 || limit > 500 {
		piError(w, "", 400, "invalid_limit", "Expected a limit between 1 and 500")
		return
	}
	key := v2PageKey
	if ids, ok := r.Context().Value(v2CursorStore{}).(*v2Identities); ok {
		var err error
		key, err = ids.reportReferenceKey()
		if err != nil {
			piError(w, "", 503, "cursor_unavailable", "Cannot sign page cursor")
			return
		}
	}
	signed := func(offset int) []byte {
		h := hmac.New(sha256.New, key)
		io.WriteString(h, "cursor\x00")
		for _, part := range []string{r.URL.Path, q.Encode(), r.Header.Get("Authorization"), r.Header.Get("X-Subrouter-Admin-Token")} {
			io.WriteString(h, part)
			h.Write([]byte{0})
		}
		if access, ok := r.Context().Value(v2TenantContext{}).(v2Access); ok {
			io.WriteString(h, access.key.Hash)
		}
		prefix := binary.BigEndian.AppendUint64(nil, uint64(offset))
		h.Write(prefix)
		return h.Sum(prefix)
	}
	offset := 0
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err == nil && len(raw) == 40 {
			offset = int(binary.BigEndian.Uint64(raw))
		}
		if offset <= 0 || offset > len(rows) || !hmac.Equal(raw, signed(offset)) {
			piError(w, "", 400, "invalid_cursor", "Invalid cursor")
			return
		}
	}
	end := min(offset+limit, len(rows))
	var next *string
	if end < len(rows) {
		value := base64.RawURLEncoding.EncodeToString(signed(end))
		next = &value
	}
	if rows == nil {
		rows = []T{}
	}
	out := map[string]any{}
	for _, fields := range metadata {
		for k, value := range fields {
			out[k] = value
		}
	}
	out["data"] = rows[offset:end]
	out["next_cursor"] = next
	writeJSON(w, out)
}
