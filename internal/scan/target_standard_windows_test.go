package scan

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestNTFSStandardUser(t *testing.T) {
	if os.Getenv("IRISYNC_REQUIRE_UNELEVATED_NTFS") != "1" {
		t.Skip("requires explicit standard-user NTFS test mode")
	}
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Fatal("test process is elevated")
	}
	target, err := OpenTarget(t.TempDir(), "new-parent/file", true)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if err := target.SyncParent(); err != nil {
		t.Fatal(err)
	}
}
