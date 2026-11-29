package syncplan

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"time"

	"github.com/coco-papiyon/irisync/internal/remote"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
)

func (e Executor) record(ctx context.Context, event state.Event, delta state.Counters) {
	if e.Store == nil {
		return
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := e.Store.RecordEvent(recordCtx, event, delta); err != nil && e.TelemetryError != nil {
		e.TelemetryError()
	}
}

func errorCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, remote.ErrDisconnected):
		return "ssh_disconnected"
	case errors.Is(err, remote.ErrConnection):
		return "ssh_connection"
	case errors.Is(err, remote.ErrIncompatible), errors.Is(err, remote.ErrProtocol), errors.Is(err, remote.ErrWatchUnavailable):
		return "agent_protocol"
	case errors.Is(err, scan.ErrWatchRescan):
		return "watch_rescan"
	default:
		return "sync_error"
	}
}

func (e Executor) startJob(ctx context.Context, pair, kind string) func(RunResult, error) {
	id, _ := historyOperationID()
	e.record(ctx, state.Event{Pair: pair, Kind: kind, Outcome: "started", OperationID: id}, state.Counters{})
	started := time.Now()
	return func(result RunResult, err error) {
		ev := state.Event{Pair: pair, Kind: kind, Outcome: "completed", OperationID: id, ErrorCode: errorCode(err)}
		delta := state.Counters{Jobs: 1, JobMilliseconds: time.Since(started).Milliseconds(), ExcludedObservations: result.excluded}
		if err != nil {
			ev.Outcome = "failed"
			if !errors.Is(err, context.Canceled) {
				delta.Errors++
			}
		} else if result.Unresolved > 0 {
			ev.Outcome = "unresolved"
		}
		e.record(ctx, ev, delta)
	}
}

func historyOperationID() (string, error) {
	var nonce [16]byte
	_, err := rand.Read(nonce[:])
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(nonce[:]), nil
}

func (e Executor) recordConflict(ctx context.Context, pair string, d Decision) {
	if d.Action != Conflict || resolvable(d.Reason) || scan.ValidateRelativePath(d.Path) != nil {
		return
	}
	id, err := historyOperationID()
	if err == nil {
		err = e.Store.ObserveConflict(ctx, state.Event{Pair: pair, Path: d.Path, Kind: "conflict", Outcome: "unresolved",
			OperationID: "observed-" + id}, string(d.Reason))
	}
	if err != nil && ctx.Err() == nil && e.TelemetryError != nil {
		e.TelemetryError()
	}
}

func (e Executor) recordFile(ctx context.Context, pair, path string, queueID int64, outcome TransferOutcome, err error) {
	canceled := errors.Is(err, context.Canceled)
	if (outcome == TransferApplied && err == nil) || (canceled && outcome != TransferVerify) {
		return
	}
	if scan.ValidateRelativePath(path) != nil {
		path = ""
	}
	ev := state.Event{Pair: pair, Path: path,
		Kind: "file_attempt", Outcome: string(outcome), ErrorCode: errorCode(err)}
	if queueID > 0 {
		ev.OperationID = strconv.FormatInt(queueID, 10)
	}
	delta := state.Counters{}
	switch outcome {
	case TransferSkippedSize:
		delta.SkippedSize = 1
	case TransferApplied:
		ev.Outcome = "cleanup_failed"
	default:
		delta.Failed = 1
		if ev.Outcome == "" {
			ev.Outcome = "failed"
		}
	}
	if err != nil && !canceled {
		delta.Errors = 1
	}
	e.record(ctx, ev, delta)
}
