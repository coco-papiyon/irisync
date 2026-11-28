package state

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestTransferEvidenceAndAtomicConfirmation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := openTestStore(t, ctx, path)
	id, err := s.Enqueue(ctx, "pair", "file")
	must(t, err)
	n := claimTestItem(t, ctx, s, id, time.Now())
	result := ConfirmedResult{QueueID: id, Attempt: n, Baseline: File{Kind: "file", ModTime: time.Now()}}
	a := TransferAttempt{ID: "attempt-1", QueueID: id, Attempt: n, PairID: "pair", Path: "file", Details: TransferDetails{
		RootIdentity: "root", Direction: "a-to-b", TemporaryName: ".irisync-transfer-tmp", RecoveryName: ".irisync-transfer-link", Expected: result.Baseline,
	}}
	must(t, s.BeginTransfer(ctx, a))
	if err := s.Apply(ctx, result); err == nil {
		t.Fatal("unresolved transfer was bypassed")
	}
	result.TransferAttemptID = a.ID
	if err := s.Apply(ctx, result); err == nil {
		t.Fatal("unpermitted transfer was confirmed")
	}
	if _, found, err := s.Baseline(ctx, "pair", "file"); err != nil || found {
		t.Fatalf("baseline advanced: found=%v err=%v", found, err)
	}
	must(t, s.PermitTransfer(ctx, a.ID))
	wrong := result
	wrong.Baseline.Size++
	if err := s.Apply(ctx, wrong); err == nil {
		t.Fatal("different transfer result was confirmed")
	}
	if _, found, err := s.Baseline(ctx, "pair", "file"); err != nil || found {
		t.Fatalf("baseline advanced: found=%v err=%v", found, err)
	}
	must(t, s.Close())
	s = openTestStore(t, ctx, path)
	got, found, err := s.Transfer(ctx, a.ID)
	if err != nil || !found || got.Phase != "possible_apply" {
		t.Fatalf("reopened attempt: %+v %v %v", got, found, err)
	}
	pending, err := s.PendingTransfers(ctx, "pair")
	if err != nil || len(pending) != 1 || pending[0].ID != a.ID {
		t.Fatalf("pending attempts: %+v %v", pending, err)
	}
	must(t, s.Apply(ctx, result))
	must(t, s.Apply(ctx, result))
	got, found, err = s.Transfer(ctx, a.ID)
	if err != nil || !found || got.Phase != "confirmed" {
		t.Fatalf("confirmed attempt: %+v %v %v", got, found, err)
	}
	must(t, s.FinishTransferCleanup(ctx, a.ID))
	pending, err = s.PendingTransfers(ctx, "pair")
	if err != nil || len(pending) != 0 {
		t.Fatalf("confirmed transfer is pending: %+v %v", pending, err)
	}
}
