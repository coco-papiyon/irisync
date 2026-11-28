package scan

import (
	"os"

	"golang.org/x/sys/unix"
)

func openGuardedExisting(dir *os.File, name string) (*os.File, error) {
	return openRelative(dir, name)
}

func lockBackupWriters(dir *os.File, cooperative bool) (*os.File, error) {
	if !cooperative {
		return nil, ErrBackupPolicy
	}
	lock, err := openRelative(dir, BackupLock)
	if err != nil {
		return nil, err
	}
	info, err := lock.Stat()
	if err != nil || !info.Mode().IsRegular() {
		lock.Close()
		return nil, ErrBackupPolicy
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}
