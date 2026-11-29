package state

import "context"

type RuntimeProgress struct {
	ScanTotal        *int64 `json:"scan_total"`
	ProcessTotal     *int64 `json:"process_total"`
	Scanned          int64  `json:"scanned"`
	Processed        int64  `json:"processed"`
	Pending          int64  `json:"pending_files"`
	InitialCompleted bool   `json:"initial_sync_completed"`
	SentBytes        int64  `json:"sent_bytes"`
	ReceivedBytes    int64  `json:"received_bytes"`
}

func (s *Store) RuntimeProgress(ctx context.Context, id string) (RuntimeProgress, error) {
	var p RuntimeProgress
	err := s.db.QueryRowContext(ctx, `SELECT g.scan_total,g.process_total,
		coalesce(g.scanned,0),coalesce(g.processed,0),
		(SELECT count(*) FROM sync_queue AS q WHERE q.pair_id=?1),
		r.initial_sync_completed_at IS NOT NULL,coalesce(m.sent_bytes,0),coalesce(m.received_bytes,0)
		FROM (SELECT ?1 AS pair_id) AS p
		LEFT JOIN pair_progress AS g USING(pair_id)
		LEFT JOIN pair_runtime_state AS r USING(pair_id)
		LEFT JOIN sync_metrics AS m USING(pair_id)`, id).Scan(
		&p.ScanTotal, &p.ProcessTotal, &p.Scanned, &p.Processed, &p.Pending, &p.InitialCompleted, &p.SentBytes, &p.ReceivedBytes)
	return p, err
}
