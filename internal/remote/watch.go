package remote

import (
	"context"
	"errors"
	"io"
	"slices"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/scan"
)

const watchFeature = "watch-changes-v1"

var ErrWatchUnavailable = errors.New("agent does not support filesystem monitoring")

func Watch(ctx context.Context, pair config.Pair, request TransferRequest) (scan.Watch, error) {
	args := append([]string{"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3"}, sshArgs(pair.SSH)...)
	s, err := openAgentCommand(ctx, watchFeature, "ssh", args...)
	if err != nil {
		return scan.Watch{}, err
	}
	return startWatch(ctx, s, request)
}

func startWatch(ctx context.Context, s *TransferSession, request TransferRequest) (scan.Watch, error) {
	if !request.valid() || !s.used.CompareAndSwap(false, true) {
		s.Close()
		return scan.Watch{}, ErrProtocol
	}
	var rootID string
	err := phase(ctx, s.cancel, scanTimeout, func() error {
		if err := sendControl(s.in, "watch", request.ID, &request, nil); err != nil {
			return err
		}
		msg, _, err := readMessage(s.out)
		if err != nil {
			return err
		}
		if msg.Type == "failure" && msg.Code == "watch-rescan" {
			return scan.ErrWatchRescan
		}
		if msg.Type == "failure" && msg.Code == "watch-denied" {
			return ErrWatchUnavailable
		}
		if msg.Type != "watch-ready" {
			return ErrProtocol
		}
		rootID = msg.Root
		return nil
	})
	if err != nil {
		s.Close()
		return scan.Watch{}, err
	}
	events := make(chan scan.Change, 256)
	failures := make(chan error, 1)
	go func() {
		defer close(events)
		defer close(failures)
		defer s.Close()
		for {
			m, _, err := readMessage(s.out)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				failures <- errors.Join(scan.ErrWatchRescan, err)
				return
			}
			if m.Type == "failure" && m.Code == "watch-rescan" {
				failures <- scan.ErrWatchRescan
				return
			}
			if m.Type == "failure" && m.Code == "watch-overflow" {
				failures <- errors.Join(scan.ErrWatchRescan, scan.ErrWatchOverflow)
				return
			}
			if (m.Type != "watch-change" && m.Type != "watch-subtree") || scan.ValidateRelativePath(m.Root) != nil {
				failures <- errors.Join(scan.ErrWatchRescan, ErrProtocol)
				return
			}
			select {
			case events <- scan.Change{Path: m.Root, Subtree: m.Type == "watch-subtree"}:
			case <-ctx.Done():
				return
			default:
				failures <- errors.Join(scan.ErrWatchRescan, scan.ErrWatchOverflow)
				return
			}
		}
	}()
	return scan.Watch{Events: events, Errors: failures, RootID: rootID}, nil
}

func serveWatch(ctx context.Context, in io.ReadCloser, out io.Writer, policy TransferPolicy) error {
	m, _, err := readMessage(in)
	if err != nil {
		return err
	}
	if m.Type != "transfer" || m.Transfer.Step != "watch" || m.Transfer.Request == nil || m.Transfer.Observation != nil {
		return ErrProtocol
	}
	req := *m.Transfer.Request
	rule, ok := policy[req.Pair]
	if !ok || !req.valid() || req.ID != m.Transfer.ID || req.Root != rule.Root || !slices.Contains(rule.Directions, req.Direction) {
		return writeMessage(out, message{Type: "failure", Code: "watch-denied"})
	}
	filter, err := scan.NewFilter(req.Exclude)
	if err != nil {
		return writeMessage(out, message{Type: "failure", Code: "watch-denied"})
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A watch accepts no further requests. EOF from SSH stops it even
	// when the watched tree is idle.
	go func() {
		var next [1]byte
		_, _ = in.Read(next[:])
		cancel()
	}()
	watcher, err := scan.WatchRoot(ctx, rule.Root, filter)
	if err != nil {
		return writeMessage(out, message{Type: "failure", Code: "watch-rescan"})
	}
	if err := writeMessage(out, message{Type: "watch-ready", Root: watcher.RootID}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-watcher.Errors:
			if errors.Is(err, scan.ErrWatchOverflow) {
				return writeMessage(out, message{Type: "failure", Code: "watch-overflow"})
			}
			return writeMessage(out, message{Type: "failure", Code: "watch-rescan"})
		case e, ok := <-watcher.Events:
			if !ok {
				select {
				case err := <-watcher.Errors:
					if errors.Is(err, scan.ErrWatchOverflow) {
						return writeMessage(out, message{Type: "failure", Code: "watch-overflow"})
					}
				default:
				}
				return writeMessage(out, message{Type: "failure", Code: "watch-rescan"})
			}
			kind := "watch-change"
			if e.Subtree {
				kind = "watch-subtree"
			}
			if err := writeMessage(out, message{Type: kind, Root: e.Path}); err != nil {
				return err
			}
		}
	}
}
