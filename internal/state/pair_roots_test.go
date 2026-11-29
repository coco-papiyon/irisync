package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/irisync/internal/scan"
)

func TestRootBindingMigrationPreservesVersion3State(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "version3.sqlite")
	old, err := sql.Open("sqlite", path)
	must(t, err)
	defer old.Close()
	_, err = old.ExecContext(ctx, schemaV1+schemaV2+schemaV3+fmt.Sprintf("PRAGMA application_id=%d; PRAGMA user_version=3;", applicationID))
	must(t, err)
	_, err = old.ExecContext(ctx, "INSERT INTO pair_runtime_state(pair_id,desired_state) VALUES ('pair','running')")
	must(t, err)
	must(t, old.Close())
	store := openTestStore(t, ctx, path)
	saved, err := store.Pair(ctx, "pair")
	if err != nil || saved.Desired != Running {
		t.Fatalf("migration lost the desired state: %+v %v", saved, err)
	}
	_, err = store.PairRoots(ctx, "pair")
	must(t, err)
}

func TestPairRootReplacementArchivesStateAtomically(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx, filepath.Join(t.TempDir(), "state.sqlite"))
	root := func(host, id string) scan.RootIdentity {
		return scan.RootIdentity{Host: strings.Repeat(host, 64), IDs: []string{id, "1:0"}}
	}
	old := PairRoots{root("a", "1:1"), root("b", "1:2")}
	replacement := PairRoots{root("a", "1:3"), old[1]}
	must(t, store.ApplyPairConfig(ctx, []PairConfigChange{
		{ID: "first", Roots: old, Desired: Running},
		{ID: "second", Roots: old, Desired: Stopped},
	}))
	id, err := store.Enqueue(ctx, "first", "baseline")
	must(t, err)
	now := time.Now()
	attempt := claimTestItem(t, ctx, store, id, now)
	must(t, store.Apply(ctx, ConfirmedResult{QueueID: id, Attempt: attempt, Baseline: File{Kind: "file", ModTime: now}}))
	generation, err := store.StartScan(ctx, "first")
	must(t, err)
	total := int64(1)
	must(t, store.SaveScanProgress(ctx, "first", generation, total, &total, nil))
	must(t, store.CompleteInitialSync(ctx, "first", generation, now))
	_, err = store.Enqueue(ctx, "first", "queued")
	must(t, err)

	id, err = store.Enqueue(ctx, "second", "uncertain")
	must(t, err)
	attempt = claimTestItem(t, ctx, store, id, now)
	must(t, store.BeginTransfer(ctx, TransferAttempt{ID: "pending", QueueID: id, Attempt: attempt, PairID: "second", Path: "uncertain",
		Details: TransferDetails{RootIdentity: "old", Direction: "a-to-b", TemporaryName: ".irisync-transfer-temporary", RecoveryName: ".irisync-transfer-receipt",
			Expected: File{Kind: "file", ModTime: now}}}))
	must(t, store.CheckPairCanArchive(ctx, "second", true))
	change := PairConfigChange{ID: "first", Roots: replacement, Desired: Running, Archive: true}
	err = store.ApplyPairConfig(ctx, []PairConfigChange{change, {ID: "second", Roots: replacement, Desired: Stopped, Archive: true}})
	if !errors.Is(err, ErrPairTransferPending) {
		t.Fatalf("archive with unverified transfer: %v", err)
	}
	must(t, store.RequireTransferVerification(ctx, id, attempt))
	if err := store.CheckPairCanArchive(ctx, "second", true); !errors.Is(err, ErrPairTransferPending) {
		t.Fatalf("connected pair would drain a verification-only attempt: %v", err)
	}
	roots, err := store.PairRoots(ctx, "first")
	if err != nil || !roots.SameDirectories(old) {
		t.Fatalf("failed configuration altered pair binding: %v", err)
	}
	_, found, err := store.Baseline(ctx, "first", "baseline")
	if err != nil || !found {
		t.Fatalf("failed configuration moved baseline: %v", err)
	}
	must(t, store.ApplyPairConfig(ctx, []PairConfigChange{change}))
	_, found, err = store.Baseline(ctx, "first", "baseline")
	if err != nil || found {
		t.Fatalf("new roots inherited baseline: %v", err)
	}
	saved, err := store.Pair(ctx, "first")
	if err != nil || saved.Desired != Running || saved.InitialSyncCompletedAt != nil {
		t.Fatalf("new state: %+v %v", saved, err)
	}
	roots, err = store.PairRoots(ctx, "first")
	if err != nil || !roots.SameDirectories(replacement) {
		t.Fatalf("new roots not saved: %v", err)
	}
	const archiveID = "\x00archive:1"
	_, found, err = store.Baseline(ctx, archiveID, "baseline")
	if err != nil || !found {
		t.Fatalf("prior baseline not archived: %v", err)
	}
	queue, err := store.Queue(ctx, archiveID)
	if err != nil || len(queue) != 1 || queue[0].Path != "queued" {
		t.Fatalf("prior queue not archived: %+v %v", queue, err)
	}
}
