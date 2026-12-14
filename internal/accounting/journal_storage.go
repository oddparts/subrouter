package accounting

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	journalStateFile      = "state.json"
	journalStateLimit     = journalReserve / 4
	journalIndexEntrySize = 12
	journalWriterLimit    = 64
)

type journalState struct {
	Identity JournalIdentity  `json:"identity"`
	Head     uint64           `json:"head"`
	HeadAt   time.Time        `json:"head_at"`
	Floor    uint64           `json:"floor"`
	FloorAt  time.Time        `json:"floor_at"`
	Segments []journalSegment `json:"segments"`
	Gaps     []ReplayGap      `json:"gaps"`
}

type journalSegment struct {
	First   uint64    `json:"first"`
	Last    uint64    `json:"last"`
	Size    int64     `json:"size"`
	FirstAt time.Time `json:"first_at"`
	LastAt  time.Time `json:"last_at"`
}

func (s journalSegment) indexSize() int64 {
	return int64(s.Last-s.First+1) * journalIndexEntrySize
}

func (s journalSegment) totalSize() int64 {
	return s.Size + s.indexSize()
}

func (s journalSegment) filename() string {
	return "segment-" + strconv.FormatUint(s.First, 10)
}

func (j *Journal) open() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lock, err := lockJournal(ctx, j.dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	state, err := j.loadState()
	if errors.Is(err, os.ErrNotExist) {
		entries, err := os.ReadDir(j.dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "segment-") || strings.HasPrefix(entry.Name(), "writer-") {
				return errors.New("accounting journal state missing from existing storage")
			}
		}
		state.Identity = JournalIdentity{SourceID: "src_" + rand.Text(), Epoch: rand.Text(), CursorKey: make([]byte, 32)}
		rand.Read(state.Identity.CursorKey)
		if _, err := j.saveState(state); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	j.identity = state.Identity
	j.start = state.Head
	if err := j.update(ctx, &state, nil, nil, true); err != nil {
		return err
	}
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return err
	}
	writers := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "writer-") {
			writers++
		}
	}
	if writers >= journalWriterLimit {
		return errors.New("too many accounting writers")
	}
	writer, err := os.OpenFile(filepath.Join(j.dir, "writer-"+rand.Text()), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := tryJournalFileLock(writer); err != nil {
		_ = writer.Close()
		_ = os.Remove(writer.Name())
		return err
	}
	if err := syncJournalDir(j.dir); err != nil {
		_ = writer.Close()
		_ = os.Remove(writer.Name())
		return err
	}
	j.writer = writer
	return nil
}

// RotateJournalEpoch invalidates existing cursors after an offline restore, preserving the signing key.
func RotateJournalEpoch(dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lock, err := lockJournal(ctx, dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "writer-") {
			continue
		}
		stale, err := inspectWriter(filepath.Join(dir, entry.Name()))
		if err != nil {
			return err
		}
		if stale == nil {
			return errors.New("cannot rotate an accounting epoch with a live writer")
		}
	}
	j := Journal{dir: dir}
	state, err := j.loadState()
	if err != nil {
		return err
	}
	state.Identity.Epoch = rand.Text()
	_, err = j.saveState(state)
	return err
}

func (j *Journal) closeWriter() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	lock, err := lockJournal(ctx, j.dir)
	if err != nil {
		return errors.Join(err, j.writer.Close())
	}
	defer lock.Close()
	if j.closeErr != nil {
		return j.writer.Close()
	}
	if err := j.writer.Close(); err != nil {
		return err
	}
	if err := os.Remove(j.writer.Name()); err != nil {
		return err
	}
	return syncJournalDir(j.dir)
}

func (j *Journal) loadState() (journalState, error) {
	var state journalState
	file, err := os.Open(filepath.Join(j.dir, journalStateFile))
	if err != nil {
		return state, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, journalStateLimit+1))
	if err != nil {
		return state, err
	}
	if len(data) > journalStateLimit || json.Unmarshal(data, &state) != nil ||
		state.Identity.SourceID == "" || state.Identity.Epoch == "" || len(state.Identity.CursorKey) != 32 ||
		state.Head < state.Floor || len(state.Segments) > maxJournalSegments || len(state.Gaps) > maxJournalGaps {
		return state, errors.New("invalid accounting journal state")
	}
	last := state.Floor
	for _, segment := range state.Segments {
		if segment.First != last+1 || segment.Last < segment.First || segment.Size < 1 ||
			segment.Last-segment.First > uint64(segment.Size) || segment.LastAt.Before(segment.FirstAt) {
			return state, errors.New("invalid accounting journal segment")
		}
		last = segment.Last
	}
	if last != state.Head {
		return state, errors.New("invalid accounting journal head")
	}
	return state, nil
}

func (j *Journal) saveState(state journalState) (bool, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return false, err
	}
	if len(data) > journalStateLimit {
		return false, errors.New("accounting journal state exceeds limit")
	}
	target := filepath.Join(j.dir, journalStateFile)
	temp := target + ".pending"
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return false, err
	}
	defer os.Remove(temp)
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return false, err
	}
	if err := os.Rename(temp, target); err != nil {
		return false, err
	}
	return true, syncJournalDir(j.dir)
}

func (j *Journal) commit(ctx context.Context, batch []queuedEvent, gaps []ReplayGap, maintain bool) error {
	lock, err := lockJournal(ctx, j.dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	state, err := j.loadState()
	if err != nil {
		return err
	}
	return j.update(ctx, &state, batch, gaps, maintain)
}

func (j *Journal) update(ctx context.Context, state *journalState, batch []queuedEvent, gaps []ReplayGap, maintain bool) error {
	if state.Identity.Epoch != j.identity.Epoch || state.Identity.SourceID != j.identity.SourceID {
		return errors.New("accounting journal identity changed while open")
	}
	now := time.Now().UTC()
	if now.Before(state.HeadAt) {
		now = state.HeadAt
	}
	records, size, err := j.encodeBatch(batch, now)
	if err != nil {
		return err
	}
	newSegments := 0
	var segmentSize int64
	for _, record := range records {
		recordSize := int64(len(record) + journalIndexEntrySize)
		if newSegments == 0 || segmentSize+recordSize > j.opts.SegmentBytes {
			newSegments++
			segmentSize = 0
		}
		segmentSize += recordSize
	}
	if size > j.opts.MaxBytes-journalReserve || newSegments > maxJournalSegments {
		return errors.New("accounting batch exceeds journal capacity")
	}
	retired := j.retire(state, now, size, newSegments)
	if retired {
		if _, err := j.saveState(*state); err != nil {
			return err
		}
	}
	stale, err := j.cleanStorage(ctx, *state, maintain)
	if err != nil {
		return err
	}
	for _, writer := range stale {
		gaps = append(gaps, ReplayGap{Reason: "unclean_shutdown", From: writer.at, To: now})
	}
	cutoff := now.Add(-j.opts.Retention)
	gapCount := len(state.Gaps)
	state.Gaps = removeExpiredGaps(state.Gaps, cutoff)
	expiredGaps := len(state.Gaps) != gapCount
	for _, gap := range gaps {
		gap.LastDurablePosition = state.Head
		state.Gaps = addReplayGap(state.Gaps, gap)
	}
	if len(records) != 0 {
		if err := j.writeRecords(ctx, state, records, now); err != nil {
			return err
		}
	}
	// The atomic state replacement publishes the synced record and index prefixes together.
	if len(records) != 0 || len(gaps) != 0 || expiredGaps {
		published, err := j.saveState(*state)
		if err != nil {
			if published {
				return errors.Join(ErrJournalCommitUncertain, err)
			}
			return err
		}
	}
	j.oldest.Store(state.Floor + 1)
	for _, writer := range stale {
		_ = os.Remove(writer.path)
	}
	return nil
}

func (j *Journal) retire(state *journalState, now time.Time, incoming int64, newSegments int) bool {
	var bytes int64
	for _, segment := range state.Segments {
		bytes += segment.totalSize()
	}
	cutoff := now.Add(-j.opts.Retention)
	retired := 0
	for _, segment := range state.Segments {
		if bytes+incoming <= j.opts.MaxBytes-journalReserve &&
			len(state.Segments)-retired+newSegments <= maxJournalSegments && !segment.LastAt.Before(cutoff) {
			break
		}
		state.Floor = segment.Last
		state.FloorAt = segment.LastAt
		bytes -= segment.totalSize()
		retired++
	}
	state.Segments = state.Segments[retired:]
	return retired != 0
}

func (j *Journal) encodeBatch(batch []queuedEvent, commitAt time.Time) ([][]byte, int64, error) {
	records := make([][]byte, 0, len(batch))
	var size int64
	for _, item := range batch {
		var event Event
		if err := json.Unmarshal(item.data, &event); err != nil {
			return nil, 0, err
		}
		event.SourceID = j.identity.SourceID
		event.ID = "evt_" + rand.Text()
		event.CommittedAt = commitAt
		record, err := json.Marshal(event)
		if err != nil || len(record) > maxJournalEventBytes {
			return nil, 0, errors.New("invalid accounting record")
		}
		records = append(records, record)
		size += int64(len(record) + journalIndexEntrySize)
	}
	return records, size, nil
}

func (j *Journal) writeRecords(ctx context.Context, state *journalState, records [][]byte, now time.Time) error {
	for len(records) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		last := len(state.Segments) - 1
		if last < 0 || j.shouldRotate(state.Segments[last], now, len(records[0])) {
			state.Segments = append(state.Segments, journalSegment{First: state.Head + 1, Last: state.Head, FirstAt: now})
			last++
		}
		segment := &state.Segments[last]
		var count int
		var dataSize int64
		for _, record := range records {
			size := int64(len(record))
			if segment.totalSize()+dataSize+size+int64(count+1)*journalIndexEntrySize > j.opts.SegmentBytes {
				break
			}
			dataSize += size
			count++
		}
		if count == 0 {
			return errors.New("accounting record exceeds segment capacity")
		}
		if err := j.appendRecords(*segment, records[:count], dataSize); err != nil {
			return err
		}
		state.Head += uint64(count)
		state.HeadAt = now
		segment.Size += dataSize
		segment.Last = state.Head
		segment.LastAt = now
		records = records[count:]
	}
	return nil
}

func (j *Journal) shouldRotate(segment journalSegment, now time.Time, nextSize int) bool {
	return segment.totalSize()+int64(nextSize+journalIndexEntrySize) > j.opts.SegmentBytes ||
		!now.Before(segment.FirstAt.Add(min(24*time.Hour, j.opts.Retention)))
}

func (j *Journal) appendRecords(segment journalSegment, records [][]byte, dataSize int64) error {
	path := filepath.Join(j.dir, segment.filename())
	data := make([]byte, 0, dataSize)
	index := make([]byte, 0, len(records)*journalIndexEntrySize)
	for _, record := range records {
		data = append(data, record...)
		index = binary.BigEndian.AppendUint64(index, uint64(segment.Size)+uint64(len(data)))
		index = binary.BigEndian.AppendUint32(index, crc32.ChecksumIEEE(record))
	}
	if err := writeJournalPart(path+".data", segment.Size, data); err != nil {
		return err
	}
	return writeJournalPart(path+".index", segment.indexSize(), index)
}

func writeJournalPart(path string, offset int64, data []byte) error {
	flags := os.O_WRONLY
	if offset == 0 {
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err == nil && info.Size() < offset {
		err = errors.New("committed accounting segment was truncated")
	}
	if err == nil {
		_, err = file.WriteAt(data, offset)
	}
	if err == nil {
		err = file.Truncate(offset + int64(len(data)))
	}
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

type staleWriter struct {
	path string
	at   time.Time
}

func (j *Journal) cleanStorage(ctx context.Context, state journalState, maintain bool) ([]staleWriter, error) {
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return nil, err
	}
	parts := make(map[string]int64, 2*len(state.Segments))
	for i, segment := range state.Segments {
		var dataSize, indexSize int64
		if i == len(state.Segments)-1 {
			dataSize, indexSize = segment.Size, segment.indexSize()
		}
		parts[segment.filename()+".data"] = dataSize
		parts[segment.filename()+".index"] = indexSize
	}
	var stale []staleWriter
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		path := filepath.Join(j.dir, name)
		switch {
		case isSegmentPart(name):
			size, committed := parts[name]
			if !committed {
				if err := os.Remove(path); err != nil {
					return nil, err
				}
				continue
			}
			delete(parts, name)
			if size == 0 {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return nil, err
			}
			if info.Size() < size {
				return nil, fmt.Errorf("accounting segment %s is truncated", name)
			}
			if info.Size() > size {
				if err := os.Truncate(path, size); err != nil {
					return nil, err
				}
			}
		case maintain && strings.HasPrefix(name, "writer-"):
			if j.writer != nil && path == j.writer.Name() {
				continue
			}
			writer, err := inspectWriter(path)
			if err != nil {
				return nil, err
			}
			if writer != nil {
				stale = append(stale, *writer)
			}
		}
	}
	if len(parts) != 0 {
		return nil, errors.New("committed accounting segment is missing")
	}
	return stale, nil
}

func inspectWriter(path string) (*staleWriter, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	err = tryJournalFileLock(file)
	if errors.Is(err, errJournalLocked) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return &staleWriter{path: path, at: info.ModTime().UTC()}, nil
}

func isSegmentPart(name string) bool {
	base, ok := strings.CutPrefix(name, "segment-")
	if !ok {
		return false
	}
	position, suffix, ok := strings.Cut(base, ".")
	if !ok || (suffix != "index" && suffix != "data") {
		return false
	}
	first, err := strconv.ParseUint(position, 10, 64)
	return err == nil && first > 0
}
