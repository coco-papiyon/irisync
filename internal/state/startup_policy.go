package state

import (
	"context"
	"errors"
)

const schemaV6 = `
CREATE TABLE pair_startup_policy (
    pair_id TEXT PRIMARY KEY NOT NULL,
    mode TEXT NOT NULL CHECK (mode IN ('start','stop','restore'))
);
`

func (s *Store) StartupPolicies(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT pair_id,mode FROM pair_startup_policy")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	policies := make(map[string]string)
	for rows.Next() {
		var pair, mode string
		if err := rows.Scan(&pair, &mode); err != nil {
			return nil, err
		}
		policies[pair] = mode
	}
	return policies, rows.Err()
}

func (s *Store) SetStartupPolicy(ctx context.Context, pair, mode string) error {
	if pair == "" {
		return errors.New("empty pair ID")
	}
	if mode == "" {
		_, err := s.db.ExecContext(ctx, "DELETE FROM pair_startup_policy WHERE pair_id=?", pair)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO pair_startup_policy(pair_id,mode) VALUES (?,?)
		ON CONFLICT(pair_id) DO UPDATE SET mode=excluded.mode`, pair, mode)
	return err
}
