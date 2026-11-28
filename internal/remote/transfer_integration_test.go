package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/irisync/internal/scan"
)

func TestConfiguredAgentTransfer(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	agent, local, ledger := filepath.Join(base, "agent"), filepath.Join(base, "local"), filepath.Join(base, "ledger")
	for _, dir := range []string{agent, local, ledger} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	rules := []TransferRule{{Pair: "test", Root: agent, Ledger: ledger, Directions: []Direction{Upload, Download}}}
	policy, err := json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "transfer.json")
	if err := os.WriteFile(path, policy, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRISYNC_TEST_TRANSFER_POLICY", path)
	data := bytes.Repeat([]byte("payload"), 15000)
	if err := os.WriteFile(filepath.Join(agent, "read"), data, 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	connect := func(t *testing.T) *TransferSession {
		t.Helper()
		s, err := openTransferCommand(ctx, exe, "--remote-fixture", "configured-agent")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	req := TransferRequest{Pair: "test", Root: agent, Path: "read", ID: strings.Repeat("a", 32), Direction: Download}
	if _, err := scan.Observe(ctx, agent, req.Path); err != nil {
		t.Fatal(err)
	}
	obs, err := connect(t).Observe(ctx, req)
	if err != nil || obs.File == nil {
		t.Fatalf("agent observation: %+v %v", obs, err)
	}
	req.Expected, req.RootID = *obs.File, obs.RootID
	var received bytes.Buffer
	if err := connect(t).Fetch(ctx, req, &received); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(received.Bytes(), data) {
		t.Fatal("download differs")
	}
	for _, change := range []func(*TransferRequest){
		func(r *TransferRequest) { r.Pair = "unknown" },
		func(r *TransferRequest) { r.Root = local },
		func(r *TransferRequest) { r.Path = "../outside" },
	} {
		wrong := req
		change(&wrong)
		received.Reset()
		if err := connect(t).Fetch(ctx, wrong, &received); err == nil || received.Len() != 0 {
			t.Fatalf("unauthorized bytes: %d, %v", received.Len(), err)
		}
	}
	t.Run("publication", func(t *testing.T) {
		r := TransferRequest{Pair: req.Pair, Root: agent, Path: "nested/write", ID: strings.Repeat("b", 32), Direction: Upload}
		probe, err := scan.OpenTarget(agent, r.Path, true)
		if err != nil {
			if root := os.Getenv("IRISYNC_REQUIRE_NATIVE_TRANSFER_TEST"); root == "1" {
				t.Fatal(err)
			}
			t.Skipf("native publication unavailable: %v", err)
		}
		probe.Close()
		if err := os.Mkdir(filepath.Join(local, "nested"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(local, "nested", "write"), data, 0600); err != nil {
			t.Fatal(err)
		}
		src, err := scan.Observe(ctx, local, r.Path)
		if err != nil {
			t.Fatal(err)
		}
		dst, err := connect(t).Observe(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		source := r
		source.RootID, source.Expected = src.RootID, *src.File
		r.RootID, r.Expected = dst.RootID, *src.File
		r.Expected.ModTime = r.Expected.ModTime.UTC().Truncate(dst.Precision)
		if err := connect(t).Upload(ctx, r, source, local, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		if status, err := connect(t).Reconcile(ctx, r, "inspect"); err != nil || status != Applied {
			t.Fatalf("inspect: %s, %v", status, err)
		}
		if status, err := connect(t).Reconcile(ctx, r, "cleanup"); err != nil || status != Cleaned {
			t.Fatalf("cleanup: %s, %v", status, err)
		}
		effective, err := scan.Observe(ctx, agent, r.Path)
		if err != nil || effective.File == nil || !effective.File.ModTime.Equal(r.Expected.ModTime) || effective.File.SHA256 != r.Expected.SHA256 {
			t.Fatalf("publication: %+v %v", effective, err)
		}
	})
}

func TestReceiverPreservesLateDestination(t *testing.T) {
	ctx := context.Background()
	root, ledger := t.TempDir(), t.TempDir()
	probe, err := scan.OpenTarget(root, "file", false)
	if err != nil {
		if os.Getenv("IRISYNC_REQUIRE_NATIVE_TRANSFER_TEST") == "1" {
			t.Fatal(err)
		}
		t.Skipf("native publication unavailable: %v", err)
	}
	probe.Close()
	observed, err := scan.Observe(ctx, root, "file")
	if err != nil {
		t.Fatal(err)
	}
	r := TransferRequest{Pair: "test", Root: root, Path: "file", RootID: observed.RootID, ID: strings.Repeat("c", 32),
		Direction: Upload, Expected: scan.File{Path: "file", ModTime: time.Unix(1700000000, 0).UTC(), SHA256: sha256.Sum256(nil)}}
	rx := Receiver{Root: root, Ledger: ledger}
	staged, err := rx.Stage(ctx, r, func(io.Writer) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Close()
	path := filepath.Join(root, "file")
	if err := os.WriteFile(path, []byte("other process"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := staged.Publish(ctx); !errors.Is(err, scan.ErrTargetExists) {
		t.Fatalf("publish: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := staged.discard(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("discard with unavailable ledger: %v", err)
	}
	temp, proof := r.Names()
	for _, name := range []string{temp, proof} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Fatalf("artifact removed before rejection was saved: %v", err)
		}
	}
	if err := staged.Discard(); err != nil {
		t.Fatal(err)
	}
	staged.Close()
	if status, err := rx.Reconcile(ctx, r, "inspect"); err != nil || status != Rejected {
		t.Fatalf("reconcile: %s %v", status, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "other process" {
		t.Fatalf("competing file: %q %v", data, err)
	}
	r.ID = strings.Repeat("e", 32)
	if _, err := rx.Stage(ctx, r, func(io.Writer) error {
		t.Fatal("received data for an existing destination")
		return nil
	}); !errors.Is(err, scan.ErrTargetExists) {
		t.Fatalf("early destination collision: %v", err)
	}
	if got, err := rx.Reconcile(ctx, r, "inspect"); err != nil || got != Rejected {
		t.Fatalf("early collision recovery: %s %v", got, err)
	}
}
