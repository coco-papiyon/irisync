package remote

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestTransferSessionNegotiationAndClose(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s, err := openTransferCommand(context.Background(), exe, "--remote-fixture", "transfer")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := openTransferCommand(context.Background(), exe, "--remote-fixture", "agent"); !errors.Is(err, ErrTransferUnavailable) {
		t.Fatalf("scan-only agent: %v", err)
	}
	if _, err := openTransferCommand(context.Background(), exe, "--remote-fixture", "version"); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("incompatible agent: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if _, err := openTransferCommand(ctx, exe, "--remote-fixture", "silent"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("negotiation cancellation: %v", err)
	}
}
