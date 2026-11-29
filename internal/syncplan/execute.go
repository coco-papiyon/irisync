package syncplan

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"io"
	"sync"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/remote"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
)

type TransferOutcome string

const (
	TransferApplied     TransferOutcome = "applied"
	TransferReobserve   TransferOutcome = "reobserve"
	TransferExisting    TransferOutcome = "deferred_existing_target"
	TransferSkippedSize TransferOutcome = "skipped_size_limit"
	TransferVerify      TransferOutcome = "needs_verification"
)

type Executor struct {
	Store                    *state.Store
	LocalLedger              string // Trusted directory outside the configured roots.
	LocalBackup              scan.BackupPolicy
	TelemetryError           func()
	localRootID, agentRootID string
}

var transferLocks [128]sync.Mutex

func lockPath(pair, path string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(pair + "\x00" + path))
	m := &transferLocks[h.Sum32()%uint32(len(transferLocks))]
	m.Lock()
	return m.Unlock
}

func (e Executor) Execute(ctx context.Context, pair config.Pair, d Decision, prior *state.File, queueID, attempt int64) (TransferOutcome, error) {
	filter, err := scan.NewFilter(pair.Exclude)
	if err != nil {
		return "", err
	}
	if filter.Excludes(d.Path) {
		return TransferReobserve, nil
	}
	defer lockPath(pair.ID, d.Path)()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	planned, err := Decide(d.Path, prior, d.Local, d.Remote, pair.ConflictPriority)
	if err != nil {
		return "", err
	}
	if d.Action != planned.Action || d.Source != planned.Source || d.Target != planned.Target || d.Reason != planned.Reason {
		return TransferReobserve, nil
	}
	sourceSide, deleting := planned.Source, false
	switch planned.Action {
	case Copy:
	case Delete:
		deleting = true
		sourceSide = opposite(planned.Target)
	case Conflict:
		switch planned.Reason {
		case InitialDifference, BothUpdated, DeleteAndUpdate:
			sourceSide = planned.Preferred
			deleting = (sourceSide == Local && d.Local.Presence == Absent) || (sourceSide == Remote && d.Remote.Presence == Absent)
		default:
			return TransferExisting, nil
		}
	default:
		return TransferReobserve, nil
	}
	if pair.MaxFileSize < 0 {
		return "", errors.New("invalid transfer limit")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	r := remote.TransferRequest{Pair: pair.ID, Root: pair.RemotePath, Path: d.Path, ID: hex.EncodeToString(nonce[:]), Direction: remote.Upload, Limit: pair.MaxFileSize}
	if sourceSide == Remote {
		r.Direction = remote.Download
	}
	local, err := scan.Observe(ctx, pair.LocalPath, d.Path)
	if err != nil {
		return TransferReobserve, err
	}
	other, err := observeAgent(ctx, pair, r)
	if err != nil {
		return TransferReobserve, err
	}
	if err := e.checkInventoryRoots(local, other); err != nil {
		return TransferReobserve, err
	}
	if !matches(local, d.Local) || !matches(other, d.Remote) {
		return TransferReobserve, nil
	}
	if err := e.baseline(ctx, pair.ID, d.Path, prior); err != nil {
		return TransferReobserve, err
	}
	src, dst := local, other
	if r.Direction == remote.Download {
		src, dst = other, local
	}
	if dst.Other || src.Other || (!deleting && src.File == nil) || (deleting && (src.File != nil || dst.File == nil)) {
		return TransferReobserve, nil
	}
	if !deleting && r.Limit > 0 && src.File.Size > r.Limit {
		return TransferSkippedSize, e.Store.SkipTransferSize(ctx, pair.ID, d.Path, queueID, attempt)
	}
	source := r
	source.RootID = src.RootID
	r.RootID, r.Previous, r.Delete = dst.RootID, dst.File, deleting
	var expected state.File
	var previous *state.File
	if dst.File != nil {
		old := stateFile(*dst.File)
		previous = &old
	}
	if deleting {
		expected = *previous
		expected.Deleted = true
	} else {
		source.Expected = *src.File
		r.Expected = *src.File
		r.Expected.ModTime = r.Expected.ModTime.UTC().Truncate(dst.Precision)
		expected = stateFile(r.Expected)
	}
	temp, proof := r.Names()
	a := state.TransferAttempt{ID: r.ID, QueueID: queueID, Attempt: attempt, PairID: pair.ID, Path: r.Path, Details: state.TransferDetails{
		RootIdentity: r.RootID, SourceRootIdentity: source.RootID, Direction: string(r.Direction), Source: stateFile(source.Expected),
		Expected: expected, Destination: previous, Delete: deleting, Conflict: string(planned.Reason), Baseline: prior, TemporaryName: temp, RecoveryName: proof, MaxFileSize: r.Limit,
	}}
	if err := e.Store.BeginTransfer(ctx, a); err != nil {
		return "", err
	}
	if planned.Action == Conflict && previous != nil {
		e.saveConflictDiff(ctx, pair, r, local, other)
	}
	permit := func() error {
		if r.Previous != nil {
			if err := e.Store.RecordBackupReady(ctx, r.ID); err != nil {
				return err
			}
		}
		if err := verifySource(ctx, pair, source); err != nil {
			return err
		}
		return e.Store.PermitTransfer(ctx, r.ID)
	}
	err = e.copy(ctx, pair, r, source, permit)
	if err == nil {
		return e.confirm(ctx, pair, a, r)
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	mark := e.Store.RequireTransferVerification(settle, queueID, attempt)
	if mark == nil && ctx.Err() == nil {
		result, recoverErr := e.recover(settle, pair, r.ID)
		if recoverErr == nil && result == TransferApplied {
			return result, nil
		}
		if recoverErr == nil && result == TransferReobserve {
			return result, err
		}
		return TransferVerify, errors.Join(err, recoverErr)
	}
	return TransferVerify, errors.Join(err, mark)
}

func (e Executor) copy(ctx context.Context, pair config.Pair, r, source remote.TransferRequest, permit func() error) error {
	if r.Direction == remote.Upload {
		s, err := remote.OpenTransferSession(ctx, pair.SSH)
		if err != nil {
			return err
		}
		defer s.Close()
		return s.Upload(ctx, r, source, pair.LocalPath, permit)
	}
	receiver := remote.Receiver{Root: pair.LocalPath, Ledger: e.LocalLedger, Backup: e.LocalBackup}
	staged, err := receiver.Stage(ctx, r, func(out io.Writer) error {
		s, err := remote.OpenTransferSession(ctx, pair.SSH)
		if err != nil {
			return err
		}
		defer s.Close()
		return s.Fetch(ctx, source, out)
	})
	if err != nil {
		return err
	}
	defer staged.Close()
	if err := permit(); err != nil {
		return errors.Join(err, staged.Discard())
	}
	err = staged.Publish(ctx)
	if errors.Is(err, scan.ErrTargetExists) && !errors.Is(err, remote.ErrResultUnknown) {
		return errors.Join(err, staged.Discard())
	}
	return err
}

func opposite(side Side) Side {
	if side == Local {
		return Remote
	}
	return Local
}

func stateFile(f scan.File) state.File {
	return state.File{Kind: "file", Size: f.Size, ModTime: f.ModTime, SHA256: f.SHA256}
}
func scanFile(path string, f state.File) scan.File {
	return scan.File{Path: path, Size: f.Size, ModTime: f.ModTime, SHA256: f.SHA256}
}
func matches(actual scan.Observation, expected Observation) bool {
	switch expected.Presence {
	case Absent:
		return !actual.Other && actual.File == nil
	case Other:
		return actual.Other
	case RegularFile:
		f := actual.File
		return !actual.Other && f != nil && f.Path == expected.File.Path && f.Size == expected.File.Size &&
			f.SHA256 == expected.File.SHA256 && f.ModTime.Equal(expected.File.ModTime)
	}
	return false
}

func (e Executor) baseline(ctx context.Context, pair, path string, want *state.File) error {
	got, found, err := e.Store.Baseline(ctx, pair, path)
	if err != nil {
		return err
	}
	if found != (want != nil) || found && (got.Kind != want.Kind || got.Deleted != want.Deleted || got.Size != want.Size ||
		got.SHA256 != want.SHA256 || !got.ModTime.Equal(want.ModTime)) {
		return errors.New("synchronization baseline changed")
	}
	return nil
}

func observeAgent(ctx context.Context, pair config.Pair, r remote.TransferRequest) (scan.Observation, error) {
	s, err := remote.OpenTransferSession(ctx, pair.SSH)
	if err != nil {
		return scan.Observation{}, err
	}
	defer s.Close()
	return s.Observe(ctx, r)
}

func verifySource(ctx context.Context, pair config.Pair, source remote.TransferRequest) error {
	var got scan.Observation
	var err error
	if source.Direction == remote.Upload {
		got, err = scan.Observe(ctx, pair.LocalPath, source.Path)
	} else {
		got, err = observeAgent(ctx, pair, source)
	}
	if err != nil {
		return err
	}
	expected := Observation{Presence: RegularFile, File: source.Expected}
	if source.Expected.Path == "" {
		expected.Presence = Absent
	}
	if got.RootID != source.RootID || !matches(got, expected) {
		return errors.New("transfer source changed before verification")
	}
	return nil
}

func (e Executor) reconcile(ctx context.Context, pair config.Pair, r remote.TransferRequest, step string) (remote.RecoveryStatus, error) {
	if r.Direction == remote.Download {
		return (remote.Receiver{Root: pair.LocalPath, Ledger: e.LocalLedger, Backup: e.LocalBackup}).Reconcile(ctx, r, step)
	}
	s, err := remote.OpenTransferSession(ctx, pair.SSH)
	if err != nil {
		return "", err
	}
	defer s.Close()
	return s.Reconcile(ctx, r, step)
}

func (e Executor) confirm(ctx context.Context, pair config.Pair, a state.TransferAttempt, r remote.TransferRequest) (TransferOutcome, error) {
	result := state.ConfirmedResult{QueueID: a.QueueID, Attempt: a.Attempt, TransferAttemptID: a.ID, Baseline: a.Details.Expected}
	if err := e.Store.Apply(ctx, result); err != nil {
		settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return TransferVerify, errors.Join(err, e.Store.RequireTransferVerification(settle, a.QueueID, a.Attempt))
	}
	return TransferApplied, e.cleanup(ctx, pair, r)
}

func (e Executor) cleanup(ctx context.Context, pair config.Pair, r remote.TransferRequest) error {
	status, err := e.reconcile(ctx, pair, r, "cleanup")
	if err == nil && status != remote.Cleaned {
		return remote.ErrProtocol
	}
	if err != nil {
		return err
	}
	return e.Store.FinishTransferCleanup(ctx, r.ID)
}

// Recover verifies an interrupted result without replaying publication.
func (e Executor) Recover(ctx context.Context, pair config.Pair, id string) (TransferOutcome, error) {
	a, found, err := e.Store.Transfer(ctx, id)
	if err != nil {
		return TransferVerify, err
	}
	if !found || a.PairID != pair.ID {
		return TransferVerify, errors.New("transfer attempt not found for configured pair")
	}
	filter, err := scan.NewFilter(pair.Exclude)
	if err != nil {
		return TransferVerify, err
	}
	if filter.Excludes(a.Path) {
		return TransferVerify, errors.New("transfer path is excluded by the current pair configuration")
	}
	defer lockPath(pair.ID, a.Path)()
	return e.recover(ctx, pair, id)
}

func (e Executor) recover(ctx context.Context, pair config.Pair, id string) (TransferOutcome, error) {
	a, found, err := e.Store.Transfer(ctx, id)
	if err != nil {
		return TransferVerify, err
	}
	if !found || a.PairID != pair.ID {
		return TransferVerify, errors.New("transfer attempt not found for configured pair")
	}
	r := remote.TransferRequest{Pair: pair.ID, Root: pair.RemotePath, Path: a.Path, ID: id, Direction: remote.Direction(a.Details.Direction),
		RootID: a.Details.RootIdentity, Expected: scanFile(a.Path, a.Details.Expected), Limit: a.Details.MaxFileSize}
	if a.Details.Destination != nil {
		previous := scanFile(a.Path, *a.Details.Destination)
		r.Previous = &previous
	}
	if a.Details.Delete {
		r.Delete = true
		r.Expected = scan.File{}
	}
	if a.Phase == "confirmed" {
		return TransferApplied, e.cleanup(ctx, pair, r)
	}
	status, err := e.reconcile(ctx, pair, r, "inspect")
	if err != nil {
		return TransferVerify, err
	}
	if err := e.baseline(ctx, pair.ID, a.Path, a.Details.Baseline); err != nil {
		return TransferVerify, err
	}
	switch status {
	case remote.Absent, remote.Rejected:
		status, err := e.reconcile(ctx, pair, r, "discard")
		if err != nil {
			return TransferVerify, err
		}
		if status != remote.Absent && status != remote.Rejected {
			return TransferVerify, remote.ErrProtocol
		}
		if err := e.Store.ReleaseTransfer(ctx, a); err != nil {
			return TransferVerify, err
		}
		return TransferReobserve, nil
	case remote.Applied:
		if a.Phase != "possible_apply" {
			return TransferVerify, errors.New("no publication authority was recorded")
		}
		source := r
		source.Previous = nil
		source.Delete = false
		source.RootID, source.Expected = a.Details.SourceRootIdentity, scanFile(a.Path, a.Details.Source)
		if a.Details.Delete {
			source.Expected = scan.File{}
		}
		if err := verifySource(ctx, pair, source); err != nil {
			return TransferVerify, err
		}
		status, err := e.reconcile(ctx, pair, r, "inspect")
		if err != nil {
			return TransferVerify, err
		}
		if status != remote.Applied {
			return TransferVerify, remote.ErrResultUnknown
		}
		return e.confirm(ctx, pair, a, r)
	default:
		return TransferVerify, remote.ErrProtocol
	}
}
