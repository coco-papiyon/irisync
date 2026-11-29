package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
)

const transferFeature = "transfer-new-file-v1"

var ErrTransferUnavailable = errors.New("agent does not provide the required transfer feature")

// TransferSession owns a single SSH process. Opening a session only negotiates
// capabilities; it does not authorize any path or modify remote data.
type TransferSession struct {
	in          io.WriteCloser
	out         io.ReadCloser
	cmd         *exec.Cmd
	cancel      context.CancelFunc
	stopClosing func() bool
	once        sync.Once
	used        atomic.Bool
}

// OpenTransferSession starts the fixed agent command with strict host-key
// checking and requires explicit transfer feature negotiation.
func OpenTransferSession(ctx context.Context, connection config.SSH) (*TransferSession, error) {
	return openTransferCommand(ctx, "ssh", sshArgs(connection)...)
}

func openTransferCommand(ctx context.Context, executable string, args ...string) (*TransferSession, error) {
	return openAgentCommand(ctx, transferFeature, executable, args...)
}

func openAgentCommand(ctx context.Context, feature, executable string, args ...string) (*TransferSession, error) {
	sessionCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(sessionCtx, executable, args...)
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, ErrConnection
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		cancel()
		return nil, ErrConnection
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrConnection
	}
	s := &TransferSession{in: in, out: out, cmd: cmd, cancel: cancel}
	s.stopClosing = context.AfterFunc(sessionCtx, func() { _ = in.Close(); _ = out.Close() })
	err = phase(sessionCtx, cancel, negotiationTimeout, func() error {
		request := hello()
		request.Features = append(request.Features, feature)
		if err := writeMessage(in, request); err != nil {
			return ErrConnection
		}
		reply, _, err := readMessage(out)
		if errors.Is(err, ErrProtocol) {
			return err
		}
		if err != nil {
			return ErrConnection
		}
		if reply.Type == "failure" && reply.Code == "incompatible" {
			return ErrIncompatible
		}
		if reply.Type != "hello" {
			return ErrProtocol
		}
		if !compatible(reply) {
			return ErrIncompatible
		}
		if !slices.Contains(reply.Features, feature) {
			if feature == watchFeature || feature == watchIdentityFeature {
				return ErrWatchUnavailable
			}
			return ErrTransferUnavailable
		}
		return nil
	})
	if err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("negotiate with agent: %w", err)
	}
	return s, nil
}

// Close interrupts pending I/O and waits for the SSH child to exit.
func (s *TransferSession) Close() error {
	s.once.Do(func() {
		s.stopClosing()
		_ = s.in.Close()
		_ = s.out.Close()
		timer := time.AfterFunc(shutdownTimeout, s.cancel)
		_ = s.cmd.Wait()
		timer.Stop()
		s.cancel()
	})
	return nil
}
