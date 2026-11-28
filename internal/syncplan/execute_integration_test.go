package syncplan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/remote"
	"github.com/coco-papiyon/irisync/internal/scan"
	"github.com/coco-papiyon/irisync/internal/state"
)

func TestMain(m *testing.M) {
	executable := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if executable == "ssh" && os.Getenv("IRISYNC_TEST_AGENT_RULES") != "" {
		policy, err := remote.LoadTransferPolicy(os.Getenv("IRISYNC_TEST_AGENT_RULES"))
		if err == nil {
			err = remote.ServeWithTransferPolicy(context.Background(), os.Stdin, os.Stdout, io.Discard, policy)
		}
		if err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestExecuteNewFileInBothDirections(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	local, agent := filepath.Join(base, "local"), filepath.Join(base, "agent")
	localLedger, agentLedger := filepath.Join(base, "local-ledger"), filepath.Join(base, "agent-ledger")
	for _, dir := range []string{local, agent, localLedger, agentLedger} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if p, err := scan.OpenTarget(local, "probe", false); err != nil {
		if os.Getenv("IRISYNC_REQUIRE_NATIVE_TRANSFER_TEST") == "1" {
			t.Fatal(err)
		}
		t.Skipf("native publication unavailable: %v", err)
	} else {
		p.Close()
	}
	rules, err := json.Marshal([]remote.TransferRule{{Pair: "pair", Root: agent, Ledger: agentLedger, Directions: []remote.Direction{remote.Upload, remote.Download}}})
	if err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(base, "rules.json")
	if err = os.WriteFile(policy, rules, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRISYNC_TEST_AGENT_RULES", policy)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	fake, err := os.OpenFile(filepath.Join(base, "ssh"+suffix), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(fake, src)
	closeErr := fake.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("transport fixture: %v %v", err, closeErr)
	}
	t.Setenv("PATH", base+string(os.PathListSeparator)+os.Getenv("PATH"))
	store, err := state.Open(ctx, filepath.Join(base, "controller.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	e := Executor{Store: store, LocalLedger: localLedger}
	pair := config.Pair{ID: "pair", LocalPath: local, RemotePath: agent, SSH: config.SSH{Host: "fixture", UseSSHConfig: true}}
	for _, tt := range []struct {
		name   string
		source string
		side   Side
		data   []byte
	}{
		{"upload", local, Local, bytes.Repeat([]byte("transfer"), 20000)},
		{"download", agent, Remote, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(tt.source, tt.name)
			if err := os.WriteFile(path, tt.data, 0600); err != nil {
				t.Fatal(err)
			}
			stamp := time.Unix(1700000000, 123456700)
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			original, err := scan.Observe(ctx, tt.source, tt.name)
			if err != nil || original.File == nil {
				t.Fatalf("source: %+v %v", original, err)
			}
			a, b := Observation{Presence: RegularFile, File: *original.File}, Observation{Presence: Absent}
			destination := agent
			if tt.side == Remote {
				a, b = b, a
				destination = local
			}
			plan, err := Decide(tt.name, nil, a, b, config.PreferLocal)
			if err != nil {
				t.Fatal(err)
			}
			id, err := store.Enqueue(ctx, pair.ID, tt.name)
			if err != nil {
				t.Fatal(err)
			}
			attempt, err := store.Claim(ctx, id, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			result, err := e.Execute(ctx, pair, plan, nil, id, attempt)
			if err != nil || result != TransferApplied {
				t.Fatalf("transfer: %s %v", result, err)
			}
			applied, err := scan.Observe(ctx, destination, tt.name)
			if err != nil || applied.File == nil {
				t.Fatalf("destination: %+v %v", applied, err)
			}
			baseline, found, err := store.Baseline(ctx, pair.ID, tt.name)
			if err != nil || !found || baseline.SHA256 != original.File.SHA256 || !baseline.ModTime.Equal(applied.File.ModTime) ||
				!baseline.ModTime.Equal(original.File.ModTime.Truncate(applied.Precision)) {
				t.Fatalf("baseline: %+v %t %v", baseline, found, err)
			}
			records, err := store.PendingTransfers(ctx, pair.ID)
			if err != nil || len(records) != 0 {
				t.Fatalf("pending: %d %v", len(records), err)
			}
		})
	}
	t.Run("recover after publication without controller receipt", func(t *testing.T) {
		const name = "recover"
		data := []byte("published before disconnect")
		if err := os.WriteFile(filepath.Join(agent, name), data, 0600); err != nil {
			t.Fatal(err)
		}
		source, err := scan.Observe(ctx, agent, name)
		if err != nil || source.File == nil {
			t.Fatalf("source: %+v %v", source, err)
		}
		dest, err := scan.Observe(ctx, local, name)
		if err != nil {
			t.Fatal(err)
		}
		r := remote.TransferRequest{Pair: pair.ID, Root: pair.RemotePath, Path: name, ID: strings.Repeat("d", 32),
			RootID: dest.RootID, Direction: remote.Download, Expected: *source.File}
		r.Expected.ModTime = r.Expected.ModTime.Truncate(dest.Precision)
		id, err := store.Enqueue(ctx, pair.ID, name)
		if err != nil {
			t.Fatal(err)
		}
		attempt, err := store.Claim(ctx, id, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		temp, proof := r.Names()
		record := state.TransferAttempt{ID: r.ID, QueueID: id, Attempt: attempt, PairID: pair.ID, Path: name,
			Details: state.TransferDetails{RootIdentity: dest.RootID, SourceRootIdentity: source.RootID,
				Direction: string(r.Direction), Source: stateFile(*source.File), Expected: stateFile(r.Expected),
				TemporaryName: temp, RecoveryName: proof}}
		if err := store.BeginTransfer(ctx, record); err != nil {
			t.Fatal(err)
		}
		staged, err := (remote.Receiver{Root: local, Ledger: localLedger}).Stage(ctx, r, func(w io.Writer) error {
			_, err := w.Write(data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		defer staged.Close()
		if err := store.PermitTransfer(ctx, r.ID); err != nil {
			t.Fatal(err)
		}
		if err := staged.Publish(ctx); err != nil {
			t.Fatal(err)
		}
		staged.Close()
		if _, found, err := store.Baseline(ctx, pair.ID, name); err != nil || found {
			t.Fatalf("pre-recovery baseline: %t %v", found, err)
		}
		result, err := e.Recover(ctx, pair, r.ID)
		if err != nil || result != TransferApplied {
			t.Fatalf("recover: %s %v", result, err)
		}
		got, found, err := store.Baseline(ctx, pair.ID, name)
		if err != nil || !found || got.SHA256 != sha256.Sum256(data) {
			t.Fatalf("recovered baseline: %+v %t %v", got, found, err)
		}
	})
}
