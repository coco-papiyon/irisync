package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/coco-papiyon/irisync/internal/state"
)

func TestHistoryRetentionChangeAndOfflineQuery(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	store, err := state.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, at := range []time.Time{time.Now().UTC().AddDate(0, 0, -31), time.Now().UTC()} {
		event := state.Event{Pair: "pair", Kind: "test", At: at.Format("2006-01-02T15:04:05.000000000Z")}
		if err := store.RecordEvent(ctx, event, state.Counters{Applied: 1}); err != nil {
			t.Fatal(err)
		}
	}
	update, stop := maintainHistory(ctx, store, 0, func() { t.Error("maintenance failed") })
	defer stop()
	if events, err := store.History(ctx, "pair", 0, 10); err != nil || len(events) != 2 {
		t.Fatalf("unlimited retention: %+v %v", events, err)
	}
	update(30)
	stop()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	var output, diagnostic bytes.Buffer
	code := runHistoryCommand("history", []string{"--state-db", path, "--pair", "pair"}, &output, &diagnostic)
	var events []state.Event
	if err := json.Unmarshal(output.Bytes(), &events); code != 0 || err != nil || len(events) != 1 {
		t.Fatalf("offline history: code=%d output=%s diagnostic=%s error=%v", code, &output, &diagnostic, err)
	}
}
