package scan

import (
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func openRootIdentity(absolute string) (*os.File, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, absolute, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, openError(err)
	}
	return os.NewFile(uintptr(fd), absolute), nil
}

func machineIdentity() (string, error) {
	value, err := os.ReadFile("/etc/machine-id")
	if os.IsNotExist(err) {
		value, err = os.ReadFile("/var/lib/dbus/machine-id")
	}
	return strings.TrimSpace(string(value)), err
}
