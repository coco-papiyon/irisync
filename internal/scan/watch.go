package scan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
)

var ErrWatchRescan = errors.New("watch lost coverage; a full rescan is required")
var ErrWatchOverflow = errors.New("watch notification buffer overflow")

type Change struct {
	Path    string
	Subtree bool
}

type Watch struct {
	Events   <-chan Change
	Errors   <-chan error
	RootID   string
	Identity RootIdentity
}

type watchedTree struct {
	watcher     *treeNotifier
	absolute    string
	root        *os.File
	filter      Filter
	directories map[string]string
	ignored     map[string]bool
}

const maxWatchedDirectories = 16384
const maxIgnoredEntries = 65536

// WatchRoot registers a validated tree before returning. Events are hints;
// consumers must reobserve them before changing either side.
func WatchRoot(ctx context.Context, rootPath string, filter Filter) (Watch, error) {
	absolute, root, err := watchRoot(rootPath)
	if err != nil {
		return Watch{}, err
	}
	id, err := transferIdentity(root)
	if err != nil {
		root.Close()
		return Watch{}, err
	}
	watcher, err := newTreeNotifier()
	if err != nil {
		root.Close()
		return Watch{}, err
	}
	tree := watchedTree{watcher: watcher, absolute: absolute, root: root, filter: filter,
		directories: make(map[string]string), ignored: make(map[string]bool)}
	if err := tree.register(ctx, ""); err != nil {
		watcher.Close()
		root.Close()
		return Watch{}, errors.Join(ErrWatchRescan, err)
	}
	events := make(chan Change, 256)
	failures := make(chan error, 1)
	go tree.run(ctx, events, failures)
	return Watch{Events: events, Errors: failures, RootID: id}, nil
}

func watchRoot(root string) (string, *os.File, error) {
	// The helper validates the configured root before cleaning it; the final
	// argument is only a portable placeholder and is never opened.
	return openTransferRoot(root, "watch-root")
}

func (t *watchedTree) open(relative string) (*os.File, error) {
	current, err := openRoot(t.absolute)
	if err != nil {
		return nil, err
	}
	if !sameHandle(current, t.root) {
		current.Close()
		return nil, errEntryChanged
	}
	if relative == "" {
		return current, nil
	}
	defer current.Close()
	return openWatchEntry(current, relative)
}

func (t *watchedTree) register(ctx context.Context, relative string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := t.open(relative)
	if err != nil {
		return err
	}
	defer dir.Close()
	id, err := transferIdentity(dir)
	if err != nil {
		return err
	}
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errEntryChanged
	}
	if current, exists := t.directories[relative]; exists {
		if current != id {
			return errEntryChanged
		}
		return nil
	}
	if len(t.directories) >= maxWatchedDirectories {
		return ErrWatchRescan
	}
	absolute := filepath.Join(t.absolute, filepath.FromSlash(relative))
	if err := t.watcher.Add(absolute); err != nil {
		return err
	}
	t.directories[relative] = id
	if err := t.check(relative, id); err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	collisions, err := collidingNames(names)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." || name == ".." {
			continue
		}
		child := name
		if relative != "" {
			child = relative + "/" + name
		}
		if t.filter.Excludes(child) || ValidateRelativePath(child) != nil || collisions[name] {
			continue
		}
		f, err := openWatchEntry(t.root, child)
		if errors.Is(err, errExcluded) {
			if err := t.ignore(child); err != nil {
				return err
			}
			continue
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if watchSharingViolation(err) {
			if entry.IsDir() {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		info, err := f.Stat()
		f.Close()
		if err != nil {
			return err
		}
		if info.IsDir() {
			if err := t.register(ctx, child); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return err
			}
		}
	}
	return t.check(relative, id)
}

func (t *watchedTree) ignore(path string) error {
	if len(t.ignored) >= maxIgnoredEntries && !t.ignored[path] {
		return ErrWatchRescan
	}
	t.ignored[path] = true
	return nil
}

func (t *watchedTree) check(relative, id string) error {
	f, err := t.open(relative)
	if err != nil {
		return err
	}
	defer f.Close()
	named, err := transferIdentity(f)
	if err != nil {
		return err
	}
	if named != id {
		return errEntryChanged
	}
	return nil
}

func (t *watchedTree) checkParent(ctx context.Context, relative, id string) error {
	for i := 0; ; i++ {
		err := t.check(relative, id)
		if !watchSharingViolation(err) || i == 3 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (t *watchedTree) forget(path string) error {
	for dir := range t.directories {
		if dir == path || strings.HasPrefix(dir, path+"/") {
			err := t.watcher.Remove(filepath.Join(t.absolute, filepath.FromSlash(dir)))
			if err != nil && !errors.Is(err, fsnotify.ErrNonExistentWatch) {
				return err
			}
			delete(t.directories, dir)
		}
	}
	for name := range t.ignored {
		if name == path || strings.HasPrefix(name, path+"/") {
			delete(t.ignored, name)
		}
	}
	return nil
}

func (t *watchedTree) change(ctx context.Context, event fsnotify.Event) (Change, error) {
	if !event.Has(fsnotify.Create | fsnotify.Write | fsnotify.Remove | fsnotify.Rename) {
		return Change{}, nil
	}
	rel, err := filepath.Rel(t.absolute, event.Name)
	if err != nil {
		return Change{}, err
	}
	if rel == "." {
		return Change{}, ErrWatchRescan
	}
	path := filepath.ToSlash(rel)
	if ValidateRelativePath(path) != nil || t.filter.Excludes(path) {
		return Change{}, nil
	}
	parent := ""
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		parent = path[:i]
	}
	id, ok := t.directories[parent]
	if !ok {
		return Change{}, nil
	} // A queued event from a directory already removed.
	if err := t.checkParent(ctx, parent, id); err != nil {
		if parent == "" || !errors.Is(err, fs.ErrNotExist) {
			return Change{}, err
		}
		current, rootErr := t.open("")
		if rootErr != nil {
			return Change{}, rootErr
		}
		current.Close()
		if err := t.forget(parent); err != nil {
			return Change{}, err
		}
		return Change{Path: parent, Subtree: true}, nil
	}
	if event.Has(fsnotify.Remove | fsnotify.Rename) {
		if t.ignored[path] {
			delete(t.ignored, path)
			return Change{}, nil
		}
		_, subtree := t.directories[path]
		if subtree {
			if err := t.forget(path); err != nil {
				return Change{}, err
			}
		}
		return Change{Path: path, Subtree: subtree}, nil
	}
	f, err := t.open(path)
	if watchSharingViolation(err) {
		// A writer may deny read sharing until it closes the file. Delivery
		// is a hint; a later inventory decides whether it can be read.
		return Change{Path: path, Subtree: true}, nil
	}
	if errors.Is(err, errExcluded) {
		return Change{}, t.ignore(path)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return Change{Path: path}, nil
	}
	if err != nil {
		return Change{}, err
	}
	info, err := f.Stat()
	var directoryID string
	if err == nil && info.IsDir() {
		directoryID, err = transferIdentity(f)
	}
	f.Close()
	if err != nil {
		return Change{}, err
	}
	delete(t.ignored, path)
	if info.IsDir() {
		if old, exists := t.directories[path]; exists {
			if old == directoryID {
				return Change{}, nil
			}
			// The name now points to a different directory. Remove stale
			// subtree watches before registering the replacement.
			if err := t.forget(path); err != nil {
				return Change{}, err
			}
		}
		if err := t.register(ctx, path); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return Change{}, fmt.Errorf("register changed directory: %w", err)
			}
			if err := t.forget(path); err != nil {
				return Change{}, err
			}
		}
		return Change{Path: path, Subtree: true}, nil
	}
	if !info.Mode().IsRegular() {
		return Change{}, nil
	}
	return Change{Path: path}, nil
}

func (t *watchedTree) run(ctx context.Context, events chan<- Change, failures chan<- error) {
	defer close(events)
	defer close(failures)
	defer t.root.Close()
	defer t.watcher.Close()
	fail := func(err error) {
		if ctx.Err() == nil {
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				err = errors.Join(ErrWatchOverflow, err)
			}
			failures <- errors.Join(ErrWatchRescan, err)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case err, ok := <-t.watcher.failures():
			if !ok {
				err = ErrWatchRescan
			}
			fail(fmt.Errorf("notification backend: %w", err))
			return
		case event, ok := <-t.watcher.events():
			if !ok {
				fail(ErrWatchRescan)
				return
			}
			change, err := t.change(ctx, event)
			if err != nil {
				fail(err)
				return
			}
			if change.Path == "" {
				continue
			}
			select {
			case events <- change:
			case <-ctx.Done():
				return
			default:
				fail(ErrWatchOverflow)
				return
			}
		}
	}
}
