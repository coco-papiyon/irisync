package remote

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	terminateMutation(t, receiver, req, "quarantined")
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

type mutationCrashInput struct {
	Receiver Receiver
	Request  TransferRequest
	Boundary string
}

func mutationCrashFixture() error {
	var input mutationCrashInput
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		return err
	}
	ctx := context.Background()
	stage, err := input.Receiver.Stage(ctx, input.Request, func(dst io.Writer) error {
		_, err := io.WriteString(dst, "new")
		return err
	})
	if err != nil {
		return err
	}
	defer stage.Close()
	switch input.Boundary {
	case "prepared":
	case "quarantined":
		if err := stage.moveExisting(ctx); err != nil {
			return err
		}
	case "published":
		if err := stage.Publish(ctx); err != nil {
			return err
		}
	default:
		return ErrProtocol
	}
	if _, err := io.WriteString(os.Stdout, "!"); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, os.Stdin)
	return err
}

func terminateMutation(t *testing.T, receiver Receiver, req TransferRequest, boundary string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "--remote-fixture", "mutation-crash")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if err := json.NewEncoder(in).Encode(mutationCrashInput{receiver, req, boundary}); err != nil {
		t.Fatal(err)
	}
	var ready [1]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil || ready[0] != '!' {
		t.Fatalf("worker did not reach %s: %v", boundary, err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("worker exited without being terminated")
	}
}

func TestMutationRecoveryAfterProcessExit(t *testing.T) {
	for _, boundary := range []string{"prepared", "published"} {
		t.Run(boundary, func(t *testing.T) {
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
			for name, data := range map[string]string{scan.BackupMarker: "test", scan.BackupLock: ""} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(root, "file")
			if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			obs, err := scan.Observe(ctx, root, "file")
			if err != nil || obs.File == nil {
				t.Fatalf("original: %+v, %v", obs, err)
			}
			req := TransferRequest{Pair: "test", Root: root, RootID: obs.RootID, Path: "file", ID: strings.Repeat("c", 32),
				Direction: Upload, Previous: obs.File, Expected: scan.File{Path: "file", Size: 3, ModTime: obs.File.ModTime, SHA256: sha256.Sum256([]byte("new"))}}
			receiver := Receiver{Root: root, Ledger: ledger, Backup: scan.BackupPolicy{Token: "test", Cooperative: true}}
			terminateMutation(t, receiver, req, boundary)
			wantStatus, wantData := Rejected, "old"
			if boundary == "published" {
				wantStatus, wantData = Applied, "new"
			}
			if status, err := receiver.Reconcile(ctx, req, "inspect"); err != nil || status != wantStatus {
				t.Fatalf("inspection: %s %v", status, err)
			}
			if boundary == "prepared" {
				if status, err := receiver.Reconcile(ctx, req, "discard"); err != nil || status != Rejected {
					t.Fatalf("discard: %s %v", status, err)
				}
			}
			for name, want := range map[string]string{path: wantData, filepath.Join(dir, req.backupName()): "old"} {
				data, err := os.ReadFile(name)
				if err != nil || string(data) != want {
					t.Fatalf("data after crash: %q %v", data, err)
				}
			}
		})
	}
}
