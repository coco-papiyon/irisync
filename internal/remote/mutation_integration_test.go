package remote

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coco-papiyon/irisync/internal/scan"
)

func TestMutationRecoveryRetainsBackup(t *testing.T) {
	ctx := context.Background()
	root, ledger := t.TempDir(), t.TempDir()
	target, err := scan.OpenTarget(root, "file", false)
	if err != nil {
		if os.Getenv("IRISYNC_REQUIRE_NATIVE_TRANSFER_TEST") == "1" {
			t.Fatal(err)
		}
		t.Skipf("native mutation unavailable: %v", err)
	}
	target.Close()
	dir := filepath.Join(root, scan.BackupDirectory)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, scan.BackupMarker), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, scan.BackupLock), nil, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "file")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	obs, err := scan.Observe(ctx, root, "file")
	if err != nil || obs.File == nil {
		t.Fatalf("original: %+v %v", obs, err)
	}
	req := TransferRequest{Pair: "test", Root: root, RootID: obs.RootID, Path: "file", ID: strings.Repeat("a", 32),
		Direction: Upload, Previous: obs.File, Expected: scan.File{Path: "file", Size: 3, ModTime: obs.File.ModTime, SHA256: sha256.Sum256([]byte("new"))}}
	receiver := Receiver{Root: root, Ledger: ledger, Backup: scan.BackupPolicy{Token: "test", Cooperative: true}}
	receive := func(dst io.Writer) error { _, err := io.WriteString(dst, "new"); return err }
	stage, err := receiver.Stage(ctx, req, receive)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	if err := stage.moveExisting(ctx); err != nil {
		t.Fatal(err)
	}
	stage.Close()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original should be quarantined: %v", err)
	}
	if status, err := receiver.Reconcile(ctx, req, "inspect"); err != nil || status != Rejected {
		t.Fatalf("inspect: %s %v", status, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspect changed the destination: %v", err)
	}
	if status, err := receiver.Reconcile(ctx, req, "discard"); err != nil || status != Rejected {
		t.Fatalf("rollback: %s %v", status, err)
	}
	for _, p := range []string{path, filepath.Join(dir, req.backupName())} {
		data, err := os.ReadFile(p)
		if err != nil || string(data) != "original" {
			t.Fatalf("restored data: %q %v", data, err)
		}
	}
	req.ID = strings.Repeat("b", 32)
	backup := filepath.Join(dir, req.backupName())
	if err := os.WriteFile(backup, []byte("unowned backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.Stage(ctx, req, receive); !errors.Is(err, scan.ErrTargetExists) {
		t.Fatalf("failed backup: %v", err)
	}
	for p, want := range map[string]string{path: "original", backup: "unowned backup"} {
		got, err := os.ReadFile(p)
		if err != nil || string(got) != want {
			t.Fatalf("backup failure changed data: %q %v", got, err)
		}
	}
}
