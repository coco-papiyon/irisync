package remote

import (
	"context"
	"errors"
	"io"
	"sync/atomic"

	"github.com/coco-papiyon/irisync/internal/scan"
)

var ErrResultUnknown = errors.New("transfer publication result needs verification")

func (s *TransferSession) Inventory(ctx context.Context, r TransferRequest) (inventory scan.Inventory, err error) {
	if !r.valid() {
		return inventory, ErrProtocol
	}
	err = s.run(ctx, func() error {
		if err := sendControl(s.in, "inventory", r.ID, &r, nil); err != nil {
			if errors.Is(err, ErrProtocol) {
				return err
			}
			return ErrDisconnected
		}
		first, _, err := readMessage(s.out)
		if err != nil {
			if errors.Is(err, ErrProtocol) {
				return err
			}
			return ErrDisconnected
		}
		if first.Type != "inventory-root" {
			return ErrProtocol
		}
		inventory.RootID = first.Root
		inventory.Result, err = receiveInventory(s.out, &inventory.Directories)
		return err
	})
	if err != nil {
		return scan.Inventory{}, err
	}
	inventory.Complete = true
	return inventory, nil
}

func (s *TransferSession) run(ctx context.Context, fn func() error) error {
	if !s.used.CompareAndSwap(false, true) {
		return ErrProtocol
	}
	defer s.Close()
	return phase(ctx, s.cancel, transferTimeout, fn)
}

func (s *TransferSession) Observe(ctx context.Context, r TransferRequest) (obs scan.Observation, err error) {
	if !r.valid() {
		return obs, ErrProtocol
	}
	err = s.run(ctx, func() error {
		if err := sendControl(s.in, "observe", r.ID, &r, nil); err != nil {
			return err
		}
		res, err := receiveControl(s.out, r.ID)
		if err != nil {
			return err
		}
		if res.Step != "observed" || res.Observation == nil || res.Observation.RootID == "" {
			return ErrProtocol
		}
		obs = *res.Observation
		if obs.Other && obs.File != nil || obs.File != nil && (obs.File.Path != r.Path || obs.File.Size < 0) {
			return ErrProtocol
		}
		if obs.Precision != 1 && obs.Precision != 100 {
			return ErrProtocol
		}
		return nil
	})
	return obs, err
}

// Upload streams one source to the agent, calling permit only after both sides
// have checked the data. From that point unexpected errors require recovery.
func (s *TransferSession) Upload(ctx context.Context, req, source TransferRequest, localRoot string, permit func() error) error {
	if req.Direction != Upload || !req.validFile() || (!req.Delete && !source.validFile()) || permit == nil {
		return ErrProtocol
	}
	var permitted atomic.Bool
	err := s.run(ctx, func() error {
		step := "stage"
		if req.mutation() {
			step = "mutation-" + step
		}
		if err := sendControl(s.in, step, req.ID, &req, nil); err != nil {
			return err
		}
		if err := expectControl(s.out, req.ID, "ready"); err != nil {
			return err
		}
		if !req.Delete {
			if err := sendRootFile(ctx, s.in, localRoot, source); err != nil {
				return err
			}
		}
		if err := expectControl(s.out, req.ID, "staged"); err != nil {
			return err
		}
		if err := permit(); err != nil {
			return err
		}
		permitted.Store(true)
		if err := sendControl(s.in, "permit", req.ID, nil, nil); err != nil {
			return err
		}
		return expectControl(s.out, req.ID, "applied")
	})
	if err != nil && permitted.Load() && !errors.Is(err, scan.ErrTargetExists) {
		return errors.Join(ErrResultUnknown, err)
	}
	return err
}

// Fetch copies agent bytes to a staging writer and requires a separate final
// source verification frame before returning success.
func (s *TransferSession) Fetch(ctx context.Context, req TransferRequest, dst io.Writer) error {
	if req.Direction != Download || !req.validFile() {
		return ErrProtocol
	}
	return s.run(ctx, func() error {
		if err := sendControl(s.in, "fetch", req.ID, &req, nil); err != nil {
			return err
		}
		if err := receiveTransferData(ctx, s.out, dst, req.ID, req.Expected.Size, req.Limit, req.Expected.SHA256); err != nil {
			return err
		}
		return expectControl(s.out, req.ID, "verified")
	})
}

func (s *TransferSession) Reconcile(ctx context.Context, req TransferRequest, step string) (result RecoveryStatus, err error) {
	if req.Direction != Upload || !req.validFile() {
		return "", ErrProtocol
	}
	switch step {
	case "inspect", "cleanup", "discard":
	default:
		return "", ErrProtocol
	}
	if req.mutation() {
		step = "mutation-" + step
	}
	err = s.run(ctx, func() error {
		if err := sendControl(s.in, step, req.ID, &req, nil); err != nil {
			return err
		}
		ctrl, err := receiveControl(s.out, req.ID)
		if err != nil {
			return err
		}
		if ctrl.Observation != nil {
			return ErrProtocol
		}
		result = RecoveryStatus(ctrl.Step)
		switch result {
		case Applied, Absent, Cleaned, Rejected:
			return nil
		}
		return ErrProtocol
	})
	return result, err
}
