package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/transfer"
)

func TestTransferFrameStream(t *testing.T) {
	data := bytes.Repeat([]byte("sync"), 20000)
	hash := sha256.Sum256(data)
	makeStream := func(end bool, attempt string) *bytes.Buffer {
		var wire bytes.Buffer
		for i := 0; i < len(data); i += transferChunk {
			end := min(i+transferChunk, len(data))
			if err := writeTransferFrame(&wire, transferFrame{Type: "data", Attempt: attempt, Data: data[i:end]}); err != nil {
				t.Fatal(err)
			}
		}
		if end {
			if err := writeTransferFrame(&wire, transferFrame{Type: "end", Attempt: attempt}); err != nil {
				t.Fatal(err)
			}
		}
		return &wire
	}
	for _, tc := range []struct {
		name        string
		wire        *bytes.Buffer
		size, limit int64
		want        error
	}{
		{"complete", makeStream(true, "a"), int64(len(data)), 0, nil},
		{"wrong attempt", makeStream(true, "b"), int64(len(data)), 0, ErrProtocol},
		{"missing end", makeStream(false, "a"), int64(len(data)), 0, ErrDisconnected},
		{"too much", makeStream(true, "a"), int64(len(data) - 1), 0, transfer.ErrSizeMismatch},
		{"limit", makeStream(true, "a"), int64(len(data)), 2, transfer.ErrSizeLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			err := receiveTransferData(context.Background(), tc.wire, &output, "a", tc.size, tc.limit, hash)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if int64(output.Len()) > tc.size {
				t.Fatal("wrote beyond declared size")
			}
			if err == nil && !bytes.Equal(output.Bytes(), data) {
				t.Fatal("content differs")
			}
		})
	}
}

type changingWriter struct {
	bytes.Buffer
	path string
	err  error
}

func (w *changingWriter) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	f, decodeErr := readTransferFrame(bytes.NewReader(p))
	if decodeErr == nil && f.Type == "end" {
		w.err = os.WriteFile(w.path, []byte("other"), 0600)
	}
	return n, err
}

func TestSendObservedFileRechecksSource(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "file")
	if err := os.WriteFile(path, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := scan.Scan(context.Background(), root)
	if err != nil || len(result.Files) != 1 {
		t.Fatalf("scan: %+v %v", result, err)
	}
	var wire bytes.Buffer
	if err := sendObservedFile(context.Background(), &wire, root, "a", result.Files[0], 0); err != nil {
		t.Fatal(err)
	}
	var received bytes.Buffer
	if err := receiveTransferData(context.Background(), &wire, &received, "a", 5, 0, result.Files[0].SHA256); err != nil {
		t.Fatal(err)
	}
	if received.String() != "first" {
		t.Fatalf("received %q", received.String())
	}
	changing := &changingWriter{path: path}
	if err := sendObservedFile(context.Background(), changing, root, "b", result.Files[0], 0); err == nil {
		t.Fatal("changed source accepted")
	}
	if changing.err != nil {
		t.Fatal(changing.err)
	}
}

func TestTransferFrameRejectsUnexpectedShape(t *testing.T) {
	for _, body := range []string{
		`{"type":"data","attempt":"a","data":"","other":1}`,
		`{"type":"end","attempt":"a","data":"YQ=="}`,
		`{"type":"permit","attempt":"a"}`,
		`{"type":"data","attempt":"a","data":"YQ=="} {}`,
		`{"type":"end","type":"end","attempt":"a"}`,
	} {
		var wire bytes.Buffer
		_ = binary.Write(&wire, binary.BigEndian, uint32(len(body)))
		wire.WriteString(body)
		if _, err := readTransferFrame(&wire); !errors.Is(err, ErrProtocol) {
			t.Fatalf("%s: %v", body, err)
		}
	}
}

func TestSendTransferData(t *testing.T) {
	data := bytes.Repeat([]byte("test"), 20000)
	hash := sha256.Sum256(data)
	var wire, received bytes.Buffer
	if err := sendTransferData(context.Background(), &wire, bytes.NewReader(data), "id", int64(len(data)), 0, hash); err != nil {
		t.Fatal(err)
	}
	if err := receiveTransferData(context.Background(), &wire, &received, "id", int64(len(data)), 0, hash); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, received.Bytes()) {
		t.Fatal("stream changed")
	}
	for _, tc := range []struct {
		size int64
		hash [32]byte
		want error
	}{
		{int64(len(data) - 1), hash, transfer.ErrSizeMismatch},
		{int64(len(data) + 1), hash, transfer.ErrSizeMismatch},
		{int64(len(data)), [32]byte{}, transfer.ErrHashMismatch},
	} {
		wire.Reset()
		if err := sendTransferData(context.Background(), &wire, bytes.NewReader(data), "id", tc.size, 0, tc.hash); !errors.Is(err, tc.want) {
			t.Fatalf("got %v, want %v", err, tc.want)
		}
		for wire.Len() > 0 {
			frame, err := readTransferFrame(&wire)
			if err != nil {
				t.Fatal(err)
			}
			if frame.Type == "end" {
				t.Fatal("sent end for invalid stream")
			}
		}
	}
}
