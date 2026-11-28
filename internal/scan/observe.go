package scan

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"
)

// Observation describes one exact path. Errors are never evidence of absence.
type Observation struct {
	RootID    string
	File      *File
	Other     bool
	Precision time.Duration
}

func Observe(ctx context.Context, root, path string) (Observation, error) {
	absolute, f, err := openTransferRoot(root, path)
	if err != nil {
		return Observation{}, err
	}
	defer f.Close()
	id, err := transferIdentity(f)
	if err != nil {
		return Observation{}, err
	}
	out := Observation{RootID: id, Precision: transferPrecision}
	parts := strings.Split(path, "/")
	parent := f
	for i, part := range parts {
		if err := ctx.Err(); err != nil {
			return Observation{}, err
		}
		exact, err := targetName(parent, part)
		if err != nil {
			return Observation{}, err
		}
		prefix := strings.Join(parts[:i+1], "/")
		entry, err := openEntry(f, prefix)
		if errors.Is(err, fs.ErrNotExist) {
			return out, checkTargetName(parent, part, true)
		}
		if err != nil {
			return Observation{}, err
		}
		defer entry.Close()
		if !exact {
			return Observation{}, ErrTargetExists
		}
		before, err := captureSnapshot(entry)
		if err != nil {
			return Observation{}, err
		}
		if i != len(parts)-1 {
			if !before.IsDir() {
				out.Other = true
				return out, nil
			}
			parent = entry
			continue
		}
		if !before.Mode().IsRegular() {
			out.Other = true
			return out, nil
		}
		digest := sha256.New()
		n, err := io.Copy(digest, contextReader{ctx: ctx, file: entry})
		if err != nil {
			return Observation{}, err
		}
		if err := unchanged(entry, before, func() (*os.File, error) { return openEntry(f, path) }); err != nil {
			return Observation{}, err
		}
		namedRoot, err := openRoot(absolute)
		if err != nil {
			return Observation{}, err
		}
		defer namedRoot.Close()
		if !sameHandle(f, namedRoot) {
			return Observation{}, errEntryChanged
		}
		out.File = &File{Path: path, Size: n, SHA256: [32]byte(digest.Sum(nil)), ModTime: before.ModTime().UTC()}
		return out, nil
	}
	return Observation{}, errEntryChanged
}
