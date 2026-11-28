package scan

import (
	"os"

	"golang.org/x/sys/windows"
)

func openGuardedExisting(dir *os.File, name string) (*os.File, error) {
	return transferOpen(dir, name, windows.FILE_GENERIC_READ|windows.DELETE, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE|windows.FILE_WRITE_THROUGH, windows.FILE_SHARE_READ)
}

func lockBackupWriters(_ *os.File, _ bool) (*os.File, error) { return nil, nil }
