package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// ReceiverRecord binds receiver-side evidence to the exact transfer request.
type ReceiverRecord struct {
	Request                       []byte
	RootID, ParentID, Identity    string
	HasProof, Published, Rejected bool
	Mutation                      *ReceiverMutation
}

type ReceiverMutation struct {
	AreaID, OldID, BackupID string
	BackupReady, MayMove    bool
}

func (s *Store) Receiver(ctx context.Context) (ReceiverRecord, bool, error) {
	var r ReceiverRecord
	var mutation []byte
	err := s.db.QueryRowContext(ctx, `SELECT request,root_id,parent_id,identity,has_proof,published,rejected,mutation FROM transfer_receiver WHERE id=1`).
		Scan(&r.Request, &r.RootID, &r.ParentID, &r.Identity, &r.HasProof, &r.Published, &r.Rejected, &mutation)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	if err == nil && len(mutation) > 0 {
		err = json.Unmarshal(mutation, &r.Mutation)
	}
	return r, err == nil, err
}

func (s *Store) BeginReceiver(ctx context.Context, r ReceiverRecord) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO transfer_receiver(id,request,root_id,parent_id,rejected) VALUES(1,?,?,?,?)`, r.Request, r.RootID, r.ParentID, r.Rejected)
	return err
}

func (s *Store) SaveReceiver(ctx context.Context, r ReceiverRecord) error {
	data, err := json.Marshal(r.Mutation)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE transfer_receiver SET identity=?,has_proof=?,published=?,rejected=?,mutation=? WHERE id=1`, r.Identity, r.HasProof, r.Published, r.Rejected, data)
	return changed(result, err, "receiver attempt missing")
}
