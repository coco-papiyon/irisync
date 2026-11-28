package scan

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var ErrTargetExists = errors.New("transfer destination already exists or collides")
var ErrOwnership = errors.New("transfer artifact ownership could not be established")

// Target pins the parent and root used for all mutations of one destination.
type Target struct {
	root, parent             *os.File
	parents                  []*os.File
	absolute, relative, name string
}

func openTransferRoot(root, path string) (string, *os.File, error) {
	if !filepath.IsAbs(root) {
		return "", nil, errors.New("transfer root must be absolute")
	}
	for _, part := range strings.Split(filepath.ToSlash(root), "/") {
		if part == ".." {
			return "", nil, errors.New("invalid transfer root")
		}
	}
	if err := ValidateRelativePath(path); err != nil {
		return "", nil, err
	}
	for _, part := range strings.Split(path, "/") {
		if IsManagedName(part) {
			return "", nil, errors.New("reserved transfer path")
		}
	}
	absolute, err := absoluteRoot(root)
	if err != nil {
		return "", nil, err
	}
	f, err := openRoot(absolute)
	return absolute, f, err
}

// OpenTarget never follows links and creates parents only when requested.
// The caller must persist its controller-side attempt before requesting creation.
func OpenTarget(root, path string, create bool) (_ *Target, retErr error) {
	absolute, f, err := openTransferRoot(root, path)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(path, "/")
	t := &Target{root: f, parent: f, absolute: absolute, name: parts[len(parts)-1], relative: strings.Join(parts[:len(parts)-1], "/")}
	defer func() {
		if retErr != nil {
			t.Close()
		}
	}()
	if err := validateTransferVolume(f, absolute); err != nil {
		return nil, err
	}
	for _, part := range parts[:len(parts)-1] {
		exact, err := targetName(t.parent, part)
		if err != nil {
			return nil, err
		}
		child, err := targetDir(t.parent, part, false)
		if err == nil && !exact {
			child.Close()
			return nil, ErrTargetExists
		}
		if errors.Is(err, fs.ErrNotExist) && create {
			if err := preflightDirectorySync(t.parent); err != nil {
				return nil, err
			}
			child, err = targetDir(t.parent, part, true)
			if err == nil {
				t.parents = append(t.parents, child)
				if err = checkTargetName(t.parent, part, false); err != nil {
					return nil, err
				}
				if err = t.flush(t.parent); err != nil {
					return nil, err
				}
				t.parent = child
				continue
			}
		}
		if err != nil {
			return nil, err
		}
		t.parents = append(t.parents, child)
		t.parent = child
	}
	if err := t.recheck(); err != nil {
		return nil, err
	}
	if err := preflightDirectorySync(t.parent); err != nil {
		return nil, err
	}
	return t, nil
}

func (t *Target) Close() {
	for i := len(t.parents) - 1; i >= 0; i-- {
		_ = t.parents[i].Close()
	}
	_ = t.root.Close()
}

func (t *Target) flush(dir *os.File) error {
	return syncTargetDirectory(dir)
}

func sameHandle(a, b *os.File) bool {
	ai, ae := a.Stat()
	bi, be := b.Stat()
	return ae == nil && be == nil && os.SameFile(ai, bi)
}

func (t *Target) recheck() error {
	r, err := openRoot(t.absolute)
	if err != nil {
		return err
	}
	defer r.Close()
	if !sameHandle(r, t.root) {
		return errEntryChanged
	}
	if t.relative != "" {
		current, err := openEntry(r, t.relative)
		if err != nil {
			return err
		}
		defer current.Close()
		if !sameHandle(current, t.parent) {
			return errEntryChanged
		}
	}
	return nil
}

func checkTargetName(parent *os.File, name string, absent bool) error {
	exact, err := targetName(parent, name)
	if err == nil && absent && exact {
		return ErrTargetExists
	}
	return err
}

func targetName(parent *os.File, name string) (bool, error) {
	dir, err := targetDir(parent, ".", false)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	before, err := captureSnapshot(dir)
	if err != nil {
		return false, err
	}
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return false, err
	}
	exact := false
	for _, existing := range names {
		if existing == name {
			exact = true
			break
		}
	}
	if !exact {
		names = append(names, name)
	}
	collisions, err := collidingNames(names)
	if err != nil {
		return false, err
	}
	if collisions[name] {
		return false, ErrTargetExists
	}
	after, err := captureSnapshot(dir)
	if err != nil {
		return false, err
	}
	if !sameSnapshot(before, after) {
		return false, errEntryChanged
	}
	return exact, nil
}

func (t *Target) Absent() error {
	if err := t.recheck(); err != nil {
		return err
	}
	if err := checkTargetName(t.parent, t.name, true); err != nil {
		return err
	}
	f, err := openRelative(t.parent, t.name)
	if f != nil {
		f.Close()
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return ErrTargetExists
}

func validArtifact(name string) bool {
	return !strings.Contains(name, "/") && ValidateRelativePath(name) == nil && IsTransferReservedName(name)
}

func (t *Target) Identities() (string, string, error) {
	root, err := transferIdentity(t.root)
	if err != nil {
		return "", "", err
	}
	parent, err := transferIdentity(t.parent)
	return root, parent, err
}

func (t *Target) Create(name string) (*os.File, error) {
	if err := t.Absent(); err != nil {
		return nil, err
	}
	return t.CreateStaging(name)
}

// CreateStaging writes only a reserved temporary name. It is also used
// while an existing destination is still in place.
func (t *Target) CreateStaging(name string) (*os.File, error) {
	if !validArtifact(name) {
		return nil, ErrOwnership
	}
	if err := t.recheck(); err != nil {
		return nil, err
	}
	if err := checkTargetName(t.parent, name, true); err != nil {
		return nil, err
	}
	return targetCreate(t.parent, name)
}

func (t *Target) VerifyTemp(ctx context.Context, f *os.File, expected File) error {
	if err := targetSetTime(f, expected.ModTime); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return verifyTransferFile(ctx, f, expected)
}

func verifyTransferFile(ctx context.Context, f *os.File, expected File) error {
	before, err := captureSnapshot(f)
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() || before.Size() != expected.Size || !before.ModTime().Equal(expected.ModTime) {
		return errEntryChanged
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(h, contextReader{ctx: ctx, file: f})
	if err != nil {
		return err
	}
	after, err := captureSnapshot(f)
	if err != nil {
		return err
	}
	if n != expected.Size || [32]byte(h.Sum(nil)) != expected.SHA256 || !sameSnapshot(before, after) {
		return errEntryChanged
	}
	return nil
}

// Link keeps the actual staged inode alive across a lost publication reply.
func (t *Target) Link(f *os.File, temp, proof string) (string, error) {
	if !validArtifact(temp) || !validArtifact(proof) {
		return "", ErrOwnership
	}
	if err := t.recheck(); err != nil {
		return "", err
	}
	if err := checkTargetName(t.parent, proof, true); err != nil {
		return "", err
	}
	if err := targetLink(t.parent, f, temp, proof); err != nil {
		return "", err
	}
	link, err := targetOpenArtifact(t.parent, proof)
	if err != nil {
		return "", err
	}
	defer link.Close()
	if !sameHandle(f, link) {
		return "", ErrOwnership
	}
	if err = t.flush(t.parent); err != nil {
		return "", err
	}
	return transferIdentity(link)
}

func (t *Target) Publish(f *os.File, temp string) error {
	if !validArtifact(temp) {
		return ErrOwnership
	}
	if err := t.Absent(); err != nil {
		return err
	}
	live, err := targetOpenArtifact(t.parent, temp)
	if err != nil {
		return err
	}
	owned := sameHandle(f, live)
	live.Close()
	if !owned {
		return ErrOwnership
	}
	if err := targetRename(t.parent, f, temp, t.name); err != nil {
		return err
	}
	return t.flush(t.parent)
}

// VerifyPublished checks actual identity, contents, metadata and durability.
func (t *Target) VerifyPublished(ctx context.Context, proof, identity string, expected File) error {
	if !validArtifact(proof) || identity == "" {
		return ErrOwnership
	}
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
	link, err := targetOpenArtifact(t.parent, proof)
	if err != nil {
		return errors.Join(ErrOwnership, err)
	}
	defer link.Close()
	named, err := targetOpenArtifact(t.parent, t.name)
	if err != nil {
		return err
	}
	defer named.Close()
	id, err := transferIdentity(link)
	if err != nil {
		return err
	}
	if id != identity || !sameHandle(link, named) {
		return ErrOwnership
	}
	if err := verifyTransferFile(ctx, named, expected); err != nil {
		return err
	}
	again, err := targetOpenArtifact(t.parent, t.name)
	if err != nil {
		return err
	}
	defer again.Close()
	if !sameHandle(named, again) {
		return ErrOwnership
	}
	if err := t.recheck(); err != nil {
		return err
	}
	return t.flush(t.parent)
}

func ArtifactIdentity(f *os.File) (string, error) { return transferIdentity(f) }

func (t *Target) Remove(name, identity string) error {
	return t.removeFrom(t.parent, name, identity)
}

func (t *Target) removeFrom(dir *os.File, name, identity string) error {
	if !validArtifact(name) {
		return ErrOwnership
	}
	f, err := targetOpenArtifact(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	id, err := transferIdentity(f)
	if err != nil {
		return err
	}
	if identity == "" || id != identity {
		return ErrOwnership
	}
	if err := targetRemove(dir, f, name); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := confirmTargetRemoval(dir, name); err != nil {
		return err
	}
	return t.flush(dir)
}

func (t *Target) ModTime(at time.Time) time.Time { return transferModTime(at.UTC()) }
