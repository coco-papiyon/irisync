package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"

	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/transfer"
)

// Transfer frames are separate from scan messages and never negotiate write
// access. Callers must authenticate the registered pair and direction first.
const transferChunk = 32 << 10

type transferFrame struct {
	Type    string `json:"type"`
	Attempt string `json:"attempt"`
	Data    []byte `json:"data,omitempty"`
}

func writeTransferFrame(out io.Writer, f transferFrame) error {
	if f.Attempt == "" || (f.Type != "data" && f.Type != "end") ||
		(f.Type == "data" && (len(f.Data) == 0 || len(f.Data) > transferChunk)) ||
		(f.Type == "end" && len(f.Data) != 0) {
		return ErrProtocol
	}
	payload, err := json.Marshal(f)
	if err != nil || len(payload) > maxFrame {
		return ErrProtocol
	}
	frame := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(frame, uint32(len(payload)))
	copy(frame[4:], payload)
	n, err := out.Write(frame)
	if err != nil {
		return err
	}
	if n != len(frame) {
		return io.ErrShortWrite
	}
	return nil
}

func readTransferFrame(in io.Reader) (transferFrame, error) {
	var header [4]byte
	if _, err := io.ReadFull(in, header[:]); err != nil {
		return transferFrame{}, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > maxFrame {
		return transferFrame{}, ErrProtocol
	}
	payload := make([]byte, int(size))
	if _, err := io.ReadFull(in, payload); err != nil {
		return transferFrame{}, err
	}
	if !utf8.Valid(payload) {
		return transferFrame{}, ErrProtocol
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	var f transferFrame
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		return transferFrame{}, ErrProtocol
	}
	seen := make(map[string]bool)
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] {
			return transferFrame{}, ErrProtocol
		}
		seen[key] = true
		switch key {
		case "type":
			err = decoder.Decode(&f.Type)
		case "attempt":
			err = decoder.Decode(&f.Attempt)
		case "data":
			err = decoder.Decode(&f.Data)
		default:
			return transferFrame{}, ErrProtocol
		}
		if err != nil {
			return transferFrame{}, ErrProtocol
		}
	}
	closeToken, err := decoder.Token()
	if err != nil || closeToken != json.Delim('}') {
		return transferFrame{}, ErrProtocol
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return transferFrame{}, ErrProtocol
	}
	if f.Attempt == "" || (f.Type != "data" && f.Type != "end") ||
		(f.Type == "data" && (len(f.Data) == 0 || len(f.Data) > transferChunk)) ||
		(f.Type == "end" && len(f.Data) != 0) {
		return transferFrame{}, ErrProtocol
	}
	return f, nil
}

// transferFrameReader presents only data belonging to this attempt and requires
// an explicit end frame. A disconnected peer can never be mistaken for end.
type transferFrameReader struct {
	in      io.Reader
	attempt string
	pending []byte
	ended   bool
}

func (r *transferFrameReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.pending) > 0 {
		n := copy(p, r.pending)
		r.pending = r.pending[n:]
		return n, nil
	}
	if r.ended {
		return 0, io.EOF
	}
	f, err := readTransferFrame(r.in)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, ErrDisconnected
		}
		return 0, err
	}
	if f.Attempt != r.attempt {
		return 0, ErrProtocol
	}
	if f.Type == "end" {
		r.ended = true
		return 0, io.EOF
	}
	r.pending = f.Data
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

// receiveTransferData requires a bounded, authenticated transfer session. The
// surrounding session closes in on cancellation to interrupt blocking reads.
func receiveTransferData(ctx context.Context, in io.Reader, out io.Writer, attempt string, size, limit int64, hash [32]byte) error {
	if attempt == "" {
		return ErrProtocol
	}
	return transfer.Receive(ctx, out, &transferFrameReader{in: in, attempt: attempt}, size, limit, hash)
}

// sendTransferData emits the end marker only after checking the complete
// stream. Its caller must also reobserve the source's named file before
// granting permission to publish the received temporary file.
func sendTransferData(ctx context.Context, out io.Writer, in io.Reader, attempt string, size, limit int64, hash [32]byte) error {
	if attempt == "" {
		return ErrProtocol
	}
	if size < 0 || limit < 0 {
		return transfer.ErrSizeMismatch
	}
	if limit > 0 && size > limit {
		return transfer.ErrSizeLimit
	}
	digest := sha256.New()
	buf := make([]byte, transferChunk)
	var sent int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining := size - sent
		want := int64(len(buf))
		if remaining < want {
			want = remaining + 1
		}
		n, err := in.Read(buf[:int(want)])
		if n < 0 || n > int(want) {
			return errors.New("invalid stream reader")
		}
		if int64(n) > remaining {
			return transfer.ErrSizeMismatch
		}
		if n > 0 {
			if err := writeTransferFrame(out, transferFrame{Type: "data", Attempt: attempt, Data: buf[:n]}); err != nil {
				return err
			}
			_, _ = digest.Write(buf[:n])
			sent += int64(n)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return err
			}
			break
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	if sent != size {
		return transfer.ErrSizeMismatch
	}
	if [32]byte(digest.Sum(nil)) != hash {
		return transfer.ErrHashMismatch
	}
	return writeTransferFrame(out, transferFrame{Type: "end", Attempt: attempt})
}

// sendObservedFile requires a previously authorized root and observation. A
// successful return means the named source still matched after transmission;
// the caller may then persist and send permission to publish the receiver.
func sendObservedFile(ctx context.Context, out io.Writer, root, attempt string, observed scan.File, limit int64) error {
	source, err := scan.OpenSource(root, observed.Path, observed)
	if err != nil {
		return err
	}
	defer source.Close()
	if err := sendTransferData(ctx, out, source, attempt, observed.Size, limit, observed.SHA256); err != nil {
		return err
	}
	return source.Verify(ctx)
}
