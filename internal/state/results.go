package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type File struct {
	Kind    string
	Size    int64
	SHA256  [sha256.Size]byte
	ModTime time.Time
	Deleted bool
}

func (s *Store) Baseline(ctx context.Context, pairID, path string) (File, bool, error) {
	row := s.db.QueryRowContext(ctx, `SELECT kind, size, sha256, mtime, deleted FROM sync_files
		WHERE pair_id = ? AND relative_path = ?`, pairID, path)
	file, err := readBaseline(row)
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, false, nil
	}
	return file, err == nil, err
}

type BaselineEntry struct {
	Path string
	File
}

// Baselines reads the confirmed baselines and tombstones for a single pair.
func (s *Store) Baselines(ctx context.Context, pairID string) ([]BaselineEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT relative_path, kind, size, sha256, mtime, deleted
		FROM sync_files WHERE pair_id = ? ORDER BY relative_path`, pairID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []BaselineEntry
	for rows.Next() {
		var entry BaselineEntry
		entry.File, err = readBaseline(rows, &entry.Path)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

type rowScanner interface {
	Scan(...any) error
}

func readBaseline(row rowScanner, prefix ...any) (File, error) {
	var file File
	var hash []byte
	var modified string
	if err := row.Scan(append(prefix, &file.Kind, &file.Size, &hash, &modified, &file.Deleted)...); err != nil {
		return File{}, err
	}
	if len(hash) != len(file.SHA256) {
		return File{}, errors.New("stored SHA-256 has an invalid length")
	}
	copy(file.SHA256[:], hash)
	var err error
	file.ModTime, err = time.Parse(timestampLayout, modified)
	return file, err
}

type ConfirmedResult struct {
	QueueID                int64
	Attempt                int64  `json:"-"` // Claim token, excluded from the durable result fingerprint.
	TransferAttemptID      string `json:",omitempty"`
	Baseline               File
	ProgressGeneration     int64 // Zero leaves progress unchanged.
	InitialSyncCompletedAt *time.Time
}

// Apply records the result of a verified filesystem operation and completes
// exactly its queue item. The receipt permits a safe retry after an unknown commit.
func (s *Store) Apply(ctx context.Context, result ConfirmedResult) error {
	if result.QueueID <= 0 || result.Attempt <= 0 || result.Baseline.Kind == "" || result.Baseline.Size < 0 ||
		result.ProgressGeneration < 0 || (result.InitialSyncCompletedAt != nil && result.ProgressGeneration == 0) {
		return errors.New("invalid confirmed sync result")
	}
	result.Baseline.ModTime = result.Baseline.ModTime.UTC()
	if result.InitialSyncCompletedAt != nil {
		at := result.InitialSyncCompletedAt.UTC()
		result.InitialSyncCompletedAt = &at
	}
	payload, err := json.Marshal(result)
	if err != nil {
		return err
	}
	fingerprint := sha256.Sum256(payload)
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	recorded, err := checkReceipt(ctx, tx, result.QueueID, fingerprint[:])
	if err != nil || recorded {
		return err
	}
	if err := applyResult(ctx, tx, result, fingerprint[:]); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		// A failed SQLite COMMIT can leave its transaction open. Discard
		// this connection before checking what a fresh connection sees.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), busyTimeout)
		defer cancel()
		recorded, checkErr := checkReceipt(checkCtx, s.db, result.QueueID, fingerprint[:])
		if recorded && checkErr == nil {
			return nil
		}
		return errors.Join(fmt.Errorf("commit sync result: %w", err), checkErr)
	}
	return nil
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func checkReceipt(ctx context.Context, db rowQuerier, id int64, fingerprint []byte) (bool, error) {
	var previous []byte
	err := db.QueryRowContext(ctx, "SELECT fingerprint FROM sync_receipts WHERE queue_id = ?", id).Scan(&previous)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !bytes.Equal(previous, fingerprint) {
		return false, errors.New("queue item already has a different confirmed result")
	}
	return true, nil
}

func applyResult(ctx context.Context, tx *sql.Tx, result ConfirmedResult, fingerprint []byte) error {
	var pair, path string
	err := tx.QueryRowContext(ctx, `SELECT pair_id, relative_path FROM sync_queue
		WHERE id = ? AND attempts = ? AND status IN ('running','needs_verification')`,
		result.QueueID, result.Attempt).Scan(&pair, &path)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("queue attempt has changed or is not running or awaiting verification")
	}
	if err != nil {
		return err
	}
	event := Event{Pair: pair, Path: path, Kind: "baseline", Outcome: "confirmed", OperationID: fmt.Sprint(result.QueueID)}
	delta := Counters{Applied: 1}
	if result.TransferAttemptID != "" {
		var evidence []byte
		err := tx.QueryRowContext(ctx, `SELECT details FROM transfer_attempts
			WHERE attempt_id=? AND queue_id=? AND attempt=? AND pair_id=? AND relative_path=? AND phase='possible_apply'`,
			result.TransferAttemptID, result.QueueID, result.Attempt, pair, path).Scan(&evidence)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("transfer attempt is not eligible for confirmation")
		}
		if err != nil {
			return err
		}
		var details TransferDetails
		if err := json.Unmarshal(evidence, &details); err != nil {
			return err
		}
		if !sameTransferFile(details.Expected, result.Baseline) {
			return errors.New("confirmed baseline differs from transfer evidence")
		}
		event.Kind, event.OperationID = "create", result.TransferAttemptID
		switch {
		case details.Delete:
			event.Kind = "delete"
		case details.Destination != nil:
			event.Kind = "replace"
		}
		if !details.Delete {
			switch details.Direction {
			case "local-to-remote":
				delta.SentBytes = result.Baseline.Size
			case "remote-to-local":
				delta.ReceivedBytes = result.Baseline.Size
			}
		}
		if details.Conflict != "" {
			delta.Conflicts = 1
		}
		old, err := readBaseline(tx.QueryRowContext(ctx, `SELECT kind,size,sha256,mtime,deleted FROM sync_files
			WHERE pair_id=? AND relative_path=?`, pair, path))
		if errors.Is(err, sql.ErrNoRows) {
			if details.Baseline != nil {
				return errors.New("transfer baseline disappeared")
			}
		} else if err != nil {
			return err
		} else if details.Baseline == nil || !sameTransferFile(old, *details.Baseline) {
			return errors.New("transfer baseline changed")
		}
		update, err := tx.ExecContext(ctx, `UPDATE transfer_attempts SET phase='confirmed'
			WHERE attempt_id=? AND queue_id=? AND attempt=? AND pair_id=? AND relative_path=? AND phase='possible_apply'`,
			result.TransferAttemptID, result.QueueID, result.Attempt, pair, path)
		if err := changed(update, err, "transfer attempt is not eligible for confirmation"); err != nil {
			return err
		}
		if details.Destination != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE sync_audit SET outcome='confirmed',finished_at=? WHERE attempt_id=?`,
				timestamp(time.Now()), result.TransferAttemptID); err != nil {
				return err
			}
		}
	} else {
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM transfer_attempts
			WHERE pair_id=? AND relative_path=? AND phase!='confirmed'`, pair, path).Scan(&active); err != nil {
			return err
		}
		if active != 0 {
			return errors.New("path has an unresolved transfer attempt")
		}
	}
	file := result.Baseline
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sync_files(pair_id, relative_path, kind, size, sha256, mtime, deleted)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(pair_id, relative_path) DO UPDATE SET
			kind = excluded.kind, size = excluded.size, sha256 = excluded.sha256,
			mtime = excluded.mtime, deleted = excluded.deleted`,
		pair, path, file.Kind, file.Size, file.SHA256[:], timestamp(file.ModTime), file.Deleted); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sync_queue WHERE id = ?", result.QueueID); err != nil {
		return err
	}
	if result.ProgressGeneration != 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE pair_progress SET processed = processed + 1,
				process_total = CASE WHEN process_total > processed THEN process_total ELSE NULL END
			WHERE pair_id = ? AND generation = ?`, pair, result.ProgressGeneration); err != nil {
			return err
		}
	}
	if result.InitialSyncCompletedAt != nil {
		if _, err := completeInitialSync(ctx, tx, pair, result.ProgressGeneration, *result.InitialSyncCompletedAt); err != nil {
			return err
		}
	}
	if err := recordEvent(ctx, tx, event, delta); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO sync_receipts(queue_id, fingerprint) VALUES (?, ?)", result.QueueID, fingerprint)
	return err
}

func sameTransferFile(a, b File) bool {
	return a.Kind == b.Kind && a.Size == b.Size && a.SHA256 == b.SHA256 &&
		a.ModTime.Equal(b.ModTime) && a.Deleted == b.Deleted
}
