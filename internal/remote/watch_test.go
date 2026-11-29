package remote

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/irisync/internal/scan"
)

func TestWatchAgentAuthorizationAndDisconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	root, ledger := t.TempDir(), t.TempDir()
	data, err := json.Marshal([]TransferRule{{Pair: "allowed", Root: root, Ledger: ledger, Directions: []Direction{Upload}}})
	if err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policy, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRISYNC_TEST_TRANSFER_POLICY", policy)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	connect := func() *TransferSession {
		t.Helper()
		s, err := openAgentCommand(ctx, watchIdentityFeature, exe, "--remote-fixture", "configured-agent")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	request := TransferRequest{Pair: "denied", Root: root, Path: "watch", ID: strings.Repeat("e", 32), Direction: Upload}
	if _, err := startWatch(ctx, connect(), request); !errors.Is(err, ErrWatchUnavailable) {
		t.Fatalf("unchecked rule: %v", err)
	}
	request.Pair = "allowed"
	s := connect()
	w, err := startWatch(ctx, s, request)
	if err != nil {
		t.Fatal(err)
	}
	localIdentity, err := scan.IdentifyRoot(root, w.RootID)
	if err != nil || !w.Identity.Valid(w.RootID) || w.Identity.Host != localIdentity.Host {
		t.Fatalf("invalid agent root identity: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "added"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-w.Events:
		if got.Path != "added" {
			t.Fatalf("notification: %+v", got)
		}
	case err := <-w.Errors:
		t.Fatalf("watch error: %v", err)
	case <-ctx.Done():
		t.Fatal("watch did not deliver change")
	}
	// Killing only the dedicated child simulates a broken SSH transport.
	if err := s.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-w.Errors:
		if !errors.Is(err, scan.ErrWatchRescan) || !errors.Is(err, ErrDisconnected) {
			t.Fatalf("disconnect: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("watch did not report disconnect")
	}
}
