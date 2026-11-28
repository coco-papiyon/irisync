package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
)

type failReader struct{}

func (failReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestReceive(t *testing.T) {
	data := bytes.Repeat([]byte("irisync"), 10000)
	hash := sha256.Sum256(data)
	for _, tc := range []struct {
		name        string
		src         io.Reader
		size, limit int64
		hash        [32]byte
		want        error
	}{
		{"multiple chunks", bytes.NewReader(data), int64(len(data)), int64(len(data)), hash, nil},
		{"unlimited", bytes.NewReader(data), int64(len(data)), 0, hash, nil},
		{"empty", bytes.NewReader(nil), 0, 0, sha256.Sum256(nil), nil},
		{"limit", bytes.NewReader(data), int64(len(data)), int64(len(data) - 1), hash, ErrSizeLimit},
		{"truncated", bytes.NewReader(data[:2]), int64(len(data)), 0, hash, ErrSizeMismatch},
		{"excess", bytes.NewReader(data), int64(len(data) - 1), 0, hash, ErrSizeMismatch},
		{"digest", bytes.NewReader(data), int64(len(data)), 0, [32]byte{}, ErrHashMismatch},
		{"disconnected", failReader{}, int64(len(data)), 0, hash, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dst bytes.Buffer
			err := Receive(context.Background(), &dst, tc.src, tc.size, tc.limit, tc.hash)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if int64(dst.Len()) > tc.size || (tc.limit > 0 && int64(dst.Len()) > tc.limit) {
				t.Fatal("wrote past bound")
			}
			if err == nil && !bytes.Equal(dst.Bytes(), data) && tc.name != "empty" {
				t.Fatal("content differs")
			}
		})
	}
	if err := Receive(context.Background(), failWriter{}, bytes.NewReader(data), int64(len(data)), 0, hash); err == nil {
		t.Fatal("write failure ignored")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Receive(ctx, io.Discard, bytes.NewReader(data), int64(len(data)), 0, hash); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}
