// Package transfer contains the checked building blocks for file transfers.
package transfer

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
)

var (
	ErrSizeLimit    = errors.New("transfer exceeds size limit")
	ErrSizeMismatch = errors.New("transfer size differs from declaration")
	ErrHashMismatch = errors.New("transfer SHA-256 differs from declaration")
)

// Receive copies one complete stream into an already-created temporary file.
// The caller must not publish the file until it has also checked its source,
// destination, persistence, and recovery evidence. Zero limit is unlimited.
// A byte beyond either bound is detected before it can reach the writer.
func Receive(ctx context.Context, dst io.Writer, src io.Reader, size, limit int64, expected [sha256.Size]byte) error {
	if size < 0 || limit < 0 {
		return ErrSizeMismatch
	}
	if limit > 0 && size > limit {
		return ErrSizeLimit
	}
	digest := sha256.New()
	buf := make([]byte, 32*1024)
	var received int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining := size - received
		// Read at most one extra byte; never write any excess to the file.
		want := int64(len(buf))
		if remaining < want {
			want = remaining + 1
		}
		n, readErr := src.Read(buf[:int(want)])
		if n < 0 || n > int(want) {
			return errors.New("invalid stream reader")
		}
		if int64(n) > remaining {
			return ErrSizeMismatch
		}
		if n > 0 {
			written, err := dst.Write(buf[:n])
			if written < 0 || written > n {
				return errors.New("invalid stream writer")
			}
			if written > 0 {
				_, _ = digest.Write(buf[:written])
				received += int64(written)
			}
			if err != nil {
				return err
			}
			if written != n {
				return io.ErrShortWrite
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				return readErr
			}
			break
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	if received != size {
		return ErrSizeMismatch
	}
	if actual := digest.Sum(nil); !equalHash(actual, expected) {
		return ErrHashMismatch
	}
	return nil
}

func equalHash(actual []byte, expected [sha256.Size]byte) bool {
	return len(actual) == sha256.Size && [sha256.Size]byte(actual) == expected
}
