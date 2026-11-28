package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
)

type RecoveryStatus string

const (
	Applied  RecoveryStatus = "applied"
	Absent   RecoveryStatus = "absent"
	Cleaned  RecoveryStatus = "cleaned"
	Rejected RecoveryStatus = "rejected"
)

type Receiver struct {
	Root, Ledger string
	Backup       scan.BackupPolicy
}

type Staged struct {
	request  TransferRequest
	target   *scan.Target
	db       *state.Store
	evidence state.ReceiverRecord
	file     *os.File
	area     *scan.BackupArea
	old      *os.File
}

func (s *Staged) Close() {
	if s.old != nil {
		_ = s.old.Close()
		s.old = nil
	}
	if s.area != nil {
		s.area.Close()
		s.area = nil
	}
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	if s.target != nil {
		s.target.Close()
		s.target = nil
	}
	if s.db != nil {
		_ = s.db.Close()
		s.db = nil
	}
}

func (r Receiver) openLedger(ctx context.Context, req TransferRequest) (*state.Store, error) {
	if err := validateLedger(r.Root, r.Ledger); err != nil {
		return nil, err
	}
	return state.Open(ctx, filepath.Join(r.Ledger, req.ID+".sqlite3"))
}

// Stage stages and verifies bytes but cannot publish without an explicit call.
func (r Receiver) Stage(ctx context.Context, req TransferRequest, receive func(io.Writer) error) (_ *Staged, retErr error) {
	if !req.validFile() {
		return nil, ErrProtocol
	}
	db, err := r.openLedger(ctx, req)
	if err != nil {
		return nil, err
	}
	var t *scan.Target
	var f *os.File
	var e state.ReceiverRecord
	var recorded bool
	temp, proof := req.Names()
	defer func() {
		if retErr == nil {
			return
		}
		if f != nil {
			_ = f.Close()
		}
		if recorded && e.Identity != "" {
			retErr = errors.Join(retErr, t.Remove(temp, e.Identity))
			if e.HasProof {
				retErr = errors.Join(retErr, t.Remove(proof, e.Identity))
			}
		}
		if t != nil {
			t.Close()
		}
		_ = db.Close()
	}()
	_, found, err := db.Receiver(ctx)
	if err != nil {
		return nil, err
	}
	if found {
		return nil, errors.New("receiver attempt already exists")
	}
	obs, err := scan.Observe(ctx, r.Root, req.Path)
	if err != nil {
		return nil, err
	}
	if obs.RootID != req.RootID {
		return nil, scan.ErrOwnership
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if req.mutation() && (!sameObservation(obs.File, req.Previous) || obs.Other) {
		return nil, scan.ErrOwnership
	}
	if !req.mutation() && (obs.File != nil || obs.Other) {
		// No parent or artifact has been opened for writing. Preserve the
		// rejection so the controller can reobserve even after disconnection.
		if err := db.BeginReceiver(ctx, state.ReceiverRecord{Request: raw, RootID: obs.RootID, Rejected: true}); err != nil {
			return nil, err
		}
		return nil, scan.ErrTargetExists
	}
	t, err = scan.OpenTarget(r.Root, req.Path, !req.mutation())
	if err != nil {
		return nil, err
	}
	rootID, parentID, err := t.Identities()
	if err != nil {
		return nil, err
	}
	if rootID != req.RootID {
		return nil, scan.ErrOwnership
	}
	e = state.ReceiverRecord{Request: raw, RootID: rootID, ParentID: parentID}
	if err = db.BeginReceiver(ctx, e); err != nil {
		return nil, err
	}
	if req.Delete {
		return r.prepareMutation(ctx, &Staged{request: req, target: t, db: db, evidence: e})
	}
	if req.mutation() {
		f, err = t.CreateStaging(temp)
	} else {
		f, err = t.Create(temp)
	}
	if err != nil {
		return nil, err
	}
	e.Identity, err = scan.ArtifactIdentity(f)
	if err != nil {
		return nil, err
	}
	if err = db.SaveReceiver(ctx, e); err != nil {
		return nil, err
	}
	recorded = true
	if err = receive(f); err != nil {
		return nil, err
	}
	if err = t.VerifyTemp(ctx, f, req.Expected); err != nil {
		return nil, err
	}
	id, err := t.Link(f, temp, proof)
	if err != nil {
		return nil, err
	}
	if id != e.Identity {
		return nil, scan.ErrOwnership
	}
	e.HasProof = true
	if err = db.SaveReceiver(ctx, e); err != nil {
		return nil, err
	}
	staged := &Staged{request: req, target: t, db: db, evidence: e, file: f}
	if req.mutation() {
		return r.prepareMutation(ctx, staged)
	}
	return staged, nil
}

func (s *Staged) Discard() error {
	if s.evidence.Published || s.evidence.Mutation != nil && s.evidence.Mutation.MayMove {
		return ErrResultUnknown
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.discard(ctx)
}

func (s *Staged) discard(ctx context.Context) error {
	// Persist the definitive no-publication result before dropping the
	// proof. A crash during cleanup must leave a retryable rejection.
	rejected := s.evidence
	rejected.Rejected = true
	if err := s.db.SaveReceiver(ctx, rejected); err != nil {
		return err
	}
	s.evidence = rejected
	temp, proof := s.request.Names()
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	return errors.Join(s.target.Remove(temp, s.evidence.Identity), s.target.Remove(proof, s.evidence.Identity))
}

func (s *Staged) Publish(ctx context.Context) error {
	if s.evidence.Rejected || s.evidence.Published || (!s.request.Delete && s.file == nil) {
		return ErrProtocol
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	temp, proof := s.request.Names()
	if s.request.mutation() {
		if err := s.moveExisting(ctx); err != nil {
			return err
		}
		if s.request.Delete {
			if err := s.target.Absent(); err != nil {
				return errors.Join(ErrResultUnknown, err)
			}
			s.evidence.Published = true
			return s.db.SaveReceiver(ctx, s.evidence)
		}
	}
	if err := s.target.Publish(s.file, temp); err != nil {
		if s.request.mutation() {
			return errors.Join(ErrResultUnknown, err)
		}
		return err
	}
	if err := s.target.VerifyPublished(ctx, proof, s.evidence.Identity, s.request.Expected); err != nil {
		return errors.Join(ErrResultUnknown, err)
	}
	s.evidence.Published = true
	return s.db.SaveReceiver(ctx, s.evidence)
}

func (r Receiver) accept(ctx context.Context, in io.Reader, out io.Writer, req TransferRequest) error {
	staged, err := r.Stage(ctx, req, func(dst io.Writer) error {
		if err := sendControl(out, "ready", req.ID, nil, nil); err != nil {
			return err
		}
		return receiveTransferData(ctx, in, dst, req.ID, req.Expected.Size, req.Limit, req.Expected.SHA256)
	})
	if err != nil {
		return replyFailure(out, req.ID, err)
	}
	defer staged.Close()
	if req.Delete {
		if err := sendControl(out, "ready", req.ID, nil, nil); err != nil {
			return errors.Join(err, staged.Discard())
		}
	}
	if err := sendControl(out, "staged", req.ID, nil, nil); err != nil {
		return errors.Join(err, staged.Discard())
	}
	if err := expectControl(in, req.ID, "permit"); err != nil {
		return errors.Join(err, staged.Discard())
	}
	if err := staged.Publish(ctx); err != nil {
		if errors.Is(err, scan.ErrTargetExists) && !errors.Is(err, ErrResultUnknown) {
			err = errors.Join(err, staged.Discard())
		}
		return replyFailure(out, req.ID, err)
	}
	return sendControl(out, "applied", req.ID, nil, nil)
}

func replyFailure(out io.Writer, id string, err error) error {
	if errors.Is(err, scan.ErrTargetExists) && !errors.Is(err, ErrResultUnknown) {
		return sendControl(out, "exists", id, nil, nil)
	}
	return sendControl(out, "failed", id, nil, nil)
}

func (r Receiver) Reconcile(ctx context.Context, req TransferRequest, step string) (RecoveryStatus, error) {
	if !req.validFile() {
		return "", ErrProtocol
	}
	return r.reconcile(ctx, req, step)
}

func (r Receiver) reconcile(ctx context.Context, req TransferRequest, step string) (RecoveryStatus, error) {
	db, err := r.openLedger(ctx, req)
	if err != nil {
		return "", err
	}
	defer db.Close()
	e, found, err := db.Receiver(ctx)
	if err != nil {
		return "", err
	}
	if !found {
		obs, err := scan.Observe(ctx, r.Root, req.Path)
		if err != nil {
			return "", err
		}
		if obs.RootID == req.RootID && obs.File == nil && !obs.Other && step != "cleanup" {
			t, err := scan.OpenTarget(r.Root, req.Path, false)
			if errors.Is(err, fs.ErrNotExist) {
				return Absent, nil
			}
			if err != nil {
				return "", err
			}
			defer t.Close()
			a, b := req.Names()
			if err := errors.Join(t.Remove(a, ""), t.Remove(b, "")); err != nil {
				return "", err
			}
			return Absent, nil
		}
		return "", scan.ErrOwnership
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(raw, e.Request) {
		return "", scan.ErrOwnership
	}
	if req.mutation() {
		return r.reconcileMutation(ctx, req, step, db, e)
	}
	if e.Rejected && e.ParentID == "" && step != "cleanup" {
		obs, err := scan.Observe(ctx, r.Root, req.Path)
		if err != nil {
			return "", err
		}
		if obs.RootID != e.RootID {
			return "", scan.ErrOwnership
		}
		return Rejected, nil
	}
	t, err := scan.OpenTarget(r.Root, req.Path, false)
	if err != nil {
		return "", err
	}
	defer t.Close()
	root, parent, err := t.Identities()
	if err != nil {
		return "", err
	}
	if root != e.RootID || parent != e.ParentID {
		return "", scan.ErrOwnership
	}
	temp, proof := req.Names()
	if step == "cleanup" {
		if !e.Published {
			return "", scan.ErrOwnership
		}
		// The controller has committed its receipt. Only remove proven artifacts.
		return Cleaned, errors.Join(t.Remove(temp, e.Identity), t.Remove(proof, e.Identity))
	}
	if e.Rejected {
		if step == "discard" {
			if err := errors.Join(t.Remove(temp, e.Identity), t.Remove(proof, e.Identity)); err != nil {
				return "", err
			}
		}
		return Rejected, nil
	}
	if err := t.Absent(); err == nil {
		if e.Published {
			return "", scan.ErrOwnership
		}
		if step == "discard" {
			if err := errors.Join(t.Remove(temp, e.Identity), t.Remove(proof, e.Identity)); err != nil {
				return "", err
			}
		}
		return Absent, nil
	} else if !errors.Is(err, scan.ErrTargetExists) {
		return "", err
	}
	if !e.HasProof || step == "discard" {
		return "", scan.ErrOwnership
	}
	if err := t.VerifyPublished(ctx, proof, e.Identity, req.Expected); err != nil {
		return "", err
	}
	e.Published = true
	return Applied, db.SaveReceiver(ctx, e)
}
