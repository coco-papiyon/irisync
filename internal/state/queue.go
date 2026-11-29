package state

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/coco-papiyon/irisync/internal/scan"
)

type QueueStatus string

const (
	Waiting           QueueStatus = "waiting"
	InProgress        QueueStatus = "running"
	RetryWait         QueueStatus = "retry_wait"
	NeedsVerification QueueStatus = "needs_verification"
)

// ErrQueueNotReady indicates that the item could not be claimed in its current state.
var ErrQueueNotReady = errors.New("queue item is not ready")

type QueueItem struct {
	ID       int64
	PairID   string
	Path     string
	Status   QueueStatus
	Attempts int64
	RetryAt  *time.Time
}

func (s *Store) Enqueue(ctx context.Context, pairID, path string) (int64, error) {
	if pairID == "" {
		return 0, errors.New("pair ID is empty")
	}
	if err := scan.ValidateRelativePath(path); err != nil {
		return 0, err
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO sync_queue(pair_id, relative_path)
		VALUES (?, ?) RETURNING id`, pairID, path).Scan(&id)
	return id, err
}

func (s *Store) Queue(ctx context.Context, pairID string) ([]QueueItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, relative_path, status, attempts, retry_at
		FROM sync_queue WHERE pair_id = ? ORDER BY id`, pairID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []QueueItem
	for rows.Next() {
		item := QueueItem{PairID: pairID}
		var retry sql.NullString
		if err := rows.Scan(&item.ID, &item.Path, &item.Status, &item.Attempts, &retry); err != nil {
			return nil, err
		}
		if retry.Valid {
			at, err := time.Parse(timestampLayout, retry.String)
			if err != nil {
				return nil, err
			}
			item.RetryAt = &at
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// EnsureQueued reuses the earliest outstanding item for this path. Running
// and unverified items keep their ownership and are never reset by events.
func (s *Store) EnsureQueued(ctx context.Context, pairID, path string) (int64, error) {
	if pairID == "" {
		return 0, errors.New("pair ID is empty")
	}
	if err := scan.ValidateRelativePath(path); err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO sync_queue(pair_id,relative_path)
		SELECT ?,? WHERE NOT EXISTS(SELECT 1 FROM sync_queue WHERE pair_id=? AND relative_path=?)`, pairID, path, pairID, path); err != nil {
		return 0, err
	}
	var id int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM sync_queue WHERE pair_id=? AND relative_path=? ORDER BY id LIMIT 1`, pairID, path).Scan(&id); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// DeferVerifiedWork schedules only an attempt for which no unverified
// transfer exists. A newer attempt or verified receipt is left untouched.
func (s *Store) DeferVerifiedWork(ctx context.Context, id, attempt int64, at time.Time) (bool, error) {
	rows, err := s.db.ExecContext(ctx, `UPDATE sync_queue SET status='retry_wait',retry_at=? WHERE id=? AND attempts=?
		AND status IN ('running','waiting','retry_wait')
		AND NOT EXISTS(SELECT 1 FROM transfer_attempts WHERE queue_id=? AND phase!='confirmed')`,
		timestamp(at), id, attempt, id)
	if err != nil {
		return false, err
	}
	n, err := rows.RowsAffected()
	return n != 0, err
}

func (s *Store) FinishUnchanged(ctx context.Context, id, attempt int64) error {
	rows, err := s.db.ExecContext(ctx, `DELETE FROM sync_queue WHERE id=? AND attempts=? AND status='running'
		AND NOT EXISTS(SELECT 1 FROM transfer_attempts WHERE queue_id=? AND phase!='confirmed')`, id, attempt, id)
	return changed(rows, err, "queue item cannot be completed as unchanged")
}

// ResetWatchClaims runs only after the pair's worker has stopped. A claim
// alone is safe to observe again; a durable transfer needs verification.
func (s *Store) ResetWatchClaims(ctx context.Context, pairID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sync_queue SET status=CASE WHEN EXISTS(
		SELECT 1 FROM transfer_attempts WHERE queue_id=sync_queue.id AND phase!='confirmed'
	) THEN 'needs_verification' ELSE 'waiting' END WHERE pair_id=? AND status IN ('running', 'needs_verification')`, pairID)
	return err
}

// Claim returns the attempt number to use when finalizing or retrying the work.
func (s *Store) Claim(ctx context.Context, id int64, now time.Time) (int64, error) {
	var attempt int64
	err := s.db.QueryRowContext(ctx, `UPDATE sync_queue
		SET status = 'running', attempts = attempts + 1, retry_at = NULL
		WHERE id = ? AND (status = 'waiting' OR (status = 'retry_wait' AND retry_at <= ?))
			AND NOT EXISTS (SELECT 1 FROM sync_queue AS earlier
				WHERE earlier.pair_id = sync_queue.pair_id AND earlier.relative_path = sync_queue.relative_path
					AND earlier.id < sync_queue.id)
			AND NOT EXISTS (SELECT 1 FROM transfer_attempts AS transfer
				WHERE transfer.pair_id = sync_queue.pair_id AND transfer.relative_path = sync_queue.relative_path
					AND transfer.phase != 'confirmed')
		RETURNING attempts`, id, timestamp(now)).Scan(&attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrQueueNotReady
	}
	return attempt, err
}

func (s *Store) ScheduleRetry(ctx context.Context, id, attempt int64, at time.Time) error {
	result, err := s.db.ExecContext(ctx, `UPDATE sync_queue SET status = 'retry_wait', retry_at = ?
		WHERE id = ? AND attempts = ? AND status = 'running'`, timestamp(at), id, attempt)
	return changed(result, err, "queue attempt is not running or has changed")
}

func (s *Store) RetryIfRunning(ctx context.Context, id, attempt int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sync_queue SET status='waiting',retry_at=NULL WHERE id=? AND attempts=? AND status='running'
		AND NOT EXISTS(SELECT 1 FROM transfer_attempts WHERE queue_id=? AND phase!='confirmed')`, id, attempt, id)
	return err
}

// RecoverInterrupted is called at controller startup, before dispatching work.
func (s *Store) RecoverInterrupted(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "UPDATE sync_queue SET status = 'needs_verification' WHERE status = 'running'")
	return err
}

// RequeueVerified lets the engine retry after it verifies the filesystem state.
func (s *Store) RequeueVerified(ctx context.Context, id, attempt int64) error {
	result, err := s.db.ExecContext(ctx, `UPDATE sync_queue SET status = 'waiting'
		WHERE id = ? AND attempts = ? AND status = 'needs_verification'`, id, attempt)
	return changed(result, err, "queue attempt does not need verification or has changed")
}
