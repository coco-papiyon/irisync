package scan

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Source pins a source file and its root for a single transfer. Call Verify
// after streaming and before authorizing publication at the receiver.
type Source struct {
	file     *os.File
	root     *os.File
	absolute string
	path     string
	before   entrySnapshot
	rootInfo os.FileInfo
	expected File
}

// OpenSource opens a previously observed regular file without following links.
// The caller must also verify the pair's access policy before transferring.
func OpenSource(rootPath, path string, expected File) (*Source, error) {
	if err := ValidateRelativePath(path); err != nil {
		return nil, err
	}
	if expected.Path != path || expected.Size < 0 {
		return nil, errors.New("invalid source observation")
	}
	for _, part := range strings.Split(path, "/") {
		if IsTransferReservedName(part) {
			return nil, errors.New("reserved transfer path")
		}
	}
	if !filepath.IsAbs(rootPath) {
		return nil, errors.New("source root must be absolute")
	}
	for _, part := range strings.Split(filepath.ToSlash(rootPath), "/") {
		if part == ".." {
			return nil, errors.New("source root contains parent component")
		}
	}
	absolute, err := absoluteRoot(rootPath)
	if err != nil {
		return nil, err
	}
	root, err := openRoot(absolute)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat()
	if err != nil {
		root.Close()
		return nil, err
	}
	if err := checkSourceNames(absolute, root, path); err != nil {
		root.Close()
		return nil, err
	}
	file, err := openEntry(root, path)
	if err != nil {
		root.Close()
		return nil, err
	}
	before, err := captureSnapshot(file)
	if err != nil {
		file.Close()
		root.Close()
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Size() != expected.Size || !before.ModTime().Equal(expected.ModTime) {
		file.Close()
		root.Close()
		return nil, errEntryChanged
	}
	return &Source{file: file, root: root, absolute: absolute, path: path, before: before, rootInfo: info, expected: expected}, nil
}

func (s *Source) Read(p []byte) (int, error) { return s.file.Read(p) }

func (s *Source) RootIdentity() (string, error) { return transferIdentity(s.root) }

func (s *Source) Close() error { return errors.Join(s.file.Close(), s.root.Close()) }

// Verify hashes the current named file and checks both the original object and
// the configured root against their identities at open time.
func (s *Source) Verify(ctx context.Context) error {
	root, err := openRoot(s.absolute)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(s.rootInfo, info) {
		return errEntryChanged
	}
	if err := checkSourceNames(s.absolute, root, s.path); err != nil {
		return err
	}
	openCurrent := func() (*os.File, error) { return openEntry(root, s.path) }
	current, err := openCurrent()
	if err != nil {
		return err
	}
	defer current.Close()
	before, err := captureSnapshot(current)
	if err != nil {
		return err
	}
	if !sameSnapshot(s.before, before) {
		return errEntryChanged
	}
	digest := sha256.New()
	size, err := io.Copy(digest, contextReader{ctx: ctx, file: current})
	if err != nil {
		return err
	}
	if size != s.expected.Size || [sha256.Size]byte(digest.Sum(nil)) != s.expected.SHA256 {
		return errEntryChanged
	}
	if err := unchanged(current, before, openCurrent); err != nil {
		return err
	}
	if err := unchanged(s.file, s.before, openCurrent); err != nil {
		return err
	}
	namedRoot, err := openRoot(s.absolute)
	if err != nil {
		return err
	}
	defer namedRoot.Close()
	currentRootInfo, err := namedRoot.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(s.rootInfo, currentRootInfo) {
		return errEntryChanged
	}
	return nil
}

// Check each sibling set using fresh handles, since directory enumeration
// advances the handle's offset. A changed directory invalidates the result.
func checkSourceNames(absolute string, root *os.File, path string) error {
	parent := ""
	for _, name := range strings.Split(path, "/") {
		openParent := func() (*os.File, error) {
			if parent == "" {
				return openRoot(absolute)
			}
			return openEntry(root, parent)
		}
		dir, err := openParent()
		if err != nil {
			return err
		}
		before, err := captureSnapshot(dir)
		if err != nil {
			dir.Close()
			return err
		}
		if !before.IsDir() {
			dir.Close()
			return errEntryChanged
		}
		names, err := dir.Readdirnames(-1)
		if err != nil {
			dir.Close()
			return err
		}
		collisions, err := collidingNames(names)
		if err != nil {
			dir.Close()
			return err
		}
		found := false
		for _, existing := range names {
			if existing == name {
				found = true
				break
			}
		}
		if !found || collisions[name] {
			dir.Close()
			return errEntryChanged
		}
		err = unchanged(dir, before, openParent)
		dir.Close()
		if err != nil {
			return err
		}
		if parent == "" {
			parent = name
		} else {
			parent += "/" + name
		}
	}
	return nil
}
