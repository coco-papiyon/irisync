package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const schemaV5 = `
CREATE TABLE sync_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    pair_id TEXT NOT NULL,
    at TEXT NOT NULL,
    kind TEXT NOT NULL,
    outcome TEXT NOT NULL,
    path TEXT NOT NULL,
    operation_id TEXT NOT NULL,
    error_code TEXT NOT NULL
);
CREATE INDEX sync_events_pair ON sync_events(pair_id, id);
CREATE INDEX sync_events_at ON sync_events(at);
CREATE INDEX sync_audit_unresolved ON sync_audit(pair_id, relative_path) WHERE outcome='unresolved';
CREATE TABLE sync_metrics (
    pair_id TEXT PRIMARY KEY NOT NULL,
    applied INTEGER NOT NULL DEFAULT 0,
    failed INTEGER NOT NULL DEFAULT 0,
    skipped_size INTEGER NOT NULL DEFAULT 0,
    excluded_observations INTEGER NOT NULL DEFAULT 0,
    sent_bytes INTEGER NOT NULL DEFAULT 0,
    received_bytes INTEGER NOT NULL DEFAULT 0,
    jobs INTEGER NOT NULL DEFAULT 0,
    job_ms INTEGER NOT NULL DEFAULT 0,
    conflicts INTEGER NOT NULL DEFAULT 0,
    reconnects INTEGER NOT NULL DEFAULT 0,
    errors INTEGER NOT NULL DEFAULT 0,
    last_success TEXT NOT NULL DEFAULT ''
);
`

type Event struct {
	ID          int64  `json:"id"`
	Pair        string `json:"pair_id"`
	Generation  int64  `json:"archived_generation,omitempty"`
	At          string `json:"at"`
	Kind        string `json:"kind"`
	Outcome     string `json:"outcome"`
	Path        string `json:"path,omitempty"`
	OperationID string `json:"operation_id,omitempty"`
	ErrorCode   string `json:"error_code,omitempty"`
}

type Counters struct {
	Applied              int64 `json:"applied_files"`
	Failed               int64 `json:"failed_attempts"`
	SkippedSize          int64 `json:"size_skip_attempts"`
	ExcludedObservations int64 `json:"excluded_observations"`
	SentBytes            int64 `json:"sent_bytes"`
	ReceivedBytes        int64 `json:"received_bytes"`
	Jobs                 int64 `json:"jobs"`
	JobMilliseconds      int64 `json:"job_milliseconds"`
	Conflicts            int64 `json:"conflicts"`
	Reconnects           int64 `json:"reconnects"`
	Errors               int64 `json:"errors"`
}

type PairMetrics struct {
	Pair       string `json:"pair_id"`
	Generation int64  `json:"archived_generation,omitempty"`
	Counters
	LastSuccess      string `json:"last_success,omitempty"`
	Pending          int64  `json:"pending_files"`
	Scanned          int64  `json:"scanned"`
	Processed        int64  `json:"processed"`
	ScanTotal        *int64 `json:"scan_total,omitempty"`
	ProcessTotal     *int64 `json:"process_total,omitempty"`
	InitialCompleted string `json:"initial_sync_completed_at,omitempty"`
}

func (s *Store) RecordEvent(ctx context.Context, event Event, delta Counters) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := recordEvent(ctx, tx, event, delta); err != nil {
		return err
	}
	return tx.Commit()
}

func recordEvent(ctx context.Context, tx *sql.Tx, event Event, delta Counters) error {
	if event.At == "" {
		event.At = timestamp(time.Now())
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sync_events(pair_id,at,kind,outcome,path,operation_id,error_code)
		VALUES(?,?,?,?,?,?,?)`, event.Pair, event.At, event.Kind, event.Outcome, event.Path, event.OperationID, event.ErrorCode); err != nil {
		return err
	}
	if delta == (Counters{}) {
		return nil
	}
	var success string
	if delta.Applied != 0 {
		success = event.At
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO sync_metrics(pair_id,applied,failed,skipped_size,excluded_observations,
		sent_bytes,received_bytes,jobs,job_ms,conflicts,reconnects,errors,last_success)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(pair_id) DO UPDATE SET
		applied=applied+excluded.applied, failed=failed+excluded.failed, skipped_size=skipped_size+excluded.skipped_size,
		excluded_observations=excluded_observations+excluded.excluded_observations, sent_bytes=sent_bytes+excluded.sent_bytes,
		received_bytes=received_bytes+excluded.received_bytes, jobs=jobs+excluded.jobs, job_ms=job_ms+excluded.job_ms,
		conflicts=conflicts+excluded.conflicts, reconnects=reconnects+excluded.reconnects, errors=errors+excluded.errors,
		last_success=max(last_success, excluded.last_success)`, event.Pair, delta.Applied, delta.Failed, delta.SkippedSize,
		delta.ExcludedObservations, delta.SentBytes, delta.ReceivedBytes, delta.Jobs, delta.JobMilliseconds, delta.Conflicts, delta.Reconnects, delta.Errors, success)
	return err
}

// PruneEvents removes only ordinary events strictly older than the cutoff.
func (s *Store) PruneEvents(ctx context.Context, cutoff time.Time) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sync_events WHERE at < ?", timestamp(cutoff))
	return err
}

func validPage(before int64, limit int) error {
	if before < 0 || limit < 1 || limit > 500 {
		return errors.New("invalid history page")
	}
	return nil
}

func (s *Store) History(ctx context.Context, pair string, before int64, limit int) ([]Event, error) {
	return s.history(ctx, pair, "", "", before, limit)
}

func (s *Store) FileHistory(ctx context.Context, pair, path string, before int64, limit int) ([]Event, error) {
	return s.history(ctx, pair, path, "file", before, limit)
}

func (s *Store) OperationHistory(ctx context.Context, pair string, before int64, limit int) ([]Event, error) {
	return s.history(ctx, pair, "", "operation", before, limit)
}

func (s *Store) history(ctx context.Context, pair, path, kind string, before int64, limit int) ([]Event, error) {
	if err := validPage(before, limit); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT e.id,coalesce(a.pair_id,e.pair_id),coalesce(a.id,0),
		e.at,e.kind,e.outcome,e.path,e.operation_id,e.error_code
		FROM sync_events AS e LEFT JOIN pair_archives AS a ON e.pair_id=(char(0)||'archive:'||a.id)
		WHERE (?1='' OR coalesce(a.pair_id,e.pair_id)=?1) AND (?2=0 OR e.id<?2)
		  AND (?4='' OR e.path=?4)
		  AND (?5='' OR (?5='file' AND e.path!='') OR (?5='operation' AND e.kind GLOB 'http_*'))
		ORDER BY e.id DESC LIMIT ?3`, pair, before, limit, path, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Event, 0)
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.Pair, &e.Generation, &e.At, &e.Kind, &e.Outcome, &e.Path, &e.OperationID, &e.ErrorCode); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) Metrics(ctx context.Context, pair string) ([]PairMetrics, error) {
	rows, err := s.db.QueryContext(ctx, `WITH pairs(pair_id) AS (
		SELECT pair_id FROM sync_metrics UNION SELECT pair_id FROM pair_runtime_state
		UNION SELECT pair_id FROM pair_progress UNION SELECT pair_id FROM sync_queue
	)
	SELECT coalesce(a.pair_id,p.pair_id),coalesce(a.id,0),
		coalesce(m.applied,0),coalesce(m.failed,0),coalesce(m.skipped_size,0),coalesce(m.excluded_observations,0),
		coalesce(m.sent_bytes,0),coalesce(m.received_bytes,0),coalesce(m.jobs,0),coalesce(m.job_ms,0),
		coalesce(m.conflicts,0),coalesce(m.reconnects,0),coalesce(m.errors,0),coalesce(m.last_success,''),
		(SELECT count(*) FROM sync_queue AS q WHERE q.pair_id=p.pair_id),
		coalesce(g.scanned,0),coalesce(g.processed,0),g.scan_total,g.process_total,coalesce(r.initial_sync_completed_at,'')
	FROM pairs AS p LEFT JOIN sync_metrics AS m USING(pair_id) LEFT JOIN pair_progress AS g USING(pair_id)
	LEFT JOIN pair_runtime_state AS r USING(pair_id)
	LEFT JOIN pair_archives AS a ON p.pair_id=(char(0)||'archive:'||a.id)
	WHERE ?1='' OR coalesce(a.pair_id,p.pair_id)=?1 ORDER BY 1,2`, pair)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PairMetrics, 0)
	for rows.Next() {
		var m PairMetrics
		if err := rows.Scan(&m.Pair, &m.Generation, &m.Applied, &m.Failed, &m.SkippedSize, &m.ExcludedObservations,
			&m.SentBytes, &m.ReceivedBytes, &m.Jobs, &m.JobMilliseconds, &m.Conflicts, &m.Reconnects, &m.Errors, &m.LastSuccess,
			&m.Pending, &m.Scanned, &m.Processed, &m.ScanTotal, &m.ProcessTotal, &m.InitialCompleted); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

type ConflictHistory struct {
	ID         int64  `json:"id"`
	Pair       string `json:"pair_id"`
	Generation int64  `json:"archived_generation,omitempty"`
	Started    string `json:"started_at"`
	Finished   string `json:"finished_at,omitempty"`
	Attempt    string `json:"operation_id"`
	Path       string `json:"path"`
	Side       string `json:"backup_side,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Outcome    string `json:"outcome"`
	Reviewed   bool   `json:"reviewed"`
}

// ObserveConflict retains the first unresolved observation for this path and
// reason in a pair generation. Repeated scans do not add another conflict.
func (s *Store) ObserveConflict(ctx context.Context, event Event, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	details, err := json.Marshal(struct{ Conflict string }{reason})
	if err != nil {
		return err
	}
	event.At = timestamp(time.Now())
	result, err := tx.ExecContext(ctx, `INSERT INTO sync_audit(attempt_id,pair_id,relative_path,started_at,directory_side,details,outcome)
		SELECT ?,?,?,?,'',?,'unresolved' WHERE NOT EXISTS (
			SELECT 1 FROM sync_audit WHERE pair_id=? AND relative_path=? AND outcome='unresolved' AND details=?
		)`, event.OperationID, event.Pair, event.Path, event.At, details, event.Pair, event.Path, details)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		if err := recordEvent(ctx, tx, event, Counters{Conflicts: 1}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Conflicts(ctx context.Context, pair string, before int64, limit int) ([]ConflictHistory, error) {
	if err := validPage(before, limit); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT h.rowid,coalesce(a.pair_id,h.pair_id),coalesce(a.id,0),
		h.started_at,coalesce(h.finished_at,''),h.attempt_id,h.relative_path,h.directory_side,h.details,h.outcome,h.reviewed
		FROM sync_audit AS h LEFT JOIN pair_archives AS a ON h.pair_id=(char(0)||'archive:'||a.id)
		WHERE (?1='' OR coalesce(a.pair_id,h.pair_id)=?1) AND (?2=0 OR h.rowid<?2)
		ORDER BY h.rowid DESC LIMIT ?3`, pair, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ConflictHistory, 0)
	for rows.Next() {
		var h ConflictHistory
		var raw []byte
		if err := rows.Scan(&h.ID, &h.Pair, &h.Generation, &h.Started, &h.Finished, &h.Attempt, &h.Path, &h.Side, &raw, &h.Outcome, &h.Reviewed); err != nil {
			return nil, err
		}
		var details struct{ Conflict string }
		if err := json.Unmarshal(raw, &details); err != nil {
			return nil, err
		}
		h.Reason = details.Conflict
		out = append(out, h)
	}
	return out, rows.Err()
}
