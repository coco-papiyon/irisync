package state

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

const schemaV7 = `
CREATE TABLE conflict_diffs (
    attempt_id TEXT PRIMARY KEY NOT NULL,
    reason TEXT NOT NULL CHECK (reason IN ('','binary','unsupported_encoding','limit_exceeded','snapshot_unavailable')),
    body TEXT NOT NULL CHECK (length(CAST(body AS BLOB)) <= 65536),
    CHECK (reason='' OR body='')
);
`

var ErrUnknownConflict = errors.New("unknown conflict")
var ErrUnknownGeneration = errors.New("unknown pair generation")

type FileMetadata struct {
	SHA256     string    `json:"sha256"`
	Size       int64     `json:"size"`
	ModifiedAt time.Time `json:"modified_at"`
}

func fileMetadata(file File) *FileMetadata {
	return &FileMetadata{SHA256: hex.EncodeToString(file.SHA256[:]), Size: file.Size, ModifiedAt: file.ModTime.UTC()}
}

type ConflictDetail struct {
	ConflictHistory
	Local  *FileMetadata `json:"local"`
	Remote *FileMetadata `json:"remote"`
	Winner *string       `json:"winner"`
}

func (s *Store) Conflict(ctx context.Context, attempt string) (ConflictDetail, error) {
	var result ConflictDetail
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT h.rowid,coalesce(a.pair_id,h.pair_id),coalesce(a.id,0),
		h.started_at,coalesce(h.finished_at,''),h.attempt_id,h.relative_path,h.directory_side,h.details,h.outcome,h.reviewed
		FROM sync_audit AS h LEFT JOIN pair_archives AS a ON h.pair_id=(char(0)||'archive:'||a.id)
		WHERE h.attempt_id=?`, attempt).Scan(&result.ID, &result.Pair, &result.Generation, &result.Started, &result.Finished,
		&result.Attempt, &result.Path, &result.Side, &raw, &result.Outcome, &result.Reviewed)
	if errors.Is(err, sql.ErrNoRows) {
		return result, ErrUnknownConflict
	}
	if err != nil {
		return result, err
	}
	var details TransferDetails
	if err := json.Unmarshal(raw, &details); err != nil {
		return result, err
	}
	result.Reason = details.Conflict
	var source, destination *FileMetadata
	if details.Source.Kind != "" && !details.Delete {
		source = fileMetadata(details.Source)
	}
	if details.Destination != nil {
		destination = fileMetadata(*details.Destination)
	}
	var winner string
	switch details.Direction {
	case "local-to-remote":
		result.Local, result.Remote, winner = source, destination, "local"
	case "remote-to-local":
		result.Local, result.Remote, winner = destination, source, "remote"
	}
	if winner != "" && result.Outcome == "confirmed" {
		result.Winner = &winner
	}
	return result, nil
}

func (s *Store) ReviewConflict(ctx context.Context, attempt string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var pair string
	var reviewed bool
	err = tx.QueryRowContext(ctx, "SELECT pair_id,reviewed FROM sync_audit WHERE attempt_id=?", attempt).Scan(&pair, &reviewed)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnknownConflict
	}
	if err != nil || reviewed {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sync_audit SET reviewed=1 WHERE attempt_id=?", attempt); err != nil {
		return err
	}
	if err := recordEvent(ctx, tx, Event{Pair: pair, Kind: "http_review", Outcome: "succeeded", OperationID: attempt}, Counters{}); err != nil {
		return err
	}
	return tx.Commit()
}

type ConflictDiff struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	Diff      string `json:"diff,omitempty"`
}

// SaveConflictDiff attaches optional evidence before publication. Its reader
// exposes the evidence only after the existing audit row confirms.
func (s *Store) SaveConflictDiff(ctx context.Context, attempt, reason, diff string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO conflict_diffs(attempt_id,reason,body)
		SELECT ?,?,? WHERE EXISTS (SELECT 1 FROM sync_audit WHERE attempt_id=? AND outcome='started')`, attempt, reason, diff, attempt)
	return err
}

func (s *Store) ConflictDiff(ctx context.Context, attempt string) (ConflictDiff, error) {
	result := ConflictDiff{Reason: "snapshot_unavailable"}
	var reason, body sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT d.reason,d.body FROM sync_audit AS a
		LEFT JOIN conflict_diffs AS d ON d.attempt_id=a.attempt_id AND a.outcome='confirmed'
		WHERE a.attempt_id=?`, attempt).Scan(&reason, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return result, ErrUnknownConflict
	}
	if err == nil && reason.Valid {
		result = ConflictDiff{Available: reason.String == "", Reason: reason.String, Diff: body.String}
	}
	return result, err
}

type PairFile struct {
	Path        string        `json:"path"`
	Baseline    *FileMetadata `json:"baseline"`
	Deleted     bool          `json:"deleted"`
	QueueStatus QueueStatus   `json:"queue_status,omitempty"`
}

func (s *Store) PairFiles(ctx context.Context, pair string, generation int64, after string, limit int) ([]PairFile, error) {
	if err := validPage(generation, limit); err != nil {
		return nil, err
	}
	if generation != 0 {
		err := s.db.QueryRowContext(ctx, "SELECT char(0)||'archive:'||id FROM pair_archives WHERE id=? AND pair_id=?", generation, pair).Scan(&pair)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUnknownGeneration
		}
		if err != nil {
			return nil, err
		}
	}
	rows, err := s.db.QueryContext(ctx, `WITH paths(relative_path) AS (
		SELECT relative_path FROM sync_files WHERE pair_id=?1 AND relative_path>?2
		UNION SELECT relative_path FROM sync_queue WHERE pair_id=?1 AND relative_path>?2
	)
	SELECT p.relative_path,f.kind,f.size,f.sha256,f.mtime,coalesce(f.deleted,0),coalesce((
		SELECT status FROM sync_queue AS q WHERE q.pair_id=?1 AND q.relative_path=p.relative_path ORDER BY id LIMIT 1
	),'') FROM paths AS p LEFT JOIN sync_files AS f ON f.pair_id=?1 AND f.relative_path=p.relative_path
	ORDER BY p.relative_path LIMIT ?3`, pair, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PairFile, 0)
	for rows.Next() {
		var f PairFile
		var kind, modified sql.NullString
		var size sql.NullInt64
		var hash []byte
		if err := rows.Scan(&f.Path, &kind, &size, &hash, &modified, &f.Deleted, &f.QueueStatus); err != nil {
			return nil, err
		}
		if kind.Valid {
			at, err := time.Parse(timestampLayout, modified.String)
			if err != nil {
				return nil, err
			}
			f.Baseline = &FileMetadata{SHA256: hex.EncodeToString(hash), Size: size.Int64, ModifiedAt: at}
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
