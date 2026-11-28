package scan

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestReservedTransferEntriesAreReportedAndPreserved(t *testing.T) {
	root := t.TempDir()
	name := ".IRISYNC-TRANSFER-unowned"
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte("user data"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := Scan(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Files) != 0 || len(result.Issues) != 1 || result.Issues[0].Path != name || result.Issues[0].Kind != ReservedName {
		t.Fatalf("unexpected scan result: %+v", result)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "user data" {
		t.Fatalf("reserved entry changed: %q, %v", data, err)
	}
}
