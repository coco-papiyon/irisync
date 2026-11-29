package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/coco-papiyon/irisync/internal/scan"
)

// TransferDetails is the durable evidence needed to inspect an interrupted attempt.
type TransferDetails struct {
	RootIdentity       string
	SourceRootIdentity string
	Direction          string
	Source             File
	Destination        *File
	Baseline           *File
	Expected           File
	TemporaryName      string
	RecoveryName       string
	MaxFileSize        int64
	Delete             bool   `json:",omitempty"`
	Conflict           string `json:",omitempty"`
}

type TransferAttempt struct {
	ID      string
	QueueID int64
	Attempt int64
	PairID  string
	Path    string
	Details TransferDetails
	Phase   string
}

// BeginTransfer records the attempt before any receiver-side files are created.
func (s *Store) BeginTransfer(ctx context.Context, a TransferAttempt) error {
	if a.ID == "" || a.QueueID <= 0 || a.Attempt <= 0 || a.PairID == "" ||
		a.Details.RootIdentity == "" || a.Details.Direction == "" ||
		a.Details.TemporaryName == "" || a.Details.RecoveryName == "" || a.Details.MaxFileSize < 0 {
		return errors.New("invalid transfer attempt")
	}
	if err := scan.ValidateRelativePath(a.Path); err != nil {
		return err
	}
	if err := scan.ValidateRelativePath(a.Details.TemporaryName); err != nil {
		return err
	}
	if err := scan.ValidateRelativePath(a.Details.RecoveryName); err != nil {
		return err
	}
	if strings.Contains(a.Details.TemporaryName, "/") || strings.Contains(a.Details.RecoveryName, "/") ||
		!scan.IsTransferReservedName(a.Details.TemporaryName) || !scan.IsTransferReservedName(a.Details.RecoveryName) ||
		strings.EqualFold(a.Details.TemporaryName, a.Details.RecoveryName) {
		return errors.New("invalid transfer artifact names")
	}
	data, err := json.Marshal(a.Details)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO transfer_attempts
		(attempt_id,queue_id,attempt,pair_id,relative_path,details,phase)
		SELECT ?,id,attempts,pair_id,relative_path,?,'prepared' FROM sync_queue
		WHERE id=? AND attempts=? AND pair_id=? AND relative_path=? AND status='running'`,
		a.ID, data, a.QueueID, a.Attempt, a.PairID, a.Path)
	if err := changed(result, err, "queue attempt is not running or has changed"); err != nil {
		return err
	}
	if a.Details.Destination != nil {
		side := "remote"
		if a.Details.Direction == "remote-to-local" {
			side = "local"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_audit(attempt_id,pair_id,relative_path,started_at,directory_side,details,outcome)
			VALUES(?,?,?,?,?,?,'started')`, a.ID, a.PairID, a.Path, timestamp(time.Now()), side, data); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PermitTransfer persists the possibility of application before permission is sent.
func (s *Store) PermitTransfer(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE transfer_attempts SET phase='possible_apply'
		WHERE attempt_id=? AND phase='prepared'`, id)
	return changed(result, err, "transfer is not prepared")
}

// Transfer returns the original evidence even after the queue item is completed.
func (s *Store) Transfer(ctx context.Context, id string) (TransferAttempt, bool, error) {
	var a TransferAttempt
	var details []byte
	err := s.db.QueryRowContext(ctx, `SELECT attempt_id,queue_id,attempt,pair_id,relative_path,details,phase
		FROM transfer_attempts WHERE attempt_id=?`, id).Scan(&a.ID, &a.QueueID, &a.Attempt, &a.PairID, &a.Path, &details, &a.Phase)
	if errors.Is(err, sql.ErrNoRows) {
		return TransferAttempt{}, false, nil
	}
	if err != nil {
		return TransferAttempt{}, false, err
	}
	if err := json.Unmarshal(details, &a.Details); err != nil {
		return TransferAttempt{}, false, err
	}
	return a, true, nil
}

// PendingTransfers lists the evidence that must be reconciled before the
// corresponding paths may be dispatched again.
func (s *Store) PendingTransfers(ctx context.Context, pairID string) ([]TransferAttempt, error) {
	if pairID == "" {
		return nil, errors.New("pair ID is empty")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT attempt_id,queue_id,attempt,pair_id,relative_path,details,phase
		FROM transfer_attempts WHERE pair_id=? AND cleanup_pending=1 ORDER BY queue_id,attempt`, pairID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var attempts []TransferAttempt
	for rows.Next() {
		var a TransferAttempt
		var data []byte
		if err := rows.Scan(&a.ID, &a.QueueID, &a.Attempt, &a.PairID, &a.Path, &data, &a.Phase); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &a.Details); err != nil {
			return nil, err
		}
		attempts = append(attempts, a)
	}
	return attempts, rows.Err()
}

func (s *Store) FinishTransferCleanup(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE transfer_attempts SET cleanup_pending=0 WHERE attempt_id=? AND phase='confirmed'`, id)
	return changed(result, err, "transfer is not confirmed")
}

// AbandonTransfer is only safe after the caller has verified and cleaned up
// receiver-side artifacts and established that no application occurred.
func (s *Store) AbandonTransfer(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM transfer_attempts WHERE attempt_id=? AND phase!='confirmed'`, id)
	return changed(result, err, "transfer is absent or confirmed")
}

func (s *Store) RequireTransferVerification(ctx context.Context, id, attempt int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sync_queue SET status='needs_verification',retry_at=NULL
		WHERE id=? AND attempts=? AND status='running'`, id, attempt)
	return err
}

func (s *Store) SkipTransferSize(ctx context.Context, pair, path string, id, attempt int64) error {
	result, err := s.db.ExecContext(ctx, `UPDATE sync_queue SET status='retry_wait',retry_at=?,last_outcome='skipped_size_limit'
		WHERE id=? AND attempts=? AND pair_id=? AND relative_path=? AND status='running'`, timestamp(time.Now()), id, attempt, pair, path)
	return changed(result, err, "queue attempt has changed")
}

func (s *Store) ReleaseTransfer(ctx context.Context, a TransferAttempt) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE sync_audit SET outcome='reobserve',finished_at=? WHERE attempt_id=?`, timestamp(time.Now()), a.ID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM transfer_attempts WHERE attempt_id=? AND phase!='confirmed'`, a.ID)
	if err := changed(result, err, "no unresolved transfer"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM conflict_diffs WHERE attempt_id=?", a.ID); err != nil {
		return err
	}
	result, err = tx.ExecContext(ctx, `UPDATE sync_queue SET status='waiting',retry_at=NULL WHERE id=? AND attempts=? AND status IN ('running','needs_verification')`, a.QueueID, a.Attempt)
	if err := changed(result, err, "queue attempt changed"); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) RecordBackupReady(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sync_audit SET outcome='backup_ready' WHERE attempt_id=? AND outcome='started'`, id)
	return err
}
