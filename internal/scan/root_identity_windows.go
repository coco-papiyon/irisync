package scan

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func openRootIdentity(absolute string) (*os.File, error) {
	return openRootWithAccess(absolute, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE)
}

func machineIdentity() (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", err
	}
	defer k.Close()
	value, _, err := k.GetStringValue("MachineGuid")
	return strings.ToLower(strings.TrimSpace(value)), err
}
