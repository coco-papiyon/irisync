package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/coco-papiyon/irisync/internal/scan"
)

type PairRoots [2]scan.RootIdentity

func (r PairRoots) Valid() bool {
	for _, root := range r {
		if len(root.IDs) == 0 || !root.Valid(root.IDs[0]) {
			return false
		}
	}
	return true
}

func (r PairRoots) SameDirectories(other PairRoots) bool {
	if !r.Valid() || !other.Valid() {
		return false
	}
	for i, root := range r {
		if root.Host != other[i].Host || root.IDs[0] != other[i].IDs[0] {
			return false
		}
	}
	return true
}

type PairConfigChange struct {
	ID      string
	Roots   PairRoots
	Desired Desired
	Archive bool
}

var ErrPairTransferPending = errors.New("pair still has unverified transfers or pending cleanup")

func (s *Store) PairRoots(ctx context.Context, id string) (PairRoots, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, "SELECT identities FROM pair_roots WHERE pair_id=?", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return PairRoots{}, nil
	}
	if err != nil {
		return PairRoots{}, err
	}
	var roots PairRoots
	if err := json.Unmarshal(raw, &roots); err != nil || !roots.Valid() {
		return PairRoots{}, errors.New("invalid stored pair roots")
	}
	return roots, nil
}

// A connected worker may finish its claimed jobs while a reload drains it.
// The archive transaction checks all attempts again after the drain.
func (s *Store) CheckPairCanArchive(ctx context.Context, id string, drainActive bool) error {
	return checkPairCanArchive(ctx, s.db, id, drainActive)
}

func (s *Store) PairHasHistory(ctx context.Context, id string) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM pair_progress WHERE pair_id=?1) OR
		EXISTS(SELECT 1 FROM sync_files WHERE pair_id=?1) OR
		EXISTS(SELECT 1 FROM sync_queue WHERE pair_id=?1) OR
		EXISTS(SELECT 1 FROM transfer_attempts WHERE pair_id=?1) OR
		EXISTS(SELECT 1 FROM sync_audit WHERE pair_id=?1) OR
		EXISTS(SELECT 1 FROM pair_runtime_state WHERE pair_id=?1 AND initial_sync_completed_at IS NOT NULL)`, id).Scan(&found)
	return found, err
}

func checkPairCanArchive(ctx context.Context, db rowQuerier, id string, drainActive bool) error {
	var pending bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM transfer_attempts AS attempt
		LEFT JOIN sync_queue AS queue ON queue.id=attempt.queue_id AND queue.attempts=attempt.attempt
		WHERE attempt.pair_id=? AND (attempt.phase!='confirmed' OR attempt.cleanup_pending!=0)
		  AND (NOT ? OR (attempt.phase!='confirmed' AND coalesce(queue.status,'')!='running'))
	)`, id, drainActive).Scan(&pending)
	if err == nil && pending {
		return ErrPairTransferPending
	}
	return err
}

// ApplyPairConfig commits all changed pair bindings and any archived state together.
// Callers must drain workers for each archived pair before calling it.
func (s *Store) ApplyPairConfig(ctx context.Context, changes []PairConfigChange) error {
	if len(changes) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, change := range changes {
		if change.ID == "" || !change.Roots.Valid() {
			return errors.New("invalid configured pair binding")
		}
		if change.Archive {
			if err := archivePair(ctx, tx, change.ID); err != nil {
				return fmt.Errorf("pair %q: %w", change.ID, err)
			}
		}
		raw, err := json.Marshal(change.Roots)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO pair_roots(pair_id,identities) VALUES (?,?) ON CONFLICT(pair_id) DO UPDATE SET identities=excluded.identities", change.ID, raw); err != nil {
			return err
		}
		if change.Desired != "" {
			if _, err := tx.ExecContext(ctx, "INSERT INTO pair_runtime_state(pair_id,desired_state) VALUES (?,?) ON CONFLICT(pair_id) DO UPDATE SET desired_state=excluded.desired_state", change.ID, change.Desired); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func archivePair(ctx context.Context, tx *sql.Tx, id string) error {
	if err := checkPairCanArchive(ctx, tx, id, false); err != nil {
		return err
	}
	var revision int64
	if err := tx.QueryRowContext(ctx, "INSERT INTO pair_archives(pair_id,archived_at) VALUES (?,?) RETURNING id", id, timestamp(time.Now())).Scan(&revision); err != nil {
		return err
	}
	// Configured IDs reject NUL; archived IDs remain addressable via pair_archives.
	archived := fmt.Sprintf("\x00archive:%d", revision)
	for _, table := range []string{"pair_runtime_state", "pair_progress", "sync_files", "sync_queue", "transfer_attempts", "sync_audit", "pair_roots", "sync_events", "sync_metrics"} {
		if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET pair_id=? WHERE pair_id=?", archived, id); err != nil {
			return err
		}
	}
	return nil
}
