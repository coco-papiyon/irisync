package remote

import (
	"context"
	"errors"

	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
)

func sameObservation(a, b *scan.File) bool {
	return a != nil && b != nil && a.Path == b.Path && a.Size == b.Size && a.SHA256 == b.SHA256 && a.ModTime.Equal(b.ModTime)
}

func (r Receiver) prepareMutation(ctx context.Context, s *Staged) (_ *Staged, retErr error) {
	area, err := s.target.OpenBackup(r.Backup, true)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			area.Close()
		}
	}()
	old, err := s.target.Existing(ctx, *s.request.Previous)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			_ = old.Close()
		}
	}()
	root, err := area.Identity()
	if err != nil {
		return nil, err
	}
	id, err := scan.ArtifactIdentity(old)
	if err != nil {
		return nil, err
	}
	m := &state.ReceiverMutation{AreaID: root, OldID: id}
	s.evidence.Mutation = m
	if err := s.db.SaveReceiver(ctx, s.evidence); err != nil {
		return nil, err
	}
	err = area.Create(ctx, s.request.backupName(), old, *s.request.Previous, func(id string) error {
		m.BackupID = id
		return s.db.SaveReceiver(ctx, s.evidence)
	})
	if err != nil {
		return nil, err
	}
	m.BackupReady = true
	if err := s.db.SaveReceiver(ctx, s.evidence); err != nil {
		return nil, err
	}
	s.old, s.area = old, area
	return s, nil
}

func (s *Staged) moveExisting(ctx context.Context) error {
	m := s.evidence.Mutation
	if m == nil || !m.BackupReady || s.old == nil || s.area == nil {
		return ErrProtocol
	}
	if err := s.area.Verify(ctx, s.request.backupName(), m.BackupID, *s.request.Previous); err != nil {
		return err
	}
	m.MayMove = true
	if err := s.db.SaveReceiver(ctx, s.evidence); err != nil {
		return err
	}
	if err := s.target.MoveExisting(ctx, s.old, s.request.oldName(), *s.request.Previous); err != nil {
		return errors.Join(ErrResultUnknown, err)
	}
	if err := s.target.VerifyMoved(ctx, s.request.oldName(), m.OldID, *s.request.Previous); err != nil {
		return errors.Join(ErrResultUnknown, err)
	}
	return nil
}

func (r Receiver) reconcileMutation(ctx context.Context, req TransferRequest, step string, db *state.Store, e state.ReceiverRecord) (RecoveryStatus, error) {
	target, err := scan.OpenTarget(r.Root, req.Path, false)
	if err != nil {
		return "", err
	}
	defer target.Close()
	root, parent, err := target.Identities()
	if err != nil {
		return "", err
	}
	if root != e.RootID || parent != e.ParentID {
		return "", scan.ErrOwnership
	}
	temp, proof := req.Names()
	cleanupStages := func() error { return errors.Join(target.Remove(temp, e.Identity), target.Remove(proof, e.Identity)) }
	m := e.Mutation
	if m == nil {
		if step == "cleanup" || e.Published {
			return "", scan.ErrOwnership
		}
		if err := verifyOldName(ctx, target, req, ""); err != nil {
			return "", err
		}
		if step == "discard" {
			return Rejected, cleanupStages()
		}
		return Rejected, nil
	}
	area, err := target.OpenBackup(r.Backup, step != "inspect")
	if err != nil {
		return "", err
	}
	defer area.Close()
	areaID, err := area.Identity()
	if err != nil {
		return "", err
	}
	if areaID != m.AreaID {
		return "", scan.ErrOwnership
	}
	if m.BackupReady {
		if err := area.Verify(ctx, req.backupName(), m.BackupID, *req.Previous); err != nil {
			return "", err
		}
	}
	if step == "cleanup" {
		if !e.Published || !m.BackupReady {
			return "", scan.ErrOwnership
		}
		missing, err := target.MissingArtifact(req.oldName())
		if err != nil {
			return "", err
		}
		if !missing {
			if err := target.VerifyMoved(ctx, req.oldName(), m.OldID, *req.Previous); err != nil {
				return "", err
			}
		}
		return Cleaned, errors.Join(cleanupStages(), target.Remove(req.oldName(), m.OldID))
	}
	if !m.MayMove || !e.Published {
		missing, err := target.MissingArtifact(req.oldName())
		if err != nil {
			return "", err
		}
		if missing {
			if err := verifyOldName(ctx, target, req, m.OldID); err != nil {
				return "", err
			}
			if step == "discard" {
				if !m.BackupReady {
					if err := area.RemovePartial(req.backupName(), m.BackupID); err != nil {
						return "", err
					}
				}
				return Rejected, cleanupStages()
			}
			return Rejected, nil
		}
	}
	if !m.MayMove || !m.BackupReady {
		return "", scan.ErrOwnership
	}
	if err := target.VerifyMoved(ctx, req.oldName(), m.OldID, *req.Previous); err != nil {
		return "", err
	}
	if !req.Delete && !e.Published && target.Absent() == nil {
		// Both reserved names must still identify the validated staging
		// object. If the temp was already consumed, its publication is
		// ambiguous and the old file must stay in quarantine.
		if err := target.VerifyMoved(ctx, temp, e.Identity, req.Expected); err != nil {
			return "", err
		}
		if err := target.VerifyMoved(ctx, proof, e.Identity, req.Expected); err != nil {
			return "", err
		}
		if step == "discard" {
			if err := target.RestoreMoved(ctx, req.oldName(), m.OldID, *req.Previous); err != nil {
				return "", err
			}
			return Rejected, cleanupStages()
		}
		return Rejected, nil
	}
	if step == "discard" {
		return "", scan.ErrOwnership
	}
	if req.Delete {
		if err := target.Absent(); err != nil {
			return "", err
		}
		if err := target.SyncParent(); err != nil {
			return "", err
		}
	} else {
		if !e.HasProof {
			return "", scan.ErrOwnership
		}
		if err := target.VerifyPublished(ctx, proof, e.Identity, req.Expected); err != nil {
			return "", err
		}
	}
	e.Published = true
	return Applied, db.SaveReceiver(ctx, e)
}

func verifyOldName(ctx context.Context, target *scan.Target, req TransferRequest, id string) error {
	f, err := target.Existing(ctx, *req.Previous)
	if err != nil {
		return err
	}
	defer f.Close()
	if id != "" {
		identified, err := scan.ArtifactIdentity(f)
		if err != nil {
			return err
		}
		if identified != id {
			return scan.ErrOwnership
		}
	}
	return nil
}
