package accounting

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

var errJournalLocked = errors.New("accounting journal is locked")

func lockJournal(ctx context.Context, dir string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(dir, "journal.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			_ = file.Close()
			return nil, err
		}
		err := tryJournalFileLock(file)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, errJournalLocked) {
			_ = file.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
