package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/windows"
)

func openWatchEntry(root *os.File, path string) (*os.File, error) {
	return transferOpen(root, filepath.FromSlash(path), windows.FILE_GENERIC_READ, windows.FILE_OPEN, 0, transferShare)
}

func watchSharingViolation(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

// A separate fsnotify instance per Windows directory keeps paths stable
// across rename and permits closing a watch after its name has disappeared.
// The Windows backend keys watches by file ID and Remove needs a live path.
type treeNotifier struct {
	ctx     context.Context
	cancel  context.CancelFunc
	watches map[string]*directoryWatch
	notices chan fsnotify.Event
	errs    chan error
	wg      sync.WaitGroup
}

type directoryWatch struct {
	w      *fsnotify.Watcher
	cancel context.CancelFunc
}

func newTreeNotifier() (*treeNotifier, error) {
	ctx, cancel := context.WithCancel(context.Background())
	return &treeNotifier{ctx: ctx, cancel: cancel, watches: make(map[string]*directoryWatch),
		notices: make(chan fsnotify.Event, 512), errs: make(chan error, 1)}, nil
}

func (n *treeNotifier) events() <-chan fsnotify.Event { return n.notices }
func (n *treeNotifier) failures() <-chan error        { return n.errs }

func (n *treeNotifier) Add(path string) error {
	const windowsWatchLimit = 1024
	if len(n.watches) >= windowsWatchLimit {
		return ErrWatchRescan
	}
	if n.watches[path] != nil {
		return nil
	}
	w, err := fsnotify.NewBufferedWatcher(16)
	if err != nil {
		return err
	}
	if err := w.Add(path); err != nil {
		w.Close()
		return err
	}
	ctx, cancel := context.WithCancel(n.ctx)
	n.watches[path] = &directoryWatch{w: w, cancel: cancel}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case err, ok := <-w.Errors:
				if !ok {
					err = ErrWatchRescan
				}
				if ctx.Err() == nil {
					n.fail(err)
				}
				return
			case e, ok := <-w.Events:
				if !ok {
					if ctx.Err() == nil {
						n.fail(ErrWatchRescan)
					}
					return
				}
				select {
				case <-ctx.Done():
					return
				case n.notices <- e:
				default:
					n.fail(ErrWatchOverflow)
					return
				}
			}
		}
	}()
	return nil
}

func (n *treeNotifier) fail(err error) {
	select {
	case n.errs <- err:
	default:
	}
}

func (n *treeNotifier) Remove(path string) error {
	w, ok := n.watches[path]
	if !ok {
		return fsnotify.ErrNonExistentWatch
	}
	delete(n.watches, path)
	w.cancel()
	return w.w.Close()
}

func (n *treeNotifier) Close() error {
	n.cancel()
	var err error
	for path := range n.watches {
		err = errors.Join(err, n.Remove(path))
	}
	n.wg.Wait()
	return err
}
