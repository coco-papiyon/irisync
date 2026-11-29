package textdiff

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf16"
)

func encodedUTF16(text string, order binary.ByteOrder, bom []byte) []byte {
	result := append([]byte(nil), bom...)
	for _, unit := range utf16.Encode([]rune(text)) {
		var encoded [2]byte
		order.PutUint16(encoded[:], unit)
		result = append(result, encoded[:]...)
	}
	return result
}

func TestUnifiedEncodingsAndBounds(t *testing.T) {
	le := encodedUTF16("元の文\r\n", binary.LittleEndian, []byte{0xff, 0xfe})
	be := encodedUTF16("変更後🦉\n", binary.BigEndian, []byte{0xfe, 0xff})
	got, reason := Unified(le, be)
	if reason != "" || !strings.Contains(got, "-元の文\n+変更後🦉\n") || strings.Contains(got, "\r") {
		t.Fatalf("UTF-16 diff: %q %s", got, reason)
	}
	got, reason = Unified([]byte("\xef\xbb\xbfa\r\n"), []byte("a\n"))
	if got != "" || reason != "" {
		t.Fatalf("normalized equality: %q %s", got, reason)
	}
	got, reason = Unified([]byte("old"), nil)
	if got != "--- A\n+++ B\n@@ -1,1 +0,0 @@\n-old\n\\ No newline at end of file\n" || reason != "" {
		t.Fatalf("confirmed absence diff: %q %s", got, reason)
	}
	for _, tc := range []struct {
		name   string
		a, b   []byte
		reason string
	}{
		{"binary", []byte{'x', 0}, nil, "binary"},
		{"legacy text", []byte{0x82, 0xa0}, nil, "unsupported_encoding"},
		{"broken UTF-16", []byte{0xff, 0xfe, 0, 0xd8}, nil, "unsupported_encoding"},
		{"input size", bytes.Repeat([]byte{'a'}, MaxInput+1), nil, "limit_exceeded"},
		{"output size", bytes.Repeat([]byte{'a'}, 64<<10), nil, "limit_exceeded"},
		{"line count", bytes.Repeat([]byte{'\n'}, 10001), nil, "limit_exceeded"},
		{"work bound", bytes.Repeat([]byte("a\n"), 2000), bytes.Repeat([]byte("b\n"), 2000), "limit_exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := Unified(tc.a, tc.b)
			if got != "" || reason != tc.reason {
				t.Fatalf("unexpected reason %q and diff length %d", reason, len(got))
			}
		})
	}
}

func TestUnifiedKeepsSeparatedHunkOffsets(t *testing.T) {
	middle := "1\n2\n3\n4\n5\n6\n7\n8\n9\n"
	diff, reason := Unified([]byte("old\n"+middle+"last\n"), []byte("new\n"+middle))
	if reason != "" || !strings.Contains(diff, "@@ -1,4 +1,4 @@\n-old\n+new\n") ||
		!strings.Contains(diff, "@@ -8,4 +8,3 @@\n 7\n") {
		t.Fatalf("hunks: %q %s", diff, reason)
	}
}
