package syncplan

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/coco-papiyon/irisync/internal/state"
)

func TestFileTelemetryCountsSkipsAndRedactsFailures(t *testing.T) {
	ctx := context.Background()
	store, err := state.Open(ctx, filepath.Join(t.TempDir(), "history.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	executor := Executor{Store: store}
	executor.recordFile(ctx, "pair", "oversize", 1, TransferSkippedSize, nil)
	executor.recordFile(ctx, "pair", "failed", 2, TransferVerify, errors.New("raw diagnostic detail"))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	executor.recordFile(canceled, "pair", "not-started", 3, TransferReobserve, context.Canceled)
	executor.recordFile(canceled, "pair", "uncertain", 4, TransferVerify, context.Canceled)
	events, err := store.History(ctx, "pair", 0, 10)
	if err != nil || len(events) != 3 || events[0].ErrorCode != "canceled" || events[0].Path != "uncertain" ||
		events[0].Outcome != string(TransferVerify) || events[1].ErrorCode != "sync_error" ||
		events[1].Outcome != string(TransferVerify) || events[2].Outcome != string(TransferSkippedSize) {
		t.Fatalf("events: %+v %v", events, err)
	}
	metrics, err := store.Metrics(ctx, "pair")
	if err != nil || len(metrics) != 1 || metrics[0].Failed != 2 || metrics[0].SkippedSize != 1 || metrics[0].Errors != 1 {
		t.Fatalf("metrics: %+v %v", metrics, err)
	}
}
