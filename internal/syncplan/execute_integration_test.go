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
	backup := scan.BackupPolicy{Token: "test-backup-identity", Cooperative: true}
	for _, root := range []string{local, agent} {
		dir := filepath.Join(root, scan.BackupDirectory)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for name, contents := range map[string]string{scan.BackupMarker: backup.Token, scan.BackupLock: ""} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	rules, err := json.Marshal([]remote.TransferRule{{Pair: "pair", Root: agent, Ledger: agentLedger, Directions: []remote.Direction{remote.Upload, remote.Download}, Backup: backup}})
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
	e := Executor{Store: store, LocalLedger: localLedger, LocalBackup: backup}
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
	for _, viaWatch := range []bool{false, true} {
		label, name, transferID := "recover after publication without controller receipt", "recover", strings.Repeat("d", 32)
		if viaWatch {
			label, name, transferID = "watch restarts with unconfirmed publication", "recover-on-start", strings.Repeat("c", 32)
		}
		t.Run(label, func(t *testing.T) {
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
			r := remote.TransferRequest{Pair: pair.ID, Root: pair.RemotePath, Path: name, ID: transferID,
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
			excluded := pair
			excluded.Exclude = []string{name}
			if result, err := e.Recover(ctx, excluded, r.ID); err == nil || result != TransferVerify {
				t.Fatalf("recovery of excluded path: %s %v", result, err)
			}
			if _, found, err := store.Baseline(ctx, pair.ID, name); err != nil || found {
				t.Fatalf("excluded recovery advanced baseline: %t %v", found, err)
			}
			if viaWatch {
				watchCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				defer cancel()
				var report RunResult
				err := e.RunWatch(watchCtx, pair, testChanges().settings, func(result RunResult) {
					report = result
					cancel()
				})
				if err != nil || report.Applied != 1 || report.Unresolved != 0 {
					t.Fatalf("automatic recovery: %+v %v", report, err)
				}
			} else {
				result, err := e.Recover(ctx, pair, r.ID)
				if err != nil || result != TransferApplied {
					t.Fatalf("recover: %s %v", result, err)
				}
			}
			got, found, err := store.Baseline(ctx, pair.ID, name)
			if err != nil || !found || got.SHA256 != sha256.Sum256(data) {
				t.Fatalf("recovered baseline: %+v %t %v", got, found, err)
			}
		})
	}
	t.Run("replace and delete in both directions", func(t *testing.T) {
		for _, side := range []struct{ root, name string }{{local, "upload"}, {agent, "download"}} {
			if err := os.WriteFile(filepath.Join(side.root, side.name), []byte("updated "+side.name), 0600); err != nil {
				t.Fatal(err)
			}
		}
		report, err := e.RunOnce(ctx, pair)
		if err != nil || report.Applied != 2 || report.Unresolved != 0 {
			t.Fatalf("replace: %+v: %v", report, err)
		}
		backupHas(t, agent, bytes.Repeat([]byte("transfer"), 20000))
		backupHas(t, local, nil)
		for _, side := range []struct{ root, name string }{{local, "upload"}, {agent, "download"}} {
			if err := os.Remove(filepath.Join(side.root, side.name)); err != nil {
				t.Fatal(err)
			}
		}
		report, err = e.RunOnce(ctx, pair)
		if err != nil || report.Applied != 2 || report.Unresolved != 0 {
			t.Fatalf("delete: %+v: %v", report, err)
		}
		for _, side := range []struct{ root, name string }{{agent, "upload"}, {local, "download"}} {
			if _, err := os.Stat(filepath.Join(side.root, side.name)); !os.IsNotExist(err) {
				t.Fatalf("deleted file: %v", err)
			}
			f, ok, err := store.Baseline(ctx, pair.ID, side.name)
			if err != nil || !ok || !f.Deleted {
				t.Fatalf("tombstone: %+v %v %v", f, ok, err)
			}
			backupHas(t, side.root, []byte("updated "+side.name))
		}
		backupHas(t, agent, bytes.Repeat([]byte("transfer"), 20000))
		backupHas(t, local, nil)
	})
	t.Run("initial conflict preserves losing content", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(local, "conflict"), []byte("local"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agent, "conflict"), []byte("remote"), 0600); err != nil {
			t.Fatal(err)
		}
		configured := pair
		configured.ConflictPriority = config.PreferRemote
		report, err := e.RunOnce(ctx, configured)
		if err != nil || report.Applied != 1 || report.Unresolved != 0 {
			t.Fatalf("conflict: %+v %v", report, err)
		}
		result, err := os.ReadFile(filepath.Join(local, "conflict"))
		if err != nil || string(result) != "remote" {
			t.Fatalf("winner: %q %v", result, err)
		}
		backupHas(t, local, []byte("local"))
		if err := store.PruneEvents(ctx, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		history, err := store.History(ctx, pair.ID, 0, 100)
		if err != nil || len(history) != 0 {
			t.Fatalf("expired normal history: %+v %v", history, err)
		}
		conflicts, err := store.Conflicts(ctx, pair.ID, 0, 10)
		if err != nil || len(conflicts) == 0 || conflicts[0].Path != "conflict" || conflicts[0].Outcome != "confirmed" {
			t.Fatalf("retained conflict history: %+v %v", conflicts, err)
		}
		detail, err := store.Conflict(ctx, conflicts[0].Attempt)
		if err != nil || detail.Local == nil || detail.Remote == nil || detail.Winner == nil || *detail.Winner != "remote" ||
			detail.Local.Size != 5 || detail.Remote.Size != 6 {
			t.Fatalf("stored conflict evidence: %+v %v", detail, err)
		}
		diff, err := store.ConflictDiff(ctx, conflicts[0].Attempt)
		if err != nil || !diff.Available || !strings.Contains(diff.Diff, "-local\n") || !strings.Contains(diff.Diff, "+remote\n") {
			t.Fatalf("stored historical difference: %+v %v", diff, err)
		}
		backupHas(t, local, []byte("local"))
	})
	t.Run("recorded deletion conflict distinguishes absence from content", func(t *testing.T) {
		const name = "delete-conflict"
		if err := os.WriteFile(filepath.Join(local, name), []byte("common baseline"), 0600); err != nil {
			t.Fatal(err)
		}
		if result, err := e.RunOnce(ctx, pair); err != nil || result.Unresolved != 0 {
			t.Fatalf("initial copy: %+v %v", result, err)
		}
		if err := os.Remove(filepath.Join(local, name)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agent, name), []byte("changed before deletion\n"), 0600); err != nil {
			t.Fatal(err)
		}
		preferLocal := pair
		preferLocal.ConflictPriority = config.PreferLocal
		if result, err := e.RunOnce(ctx, preferLocal); err != nil || result.Unresolved != 0 {
			t.Fatalf("deletion conflict: %+v %v", result, err)
		}
		history, err := store.Conflicts(ctx, pair.ID, 0, 1)
		if err != nil || len(history) != 1 || history[0].Path != name || history[0].Reason != string(DeleteAndUpdate) {
			t.Fatalf("deletion audit: %+v %v", history, err)
		}
		detail, err := store.Conflict(ctx, history[0].Attempt)
		if err != nil || detail.Local != nil || detail.Remote == nil || detail.Winner == nil || *detail.Winner != "local" {
			t.Fatalf("absence evidence: %+v %v", detail, err)
		}
		diff, err := store.ConflictDiff(ctx, history[0].Attempt)
		if err != nil || !diff.Available || !strings.Contains(diff.Diff, "+changed before deletion\n") {
			t.Fatalf("deletion difference: %+v %v", diff, err)
		}
		backupHas(t, agent, []byte("changed before deletion\n"))
	})
	t.Run("watch dispatches changes from both sides", func(t *testing.T) {
		pair := pair
		pair.Exclude = []string{"**/*.tmp"}
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		reported := make(chan RunResult, 8)
		done := make(chan error, 1)
		go func() {
			done <- e.RunWatch(ctx, pair, config.Sync{MinDelay: 80 * time.Millisecond, IdleDelay: 20 * time.Millisecond, MaxDelay: 200 * time.Millisecond}, func(result RunResult) {
				select {
				case reported <- result:
				case <-ctx.Done():
				}
			})
		}()
		joined := false
		defer func() {
			cancel()
			if !joined {
				<-done
			}
		}()
		next := func() RunResult {
			t.Helper()
			select {
			case r := <-reported:
				return r
			case err := <-done:
				joined = true
				t.Fatalf("watch ended: %v", err)
			case <-ctx.Done():
				t.Fatal("watch timed out")
			}
			return RunResult{}
		}
		if r := next(); r.Unresolved != 0 {
			t.Fatalf("startup: %+v", r)
		}
		for path, data := range map[string]string{filepath.Join(local, "watch-up"): "local change", filepath.Join(agent, "watch-down"): "remote change", filepath.Join(local, "skip.tmp"): "excluded"} {
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
		applied := 0
		for applied < 2 {
			r := next()
			if r.Unresolved != 0 {
				t.Fatalf("watch result: %+v", r)
			}
			applied += r.Applied
		}
		for path, want := range map[string]string{filepath.Join(local, "watch-down"): "remote change", filepath.Join(agent, "watch-up"): "local change"} {
			data, err := os.ReadFile(path)
			if err != nil || string(data) != want {
				t.Fatalf("changed file %q: %q %v", path, data, err)
			}
		}
		if _, err := os.Stat(filepath.Join(agent, "skip.tmp")); !os.IsNotExist(err) {
			t.Fatalf("excluded file: %v", err)
		}
	})
	t.Run("exclusion preserves an existing baseline", func(t *testing.T) {
		previous, found, err := store.Baseline(ctx, pair.ID, "conflict")
		if err != nil || !found {
			t.Fatalf("baseline: %t %v", found, err)
		}
		if err := os.Remove(filepath.Join(local, "conflict")); err != nil {
			t.Fatal(err)
		}
		pair := pair
		pair.Exclude = []string{"conflict"}
		if _, err := e.RunOnce(ctx, pair); err != nil {
			t.Fatal(err)
		}
		file, err := os.ReadFile(filepath.Join(agent, "conflict"))
		if err != nil || string(file) != "remote" {
			t.Fatalf("excluded file changed: %q %v", file, err)
		}
		current, found, err := store.Baseline(ctx, pair.ID, "conflict")
		if err != nil || !found || current != previous {
			t.Fatalf("excluded baseline changed: %+v %t %v", current, found, err)
		}
	})
	t.Run("reload preserves running pair and isolates replaced root", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		settings := testChanges().settings
		settings.FullScanInterval = time.Hour
		held := settings
		held.MinDelay, held.MaxDelay = time.Hour, time.Hour
		performance := config.Performance{MaxConcurrentPairs: 1, MaxTransfersPerPair: 2}
		manager, err := NewPairManager(ctx, e, []config.Pair{pair}, held, performance, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer manager.Close()
		if err := manager.Start(pair.ID); err != nil {
			t.Fatal(err)
		}
		waitFor := func(description string, condition func() bool) {
			t.Helper()
			for !condition() {
				select {
				case <-ctx.Done():
					t.Fatalf("did not observe %s", description)
				case <-time.After(15 * time.Millisecond):
				}
			}
		}
		readRun := func() *pairRun {
			manager.mu.Lock()
			defer manager.mu.Unlock()
			return manager.pairs[pair.ID].run
		}
		waitFor("initial watch", func() bool {
			status, err := manager.Status(pair.ID)
			return err == nil && status[0].Phase == "watching"
		})
		active := readRun()
		invalid := pair
		invalid.RemotePath = filepath.Join(base, "unauthorized")
		if err := manager.Reload([]config.Pair{invalid}, held, performance); err == nil || readRun() != active {
			t.Fatalf("invalid candidate changed running pair: %v", err)
		}
		// Existing sessions have already loaded their policy. Reject new watches
		// while checking an exclusion-only reload against the same endpoint.
		denied, err := json.Marshal([]remote.TransferRule{{Pair: pair.ID, Root: agent, Ledger: agentLedger,
			Directions: []remote.Direction{remote.Download}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(policy, denied, 0600); err != nil {
			t.Fatal(err)
		}
		exclusions := pair
		exclusions.Exclude = []string{"**/*.tmp"}
		reloadErr := manager.Reload([]config.Pair{exclusions}, held, performance)
		if err := os.WriteFile(policy, rules, 0600); err != nil {
			t.Fatal(err)
		}
		if reloadErr == nil || readRun() != active {
			t.Fatalf("unavailable candidate watch changed running pair: %v", reloadErr)
		}
		if err := manager.Reload([]config.Pair{exclusions}, held, performance); err != nil || readRun() == active {
			t.Fatalf("valid exclusions did not rebuild the watch: %v", err)
		}
		active = readRun()
		waitFor("watch with the new exclusions", func() bool {
			status, err := manager.Status(pair.ID)
			return err == nil && status[0].Phase == "watching"
		})
		unchanged := exclusions
		unchanged.Startup = config.Stop
		if err := manager.Reload([]config.Pair{unchanged}, settings, performance); err != nil || readRun() != active {
			t.Fatalf("live option changed the watch: %v", err)
		}
		const name = "survives-reload"
		content := []byte("accepted under prior configuration")
		if err := os.WriteFile(filepath.Join(local, name), content, 0600); err != nil {
			t.Fatal(err)
		}
		contains := func(root string) bool {
			data, err := os.ReadFile(filepath.Join(root, name))
			return err == nil && bytes.Equal(data, content)
		}
		waitFor("transfer after rejected reload", func() bool { return contains(agent) })
		alias := unchanged
		alias.SSH.Host = "alternative-fixture"
		if err := manager.Reload([]config.Pair{alias}, settings, performance); err != nil {
			t.Fatal(err)
		}
		if _, found, err := store.Baseline(ctx, pair.ID, name); err != nil || !found {
			t.Fatalf("same roots discarded baseline: %v", err)
		}
		replacement := alias
		replacement.LocalPath = filepath.Join(base, "replacement")
		if err := os.Mkdir(replacement.LocalPath, 0700); err != nil {
			t.Fatal(err)
		}
		if err := manager.Reload([]config.Pair{replacement}, settings, performance); err != nil {
			t.Fatal(err)
		}
		waitFor("copy into the new root", func() bool { return contains(replacement.LocalPath) })
		if !contains(local) || !contains(agent) {
			t.Fatal("changing roots removed existing file content")
		}
		if err := manager.Reload(nil, settings, performance); err != nil {
			t.Fatal(err)
		}
		if all, err := manager.Status(""); err != nil || len(all) != 0 {
			t.Fatalf("removed pair still in status: %+v %v", all, err)
		}
		if saved, err := store.Pair(ctx, pair.ID); err != nil || saved.Desired != state.Running {
			t.Fatalf("removal changed saved desire: %+v %v", saved, err)
		}
		replacement.Startup = config.Restore
		if err := manager.Reload([]config.Pair{replacement}, settings, performance); err != nil {
			t.Fatal(err)
		}
		waitFor("readded watch", func() bool {
			status, err := manager.Status(pair.ID)
			return err == nil && status[0].Desired == state.Running && status[0].Phase == "watching"
		})
	})
}

func backupHas(t *testing.T, root string, want []byte) {
	t.Helper()
	dir := filepath.Join(root, scan.BackupDirectory)
	paths, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if !strings.HasSuffix(p.Name(), ".backup") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, p.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(data, want) {
			return
		}
	}
	t.Fatal("expected backup is missing")
}
