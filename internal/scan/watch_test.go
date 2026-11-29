package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestWatchTreeChangesAndExclusions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	for _, name := range []string{"existing", "hidden", BackupDirectory} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	filter, err := NewFilter([]string{"hidden", "**/*.tmp"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := WatchRoot(ctx, root, filter)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		for range w.Events {
		}
	}()
	write := func(path string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(path)), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(path string, subtree bool) {
		t.Helper()
		for {
			select {
			case e, ok := <-w.Events:
				if !ok {
					t.Fatal("watch events closed")
				}
				if filter.Excludes(e.Path) {
					t.Fatalf("excluded notification: %q", e.Path)
				}
				if e.Path == path && (!subtree || e.Subtree) {
					return
				}
			case err := <-w.Errors:
				t.Fatalf("watch failed: %v", err)
			case <-ctx.Done():
				t.Fatalf("no notification for %q", path)
			}
		}
	}
	write("hidden/data")
	write(BackupDirectory + "/data")
	write("existing/ignore.tmp")
	write("existing/file")
	wait("existing/file", false)
	if err := os.Mkdir(filepath.Join(root, "new"), 0700); err != nil {
		t.Fatal(err)
	}
	wait("new", true)
	write("new/file")
	wait("new/file", false)
	from, to := filepath.Join(root, "new"), filepath.Join(root, "moved")
	renameDeadline := time.Now().Add(time.Second)
	for {
		err := os.Rename(from, to)
		if err == nil {
			break
		}
		// A Windows filesystem handle can temporarily prevent the rename.
		if runtime.GOOS != "windows" || (!errors.Is(err, os.ErrPermission) && !watchSharingViolation(err)) ||
			time.Now().After(renameDeadline) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The watcher must discover the moved-to subtree and observe later writes.
	wait("moved", true)
	write("moved/more")
	wait("moved/more", false)
	if err := os.Remove(filepath.Join(root, "moved", "more")); err != nil {
		t.Fatal(err)
	}
	wait("moved/more", false)
}

func TestExclusionPatternSemantics(t *testing.T) {
	f, err := NewFilter([]string{"*.log", "**/*.tmp", "build/**/cache", "file[0-9].txt"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		path string
		want bool
	}{
		{"root.log", true}, {"sub/root.log", false}, {"x.tmp", true}, {"a/b/x.tmp", true},
		{"build/cache/a", true}, {"build/one/cache", true}, {"build/one/cacheable", false},
		{"file1.txt", true}, {"fileX.txt", false}, {"FILE1.txt", false},
		{".sync-conflicts/item", true}, {"one/.IRISYNC-TRANSFER-tmp", true},
	} {
		if got := f.Excludes(tt.path); got != tt.want {
			t.Errorf("Excludes(%q)=%t, want %t", tt.path, got, tt.want)
		}
	}
}
