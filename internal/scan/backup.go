package scan

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
)

const BackupDirectory = ".sync-conflicts"
const BackupMarker = "identity"
const BackupLock = "writer.lock"

var ErrBackupPolicy = errors.New("backup directory or writer coordination is not configured")

// BackupPolicy is local trusted configuration. Token must match the marker
// installed by the operator when provisioning the protected backup directory.
type BackupPolicy struct {
	Token       string `json:"token"`
	Cooperative bool   `json:"cooperative"`
}

type BackupArea struct {
	target *Target
	folder *os.File
	lock   *os.File
}

func (t *Target) OpenBackup(policy BackupPolicy, mutating bool) (_ *BackupArea, retErr error) {
	if policy.Token == "" || len(policy.Token) > 256 || strings.TrimSpace(policy.Token) != policy.Token {
		return nil, ErrBackupPolicy
	}
	exact, err := targetName(t.root, BackupDirectory)
	if err != nil {
		return nil, err
	}
	if !exact {
		return nil, ErrBackupPolicy
	}
	dir, err := targetDir(t.root, BackupDirectory, false)
	if err != nil {
		return nil, err
	}
	area := &BackupArea{target: t, folder: dir}
	defer func() {
		if retErr != nil {
			area.Close()
		}
	}()
	if err := area.recheck(); err != nil {
		return nil, err
	}
	marker, err := openRelative(dir, BackupMarker)
	if err != nil {
		return nil, err
	}
	defer marker.Close()
	info, err := marker.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 257 {
		return nil, ErrBackupPolicy
	}
	content, err := io.ReadAll(io.LimitReader(marker, 258))
	if err != nil {
		return nil, err
	}
	if strings.TrimSuffix(string(content), "\n") != policy.Token {
		return nil, ErrBackupPolicy
	}
	if mutating {
		if err := preflightDirectorySync(dir); err != nil {
			return nil, err
		}
		area.lock, err = lockBackupWriters(dir, policy.Cooperative)
		if err != nil {
			return nil, err
		}
	}
	return area, nil
}

func (a *BackupArea) Close() {
	if a.lock != nil {
		_ = a.lock.Close()
	}
	_ = a.folder.Close()
}

func (a *BackupArea) recheck() error {
	if err := a.target.recheck(); err != nil {
		return err
	}
	current, err := targetDir(a.target.root, BackupDirectory, false)
	if err != nil {
		return err
	}
	defer current.Close()
	if !sameHandle(current, a.folder) {
		return ErrOwnership
	}
	return nil
}

// Existing pins and checks the exact file before it can be backed up or moved.
func (t *Target) Existing(ctx context.Context, expected File) (*os.File, error) {
	if err := t.recheck(); err != nil {
		return nil, err
	}
	exact, err := targetName(t.parent, t.name)
	if err != nil {
		return nil, err
	}
	if !exact {
		return nil, ErrOwnership
	}
	file, err := openGuardedExisting(t.parent, t.name)
	if err != nil {
		return nil, err
	}
	if err := verifyTransferFile(ctx, file, expected); err != nil {
		file.Close()
		return nil, err
	}
	if err := t.checkExisting(file); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (t *Target) checkExisting(file *os.File) error {
	if err := t.recheck(); err != nil {
		return err
	}
	exact, err := targetName(t.parent, t.name)
	if err != nil {
		return err
	}
	if !exact {
		return ErrOwnership
	}
	named, err := targetOpenArtifact(t.parent, t.name)
	if err != nil {
		return err
	}
	defer named.Close()
	if !sameHandle(named, file) {
		return ErrOwnership
	}
	return nil
}

func (a *BackupArea) Create(ctx context.Context, name string, old *os.File, expected File, record func(string) error) error {
	if !validArtifact(name) {
		return ErrOwnership
	}
	if err := a.recheck(); err != nil {
		return err
	}
	if err := checkTargetName(a.folder, name, true); err != nil {
		return err
	}
	f, err := targetCreate(a.folder, name)
	if err != nil {
		return err
	}
	defer f.Close()
	id, err := ArtifactIdentity(f)
	if err != nil {
		return err
	}
	if err := record(id); err != nil {
		return err
	}
	if _, err := old.Seek(0, io.SeekStart); err != nil {
		return err
	}
	n, err := io.CopyN(f, contextReader{ctx: ctx, file: old}, expected.Size)
	if err != nil || n != expected.Size {
		return errors.Join(err, errEntryChanged)
	}
	if err := a.target.VerifyTemp(ctx, f, expected); err != nil {
		return err
	}
	if err := a.target.flush(a.folder); err != nil {
		return err
	}
	return a.target.checkExisting(old)
}

func (a *BackupArea) Verify(ctx context.Context, name, id string, expected File) error {
	if err := a.recheck(); err != nil {
		return err
	}
	return verifyOwnedArtifact(ctx, a.folder, name, id, expected)
}

func (a *BackupArea) Identity() (string, error) { return ArtifactIdentity(a.folder) }

func (a *BackupArea) RemovePartial(name, id string) error {
	if err := a.recheck(); err != nil {
		return err
	}
	return a.target.removeFrom(a.folder, name, id)
}

func (t *Target) VerifyMoved(ctx context.Context, name, id string, expected File) error {
	return verifyOwnedArtifact(ctx, t.parent, name, id, expected)
}

func verifyOwnedArtifact(ctx context.Context, dir *os.File, name, id string, expected File) error {
	if !validArtifact(name) || id == "" {
		return ErrOwnership
	}
	f, err := targetOpenArtifact(dir, name)
	if err != nil {
		return err
	}
	defer f.Close()
	actual, err := ArtifactIdentity(f)
	if err != nil {
		return err
	}
	if actual != id {
		return ErrOwnership
	}
	if err := verifyTransferFile(ctx, f, expected); err != nil {
		return err
	}
	again, err := targetOpenArtifact(dir, name)
	if err != nil {
		return err
	}
	defer again.Close()
	if !sameHandle(f, again) {
		return ErrOwnership
	}
	return nil
}

func (t *Target) MoveExisting(ctx context.Context, file *os.File, name string, expected File) error {
	if !validArtifact(name) {
		return ErrOwnership
	}
	if err := checkTargetName(t.parent, name, true); err != nil {
		return err
	}
	if err := verifyTransferFile(ctx, file, expected); err != nil {
		return err
	}
	if err := t.checkExisting(file); err != nil {
		return err
	}
	if err := targetRename(t.parent, file, t.name, name); err != nil {
		return err
	}
	return t.flush(t.parent)
}

func (t *Target) SyncParent() error {
	if err := t.recheck(); err != nil {
		return err
	}
	return t.flush(t.parent)
}

// RestoreMoved is only called with the receiver's writer exclusion held.
// A concurrent entry at the original name is never replaced.
func (t *Target) RestoreMoved(ctx context.Context, name, id string, expected File) error {
	if !validArtifact(name) || id == "" {
		return ErrOwnership
	}
	if err := t.Absent(); err != nil {
		return err
	}
	old, err := openGuardedExisting(t.parent, name)
	if err != nil {
		return err
	}
	defer old.Close()
	actual, err := ArtifactIdentity(old)
	if err != nil {
		return err
	}
	if actual != id {
		return ErrOwnership
	}
	if err := verifyTransferFile(ctx, old, expected); err != nil {
		return err
	}
	if err := t.Absent(); err != nil {
		return err
	}
	if err := targetRename(t.parent, old, name, t.name); err != nil {
		return err
	}
	if err := t.checkExisting(old); err != nil {
		return err
	}
	return t.flush(t.parent)
}

// MissingArtifact distinguishes a missing entry from an ownership or I/O error.
func (t *Target) MissingArtifact(name string) (bool, error) {
	if !validArtifact(name) {
		return false, ErrOwnership
	}
	f, err := targetOpenArtifact(t.parent, name)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, f.Close()
}
