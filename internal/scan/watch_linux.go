package scan

import (
	"github.com/fsnotify/fsnotify"
	"os"
)

type treeNotifier struct{ *fsnotify.Watcher }

func newTreeNotifier() (*treeNotifier, error) {
	w, err := fsnotify.NewBufferedWatcher(512)
	if err != nil {
		return nil, err
	}
	return &treeNotifier{w}, nil
}

func (n *treeNotifier) events() <-chan fsnotify.Event { return n.Events }
func (n *treeNotifier) failures() <-chan error        { return n.Errors }

func openWatchEntry(root *os.File, path string) (*os.File, error) {
	return openEntry(root, path)
}

func watchSharingViolation(error) bool { return false }
