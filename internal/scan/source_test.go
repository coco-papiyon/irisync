package scan

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestSourceRevalidatesNamedContent(t *testing.T) {
	root := t.TempDir()
	name := filepath.Join(root, "file")
	if err := os.WriteFile(name, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := Scan(context.Background(), root)
	if err != nil || len(result.Files) != 1 {
		t.Fatalf("scan: %+v %v", result, err)
	}
	expected := result.Files[0]
	source, err := OpenSource(root, "file", expected)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if _, err := io.Copy(io.Discard, source); err != nil {
		t.Fatal(err)
	}
	if err := source.Verify(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(name, expected.ModTime, expected.ModTime); err != nil {
		t.Fatal(err)
	}
	if err := source.Verify(context.Background()); err == nil {
		t.Fatal("modified source accepted")
	}
}
