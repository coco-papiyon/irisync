package remote

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/coco-papiyon/irisync/internal/scan"
)

type Direction string

const (
	Upload   Direction = "local-to-remote"
	Download Direction = "remote-to-local"
)

type TransferRequest struct {
	Pair, Root, Path, ID, RootID string
	Direction                    Direction
	Expected                     scan.File
	Limit                        int64
	Previous                     *scan.File `json:",omitempty"`
	Delete                       bool       `json:",omitempty"`
	Exclude                      []string   `json:",omitempty"`
}

func (r TransferRequest) valid() bool {
	id, err := hex.DecodeString(r.ID)
	if err != nil || len(id) != 16 || hex.EncodeToString(id) != r.ID ||
		r.Pair == "" || r.Root == "" || (r.Direction != Upload && r.Direction != Download) ||
		r.Limit < 0 || scan.ValidateRelativePath(r.Path) != nil {
		return false
	}
	for _, part := range strings.Split(r.Path, "/") {
		if scan.IsManagedName(part) {
			return false
		}
	}
	return true
}

func (r TransferRequest) validFile() bool {
	if !r.valid() || r.RootID == "" {
		return false
	}
	if r.Previous != nil && (r.Previous.Path != r.Path || r.Previous.Size < 0 || r.Previous.ModTime.IsZero()) {
		return false
	}
	if r.Delete {
		return r.Previous != nil
	}
	return r.Expected.Path == r.Path && r.Expected.Size >= 0 &&
		!r.Expected.ModTime.IsZero() && (r.Limit == 0 || r.Expected.Size <= r.Limit)
}

func (r TransferRequest) mutation() bool     { return r.Previous != nil }
func (r TransferRequest) backupName() string { return ".irisync-transfer-" + r.ID + ".backup" }
func (r TransferRequest) oldName() string    { return ".irisync-transfer-" + r.ID + ".old" }

func (r TransferRequest) Names() (string, string) {
	return ".irisync-transfer-" + r.ID + ".tmp", ".irisync-transfer-" + r.ID + ".proof"
}

type TransferRule struct {
	Pair       string            `json:"pair"`
	Root       string            `json:"root"`
	Directions []Direction       `json:"directions"`
	Ledger     string            `json:"ledger"`
	Backup     scan.BackupPolicy `json:"backup"`
}

type TransferPolicy map[string]TransferRule

func LoadTransferPolicy(path string) (TransferPolicy, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const maxPolicy = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxPolicy+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxPolicy {
		return nil, errors.New("transfer policy too large")
	}
	d := json.NewDecoder(strings.NewReader(string(data)))
	d.DisallowUnknownFields()
	var rules []TransferRule
	if err := d.Decode(&rules); err != nil {
		return nil, err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return nil, errors.New("extra transfer policy data")
	}
	result := make(TransferPolicy, len(rules))
	for _, r := range rules {
		if r.Pair == "" || len(r.Directions) == 0 || result[r.Pair].Pair != "" || !filepath.IsAbs(r.Root) || !filepath.IsAbs(r.Ledger) {
			return nil, errors.New("invalid transfer rule")
		}
		for _, dir := range r.Directions {
			if dir != Upload && dir != Download {
				return nil, errors.New("invalid transfer direction")
			}
		}
		result[r.Pair] = r
	}
	for _, r := range rules {
		for _, other := range rules {
			if err := validateLedger(other.Root, r.Ledger); err != nil {
				return nil, err
			}
		}
		if err := validateOutside(r.Root, path); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func validateOutside(root, path string) error {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, path)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("transfer metadata belongs outside the sync root")
	}
	return nil
}

func validateLedger(root, ledger string) error {
	if !filepath.IsAbs(ledger) {
		return errors.New("transfer ledger must be absolute")
	}
	if err := validateOutside(root, ledger); err != nil {
		return err
	}
	info, err := os.Stat(ledger)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("transfer ledger must be a directory")
	}
	return nil
}

type transferControl struct {
	Step        string            `json:"step"`
	ID          string            `json:"id"`
	Request     *TransferRequest  `json:"request,omitempty"`
	Observation *scan.Observation `json:"observation,omitempty"`
}

func sendControl(out io.Writer, step, id string, req *TransferRequest, obs *scan.Observation) error {
	return writeMessage(out, message{Type: "transfer", Transfer: &transferControl{Step: step, ID: id, Request: req, Observation: obs}})
}

func receiveControl(in io.Reader, id string) (transferControl, error) {
	m, _, err := readMessage(in)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return transferControl{}, ErrDisconnected
	}
	if err != nil {
		return transferControl{}, err
	}
	if m.Type != "transfer" || m.Transfer.ID != id || m.Transfer.Request != nil {
		return transferControl{}, ErrProtocol
	}
	if m.Transfer.Step == "exists" {
		return transferControl{}, scan.ErrTargetExists
	}
	if m.Transfer.Step == "failed" {
		return transferControl{}, ErrTransferFailed
	}
	return *m.Transfer, nil
}

func expectControl(in io.Reader, id, step string) error {
	m, err := receiveControl(in, id)
	if err != nil {
		return err
	}
	if m.Step != step || m.Observation != nil {
		return ErrProtocol
	}
	return nil
}

var ErrTransferFailed = errors.New("agent transfer operation failed")

const transferTimeout = 30 * time.Minute

func serveTransfer(ctx context.Context, in io.ReadCloser, out io.WriteCloser, policy TransferPolicy) error {
	ctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { in.Close(); out.Close() })
	defer stop()
	m, _, err := readMessage(in)
	if err != nil {
		return err
	}
	if m.Type != "transfer" || m.Transfer.Request == nil || m.Transfer.Observation != nil {
		return ErrProtocol
	}
	control := m.Transfer
	req := *control.Request
	rule, ok := policy[req.Pair]
	if !req.valid() || req.ID != control.ID || !ok || rule.Root != req.Root || !slices.Contains(rule.Directions, req.Direction) {
		return sendControl(out, "failed", control.ID, nil, nil)
	}
	if err := validateLedger(rule.Root, rule.Ledger); err != nil {
		return sendControl(out, "failed", req.ID, nil, nil)
	}
	switch control.Step {
	case "inventory":
		filter, err := scan.NewFilter(req.Exclude)
		if err != nil {
			return writeMessage(out, message{Type: "failure", Code: "scan_failed"})
		}
		inventory, err := scan.ScanFiltered(ctx, rule.Root, filter)
		if err != nil {
			return writeMessage(out, message{Type: "failure", Code: "scan_failed"})
		}
		if err := writeMessage(out, message{Type: "inventory-root", Root: inventory.RootID}); err != nil {
			return err
		}
		for _, dir := range inventory.Directories {
			if err := writeMessage(out, message{Type: "directory", Root: dir}); err != nil {
				return err
			}
		}
		return sendScan(ctx, out, inventory.Result)
	case "observe":
		var obs scan.Observation
		obs, err = scan.Observe(ctx, rule.Root, req.Path)
		if err == nil {
			return sendControl(out, "observed", req.ID, nil, &obs)
		}
	case "fetch":
		if req.Direction != Download || !req.validFile() || req.mutation() {
			break
		}
		if err = sendRootFile(ctx, out, rule.Root, req); err != nil {
			return err
		}
		return sendControl(out, "verified", req.ID, nil, nil)
	case "stage", "inspect", "discard", "cleanup", "mutation-stage", "mutation-inspect", "mutation-discard", "mutation-cleanup":
		step, mutation := strings.CutPrefix(control.Step, "mutation-")
		if req.Direction != Upload || !req.validFile() || req.mutation() != mutation {
			break
		}
		receiver := Receiver{Root: rule.Root, Ledger: rule.Ledger, Backup: rule.Backup}
		if step == "stage" {
			return receiver.accept(ctx, in, out, req)
		}
		var result RecoveryStatus
		result, err = receiver.reconcile(ctx, req, step)
		if err == nil {
			return sendControl(out, string(result), req.ID, nil, nil)
		}
	}
	if errors.Is(err, scan.ErrTargetExists) {
		return sendControl(out, "exists", req.ID, nil, nil)
	}
	return sendControl(out, "failed", req.ID, nil, nil)
}

func sendRootFile(ctx context.Context, out io.Writer, root string, r TransferRequest) error {
	source, err := scan.OpenSource(root, r.Path, r.Expected)
	if err != nil {
		return err
	}
	defer source.Close()
	id, err := source.RootIdentity()
	if err != nil {
		return err
	}
	if id != r.RootID {
		return errors.New("transfer source root changed")
	}
	if err := sendTransferData(ctx, out, source, r.ID, r.Expected.Size, r.Limit, r.Expected.SHA256); err != nil {
		return err
	}
	return source.Verify(ctx)
}
