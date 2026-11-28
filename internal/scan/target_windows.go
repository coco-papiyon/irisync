package scan

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const transferShare = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

func validateTransferVolume(root *os.File, path string) error {
	drive := filepath.VolumeName(path)
	if len(drive) != 2 {
		return errors.New("transfer requires a local NTFS volume")
	}
	mount, _ := windows.UTF16PtrFromString(drive + "\\")
	if windows.GetDriveType(mount) != windows.DRIVE_FIXED {
		return errors.New("transfer requires a fixed local volume")
	}
	var name [32]uint16
	var serial uint32
	if err := windows.GetVolumeInformationByHandle(windows.Handle(root.Fd()), nil, 0, &serial, nil, nil, &name[0], uint32(len(name))); err != nil {
		return err
	}
	if windows.UTF16ToString(name[:]) != "NTFS" {
		return errors.New("transfer requires NTFS")
	}
	var guid [128]uint16
	if err := windows.GetVolumeNameForVolumeMountPoint(mount, &guid[0], uint32(len(guid))); err != nil {
		return err
	}
	volumeName := strings.TrimSuffix(windows.UTF16ToString(guid[:]), "\\")
	final, err := transferFinalPath(root)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(strings.ToUpper(final), strings.ToUpper(volumeName+"\\")) {
		return errors.New("transfer root is on another volume")
	}
	return nil
}

func transferFinalPath(file *os.File) (string, error) {
	var buffer [32768]uint16
	const volumeNameGUID = 1
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buffer[0], uint32(len(buffer)), volumeNameGUID)
	if err != nil {
		return "", err
	}
	if n == 0 || n >= uint32(len(buffer)) {
		return "", errors.New("transfer path exceeds Windows limit")
	}
	return windows.UTF16ToString(buffer[:n]), nil
}

func preflightDirectorySync(dir *os.File) error { return syncTargetDirectory(dir) }

func syncTargetDirectory(dir *os.File) error {
	// The pinned lookup handles only need read access. Reopen the name
	// solely for flushing and compare identities before using the handle.
	// No mutation uses the name returned by GetFinalPathNameByHandle.
	path, err := transferFinalPath(dir)
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, transferShare, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_WRITE_THROUGH, 0)
	if err != nil {
		return err
	}
	writable, err := checkedWindowsFile(h, path, true)
	if err != nil {
		return err
	}
	defer writable.Close()
	if !sameHandle(dir, writable) {
		return ErrOwnership
	}
	return writable.Sync()
}

func confirmTargetRemoval(dir *os.File, name string) error {
	f, err := targetOpenArtifact(dir, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	f.Close()
	return ErrOwnership
}

func transferOpen(parent *os.File, name string, access, disposition, options, share uint32) (*os.File, error) {
	wide, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	attr := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(parent.Fd()), ObjectName: wide, Attributes: windows.OBJ_DONT_REPARSE | windows.OBJ_CASE_INSENSITIVE}
	attr.Length = uint32(unsafe.Sizeof(attr))
	var h windows.Handle
	var status windows.IO_STATUS_BLOCK
	createOptions := options | windows.FILE_SYNCHRONOUS_IO_NONALERT
	if options&windows.FILE_DIRECTORY_FILE == 0 || disposition != windows.FILE_CREATE {
		createOptions |= windows.FILE_OPEN_REPARSE_POINT
	}
	err = windows.NtCreateFile(&h, access, &attr, &status, nil, 0, share, disposition, createOptions, 0, 0)
	if err != nil {
		return nil, transferWindowsError(err)
	}
	return checkedWindowsFile(h, name, options&windows.FILE_DIRECTORY_FILE != 0)
}

func transferWindowsError(err error) error {
	if errors.Is(err, windows.STATUS_REPARSE_POINT_ENCOUNTERED) {
		return errExcluded
	}
	if errors.Is(err, windows.STATUS_OBJECT_NAME_COLLISION) {
		return ErrTargetExists
	}
	if code, ok := err.(windows.NTStatus); ok {
		return code.Errno()
	}
	return err
}

func targetDir(parent *os.File, name string, create bool) (*os.File, error) {
	if name == "." {
		process := windows.CurrentProcess()
		var h windows.Handle
		if err := windows.DuplicateHandle(process, windows.Handle(parent.Fd()), process, &h, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return nil, err
		}
		// A fresh os.File starts its Windows directory query with a restart.
		return checkedWindowsFile(h, name, true)
	}
	disposition := uint32(windows.FILE_OPEN)
	options := uint32(windows.FILE_DIRECTORY_FILE)
	if create {
		disposition = windows.FILE_CREATE
		options |= windows.FILE_WRITE_THROUGH
	}
	return transferOpen(parent, name, windows.FILE_GENERIC_READ, disposition, options,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
}

func targetCreate(parent *os.File, name string) (*os.File, error) {
	return transferOpen(parent, name, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_WRITE|windows.DELETE,
		windows.FILE_CREATE, windows.FILE_NON_DIRECTORY_FILE|windows.FILE_WRITE_THROUGH, transferShare)
}

func targetOpenArtifact(parent *os.File, name string) (*os.File, error) {
	return transferOpen(parent, name, windows.FILE_GENERIC_READ, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE, transferShare)
}

func setTargetName(parent, f *os.File, name string, class uint32) error {
	wide, err := windows.UTF16FromString(name)
	if err != nil {
		return err
	}
	type nameInfo struct {
		flags  uint32
		root   windows.Handle
		length uint32
		name   uint16
	}
	var layout nameInfo
	offset := int(unsafe.Offsetof(layout.name))
	buf := make([]byte, max(int(unsafe.Sizeof(layout)), offset+2*(len(wide)-1)))
	info := (*nameInfo)(unsafe.Pointer(&buf[0]))
	info.root = windows.Handle(parent.Fd())
	info.length = uint32(2 * (len(wide) - 1))
	for i, c := range wide[:len(wide)-1] {
		binary.LittleEndian.PutUint16(buf[offset+2*i:], c)
	}
	var status windows.IO_STATUS_BLOCK
	return transferWindowsError(windows.NtSetInformationFile(windows.Handle(f.Fd()), &status, &buf[0], uint32(len(buf)), class))
}

func targetLink(parent, f *os.File, _, proof string) error {
	const fileLinkInformation = 11 // FILE_INFORMATION_CLASS, legacy no-replace layout.
	return setTargetName(parent, f, proof, fileLinkInformation)
}

func targetRename(parent, f *os.File, _, name string) error {
	return setTargetName(parent, f, name, windows.FileRenameInformation)
}

func targetRemove(parent, f *os.File, name string) error {
	named, err := transferOpen(parent, name, windows.FILE_GENERIC_READ|windows.DELETE, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE|windows.FILE_WRITE_THROUGH, transferShare)
	if err != nil {
		return err
	}
	defer named.Close()
	if !sameHandle(f, named) {
		return ErrOwnership
	}
	var status windows.IO_STATUS_BLOCK
	remove := byte(1)
	return transferWindowsError(windows.NtSetInformationFile(windows.Handle(named.Fd()), &status, &remove, 1, windows.FileDispositionInformation))
}

func transferIdentity(f *os.File) (string, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x:%08x%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow), nil
}

const transferPrecision = 100 * time.Nanosecond

func transferModTime(at time.Time) time.Time { return at.Truncate(transferPrecision) }
func targetSetTime(f *os.File, at time.Time) error {
	const epochOffset = 11644473600
	sec := at.Unix()
	if sec < -epochOffset || at.Year() > 9999 {
		return errors.New("mtime is outside NTFS range")
	}
	ticks := uint64(sec+epochOffset)*10000000 + uint64(at.Nanosecond()/100)
	stamp := windows.Filetime{LowDateTime: uint32(ticks), HighDateTime: uint32(ticks >> 32)}
	return windows.SetFileTime(windows.Handle(f.Fd()), nil, nil, &stamp)
}
