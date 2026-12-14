//go:build windows

package accounting

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func tryJournalFileLock(file *os.File) error {
	err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errJournalLocked
	}
	return err
}

func syncJournalDir(_ string) error {
	// Windows does not expose a directory fsync equivalent.
	return nil
}
