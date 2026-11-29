package syncplan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/remote"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/textdiff"
)

func (e Executor) saveConflictDiff(ctx context.Context, pair config.Pair, request remote.TransferRequest, local, agent scan.Observation) {
	captureCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	diff, reason := captureConflictDiff(captureCtx, pair, request, local, agent)
	cancel()
	if err := e.Store.SaveConflictDiff(ctx, request.ID, reason, diff); err != nil && ctx.Err() == nil && e.TelemetryError != nil {
		e.TelemetryError()
	}
}

func captureConflictDiff(ctx context.Context, pair config.Pair, request remote.TransferRequest, local, agent scan.Observation) (string, string) {
	for _, side := range []scan.Observation{local, agent} {
		if side.File != nil && side.File.Size > textdiff.MaxInput {
			return "", "limit_exceeded"
		}
	}
	left, err := readLocalConflict(ctx, pair.LocalPath, request.Path, local)
	if err != nil {
		return "", "snapshot_unavailable"
	}
	var right bytes.Buffer
	if agent.File != nil {
		request.Direction, request.RootID, request.Expected = remote.Download, agent.RootID, *agent.File
		request.Delete, request.Previous, request.Limit = false, nil, textdiff.MaxInput
		session, err := remote.OpenTransferSession(ctx, pair.SSH)
		if err != nil {
			return "", "snapshot_unavailable"
		}
		defer session.Close()
		if err := session.Fetch(ctx, request, &right); err != nil {
			return "", "snapshot_unavailable"
		}
	}
	return textdiff.Unified(left, right.Bytes())
}

func readLocalConflict(ctx context.Context, root, path string, obs scan.Observation) ([]byte, error) {
	if obs.File == nil {
		return nil, nil
	}
	source, err := scan.OpenSource(root, path, *obs.File)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	id, err := source.RootIdentity()
	if err != nil || id != obs.RootID {
		return nil, errors.New("conflict root changed")
	}
	raw, err := io.ReadAll(io.LimitReader(source, textdiff.MaxInput+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != obs.File.Size || sha256.Sum256(raw) != obs.File.SHA256 {
		return nil, errors.New("conflict content changed")
	}
	if err := source.Verify(ctx); err != nil {
		return nil, err
	}
	return raw, nil
}
