package textdiff

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const MaxInput = 256 << 10
const maxOutput = 64 << 10
const maxLines = 10_000
const maxCells = 2_000_000
const contextLines = 3

// Unified returns a bounded diff from A to B and a stable reason on failure.
// A nil input represents the absence of a file.
func Unified(a, b []byte) (string, string) {
	left, reason := lines(a)
	if reason != "" {
		return "", reason
	}
	right, reason := lines(b)
	if reason != "" {
		return "", reason
	}
	edits, ok := editLines(left, right)
	if !ok {
		return "", "limit_exceeded"
	}
	return render(edits)
}

func lines(raw []byte) ([]string, string) {
	if len(raw) > MaxInput {
		return nil, "limit_exceeded"
	}
	var text string
	switch {
	case bytes.HasPrefix(raw, []byte{0xff, 0xfe}), bytes.HasPrefix(raw, []byte{0xfe, 0xff}):
		if len(raw)%2 != 0 {
			return nil, "unsupported_encoding"
		}
		var endian binary.ByteOrder = binary.LittleEndian
		if raw[0] == 0xfe {
			endian = binary.BigEndian
		}
		units := make([]uint16, (len(raw)-2)/2)
		for i := range units {
			units[i] = endian.Uint16(raw[2+i*2:])
		}
		for i := 0; i < len(units); i++ {
			r := rune(units[i])
			if utf16.IsSurrogate(r) {
				if i+1 == len(units) || utf16.DecodeRune(r, rune(units[i+1])) == utf8.RuneError {
					return nil, "unsupported_encoding"
				}
				i++
			}
		}
		text = string(utf16.Decode(units))
	default:
		raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
		if bytes.IndexByte(raw, 0) >= 0 {
			return nil, "binary"
		}
		if !utf8.Valid(raw) {
			return nil, "unsupported_encoding"
		}
		text = string(raw)
	}
	if strings.IndexByte(text, 0) >= 0 {
		return nil, "binary"
	}
	if strings.Count(text, "\n") > maxLines {
		return nil, "limit_exceeded"
	}
	out := strings.SplitAfter(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if len(out) > maxLines {
		return nil, "limit_exceeded"
	}
	return out, ""
}

type edit struct {
	op   byte
	line string
}

func editLines(left, right []string) ([]edit, bool) {
	out := make([]edit, 0, len(left)+len(right))
	for len(left) > 0 && len(right) > 0 && left[0] == right[0] {
		out = append(out, edit{' ', left[0]})
		left, right = left[1:], right[1:]
	}
	// Trim matching ends before applying the work cap.
	n, m := len(left), len(right)
	for n > 0 && m > 0 && left[n-1] == right[m-1] {
		n--
		m--
	}
	width := m + 1
	if (n+1)*width > maxCells {
		return nil, false
	}
	lcs := make([]uint16, (n+1)*width)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			cell := i*width + j
			if left[i] == right[j] {
				lcs[cell] = 1 + lcs[cell+width+1]
			} else {
				lcs[cell] = max(lcs[cell+1], lcs[cell+width])
			}
		}
	}
	for i, j := 0, 0; i < n || j < m; {
		switch {
		case i < n && j < m && left[i] == right[j]:
			out = append(out, edit{' ', left[i]})
			i++
			j++
		case i < n && (j == m || lcs[(i+1)*width+j] >= lcs[i*width+j+1]):
			out = append(out, edit{'-', left[i]})
			i++
		default:
			out = append(out, edit{'+', right[j]})
			j++
		}
	}
	for _, line := range left[n:] {
		out = append(out, edit{' ', line})
	}
	return out, true
}

func render(edits []edit) (string, string) {
	var out strings.Builder
	oldLine, newLine, boundary := 0, 0, 0
	for i := 0; i < len(edits); i++ {
		if edits[i].op == ' ' {
			continue
		}
		first, last := i, i
		for j := i + 1; j < len(edits) && j <= last+2*contextLines+1; j++ {
			if edits[j].op != ' ' {
				last = j
			}
		}
		start, end := max(first-contextLines, 0), min(last+contextLines+1, len(edits))
		for ; boundary < start; boundary++ {
			oldLine++
			newLine++
		}
		oldCount, newCount := 0, 0
		for _, e := range edits[start:end] {
			if e.op != '+' {
				oldCount++
			}
			if e.op != '-' {
				newCount++
			}
		}
		if out.Len() == 0 {
			out.WriteString("--- A\n+++ B\n")
		}
		fmt.Fprintf(&out, "@@ -%s +%s @@\n", lineRange(oldLine, oldCount), lineRange(newLine, newCount))
		for _, e := range edits[start:end] {
			if out.Len()+1+len(e.line) > maxOutput {
				return "", "limit_exceeded"
			}
			out.WriteByte(e.op)
			out.WriteString(e.line)
			if !strings.HasSuffix(e.line, "\n") {
				out.WriteString("\n\\ No newline at end of file\n")
			}
		}
		if out.Len() > maxOutput {
			return "", "limit_exceeded"
		}
		oldLine += oldCount
		newLine += newCount
		boundary, i = end, end-1
	}
	return out.String(), ""
}

func lineRange(before, count int) string {
	if count == 0 {
		return fmt.Sprintf("%d,0", before)
	}
	return fmt.Sprintf("%d,%d", before+1, count)
}
