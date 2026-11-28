package scan

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func validateTransferVolume(root *os.File, _ string) error {
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(root.Fd()), &stat); err != nil {
		return err
	}
	if stat.Type != unix.EXT4_SUPER_MAGIC {
		return errors.New("transfer requires local ext4")
	}
	// ext2 and ext3 share ext4's statfs magic. Confirm the mount type.
	var info unix.Statx_t
	if err := unix.Statx(int(root.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &info); err != nil {
		return err
	}
	if info.Mask&unix.STATX_MNT_ID == 0 {
		return errors.New("transfer mount ID unavailable")
	}
	mounts, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	defer mounts.Close()
	mountID := strconv.FormatUint(info.Mnt_id, 10)
	lines := bufio.NewScanner(mounts)
	lines.Buffer(make([]byte, 4096), 1<<20)
	for lines.Scan() {
		id, _, _ := strings.Cut(lines.Text(), " ")
		if id != mountID {
			continue
		}
		_, tail, ok := strings.Cut(lines.Text(), " - ")
		fsType, _, _ := strings.Cut(tail, " ")
		if ok && fsType == "ext4" {
			return nil
		}
		break
	}
	return errors.Join(errors.New("transfer requires a verified ext4 mount"), lines.Err())
}

func preflightDirectorySync(_ *os.File) error         { return nil }
func syncTargetDirectory(dir *os.File) error          { return dir.Sync() }
func confirmTargetRemoval(_ *os.File, _ string) error { return nil }

func targetDir(parent *os.File, name string, create bool) (*os.File, error) {
	if create {
		if err := unix.Mkdirat(int(parent.Fd()), name, 0700); err != nil {
			return nil, err
		}
	}
	fd, err := unix.Openat2(int(parent.Fd()), name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return nil, openError(err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

func targetCreate(parent *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func targetOpenArtifact(parent *os.File, name string) (*os.File, error) {
	return openRelative(parent, name)
}

func targetLink(parent, f *os.File, temp, proof string) error {
	return unix.Linkat(int(parent.Fd()), temp, int(parent.Fd()), proof, 0)
}

func targetRename(parent, f *os.File, temp, name string) error {
	err := unix.Renameat2(int(parent.Fd()), temp, int(parent.Fd()), name, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EEXIST) {
		return ErrTargetExists
	}
	return err
}

func targetRemove(parent, f *os.File, name string) error {
	named, err := targetOpenArtifact(parent, name)
	if err != nil {
		return err
	}
	defer named.Close()
	if !sameHandle(f, named) {
		return ErrOwnership
	}
	return unix.Unlinkat(int(parent.Fd()), name, 0)
}

func transferIdentity(f *os.File) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x:%x", st.Dev, st.Ino), nil
}

const transferPrecision = time.Nanosecond

func transferModTime(at time.Time) time.Time { return at }
func targetSetTime(f *os.File, at time.Time) error {
	ts := unix.Timespec{Sec: at.Unix(), Nsec: int64(at.Nanosecond())}
	return unix.UtimesNanoAt(int(f.Fd()), "", []unix.Timespec{ts, ts}, unix.AT_EMPTY_PATH)
}
