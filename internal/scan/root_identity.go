package scan

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
)

// RootIdentity describes a directory and its ancestry on one host.
type RootIdentity struct {
	Host string   `json:"host"`
	IDs  []string `json:"ids"` // Root first, followed by its ancestors.
}

func (r RootIdentity) Valid(rootID string) bool {
	if len(r.Host) != sha256.Size*2 || len(r.IDs) == 0 || len(r.IDs) > 256 || r.IDs[0] != rootID {
		return false
	}
	if strings.Trim(r.Host, "0123456789abcdef") != "" {
		return false
	}
	for _, id := range r.IDs {
		volume, file, ok := strings.Cut(id, ":")
		if !ok || !hexComponent(volume) || !hexComponent(file) {
			return false
		}
	}
	return true
}

func hexComponent(s string) bool {
	if len(s) == 0 || len(s) > 16 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// IdentifyRoot uses the same no-link directory lookup as scanning.
func IdentifyRoot(path, expected string) (RootIdentity, error) {
	absolute, err := absoluteRoot(path)
	if err != nil {
		return RootIdentity{}, err
	}
	machine, err := machineIdentity()
	if err != nil || len(machine) == 0 {
		return RootIdentity{}, errors.New("cannot identify synchronization host")
	}
	host := sha256.Sum256([]byte("irisync-root-host-v1\x00" + machine))
	r := RootIdentity{Host: hex.EncodeToString(host[:])}
	for dir := absolute; ; dir = filepath.Dir(dir) {
		f, err := openRootIdentity(dir)
		if err != nil {
			return RootIdentity{}, err
		}
		id, err := transferIdentity(f)
		f.Close()
		if err != nil {
			return RootIdentity{}, err
		}
		r.IDs = append(r.IDs, id)
		if dir == filepath.Dir(dir) {
			break
		}
		if len(r.IDs) == 256 {
			return RootIdentity{}, errors.New("synchronization root ancestry is too deep")
		}
	}
	// Check the name again after walking the parent chain.
	f, err := openRootIdentity(absolute)
	if err != nil {
		return RootIdentity{}, err
	}
	id, err := transferIdentity(f)
	f.Close()
	if err != nil || id != expected || !r.Valid(expected) {
		return RootIdentity{}, errors.New("synchronization root changed during identity check")
	}
	return r, nil
}
