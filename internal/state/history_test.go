package state

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHistoryRetentionPreservesAuditAndMetrics(t *testing.T) {
	ctx := context.Background()
	database := filepath.Join(t.TempDir(), "history #1.sqlite")
	store := openTestStore(t, ctx, database)
	cutoff := time.Now().UTC().Add(2 * time.Hour)
	now := cutoff.Add(-time.Hour)
	id, err := store.Enqueue(ctx, "pair", "file")
	must(t, err)
	attempt := claimTestItem(t, ctx, store, id, now)
	content := File{Kind: "file", Size: 17, ModTime: now}
	old := File{Kind: "file", Size: 1, ModTime: now}
	a := TransferAttempt{ID: "reconciled", QueueID: id, Attempt: attempt, PairID: "pair", Path: "file",
		Details: TransferDetails{RootIdentity: "root", Direction: "local-to-remote", Expected: content, Destination: &old,
			Conflict: "initial_difference", TemporaryName: ".irisync-transfer-temp", RecoveryName: ".irisync-transfer-proof"}}
	must(t, store.BeginTransfer(ctx, a))
	const historicalDiff = "--- A\n+++ B\n@@ -1,1 +1,1 @@\n-a\n+b\n"
	must(t, store.SaveConflictDiff(ctx, a.ID, "", historicalDiff))
	unconfirmed, err := store.ConflictDiff(ctx, a.ID)
	if err != nil || unconfirmed.Available || unconfirmed.Reason != "snapshot_unavailable" {
		t.Fatalf("unconfirmed difference exposed: %+v %v", unconfirmed, err)
	}
	must(t, store.PermitTransfer(ctx, a.ID))
	must(t, store.RequireTransferVerification(ctx, id, attempt))
	confirmation := ConfirmedResult{QueueID: id, Attempt: attempt, TransferAttemptID: a.ID, Baseline: content}
	must(t, store.Apply(ctx, confirmation))
	must(t, store.Apply(ctx, confirmation))
	unresolved := Event{Pair: "pair", Kind: "conflict", Path: "unresolved", Outcome: "unresolved", OperationID: "first"}
	must(t, store.ObserveConflict(ctx, unresolved, "kind_mismatch"))
	unresolved.OperationID = "reobserved"
	must(t, store.ObserveConflict(ctx, unresolved, "kind_mismatch"))
	for _, at := range []time.Time{cutoff.Add(-time.Nanosecond), cutoff, cutoff.Add(time.Nanosecond)} {
		must(t, store.RecordEvent(ctx, Event{Pair: "pair", Kind: "test", At: timestamp(at)}, Counters{}))
	}
	must(t, store.PruneEvents(ctx, cutoff))
	events, err := store.History(ctx, "pair", 0, 1)
	if err != nil || len(events) != 1 || events[0].At != timestamp(cutoff.Add(time.Nanosecond)) {
		t.Fatalf("history first page: %+v %v", events, err)
	}
	events, err = store.History(ctx, "pair", events[0].ID, 100)
	if err != nil || len(events) != 1 || events[0].At != timestamp(cutoff) {
		t.Fatalf("history second page: %+v %v", events, err)
	}
	if pending, err := store.PendingTransfers(ctx, "pair"); err != nil || len(pending) != 1 || pending[0].ID != a.ID {
		t.Fatalf("prune changed recovery state: %+v %v", pending, err)
	}
	must(t, store.FinishTransferCleanup(ctx, a.ID))
	roots := PairRoots{{Host: strings.Repeat("a", 64), IDs: []string{"1:1"}}, {Host: strings.Repeat("b", 64), IDs: []string{"2:2"}}}
	must(t, store.ApplyPairConfig(ctx, []PairConfigChange{{ID: "pair", Roots: roots, Archive: true, Desired: Running}}))
	must(t, store.Close())
	reader, err := OpenHistory(ctx, database)
	must(t, err)
	defer reader.Close()
	metrics, err := reader.Metrics(ctx, "pair")
	if err != nil || len(metrics) != 2 || metrics[0].Applied != 0 || metrics[1].Generation == 0 ||
		metrics[1].Applied != 1 || metrics[1].SentBytes != 17 || metrics[1].Conflicts != 2 {
		t.Fatalf("metrics: %+v %v", metrics, err)
	}
	conflicts, err := reader.Conflicts(ctx, "pair", 0, 10)
	if err != nil || len(conflicts) != 2 || conflicts[0].Reason != "kind_mismatch" ||
		conflicts[1].Reason != "initial_difference" || conflicts[1].Generation == 0 {
		t.Fatalf("conflicts: %+v %v", conflicts, err)
	}
	diff, err := reader.ConflictDiff(ctx, a.ID)
	if err != nil || !diff.Available || diff.Diff != historicalDiff {
		t.Fatalf("archived difference: %+v %v", diff, err)
	}
	files, err := reader.PairFiles(ctx, "pair", conflicts[1].Generation, "", 10)
	if err != nil || len(files) != 1 || files[0].Path != "file" || files[0].Baseline == nil {
		t.Fatalf("archived file list: %+v %v", files, err)
	}
}
